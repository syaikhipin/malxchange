//go:build integration

package exchange

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/syaikhipin/malxchange/internal/outbox"
)

// TestRecoveryRefusesRemainderUnderChangedTick is the audit #108
// acceptance test: an Order placed at tick 0.10 rests in the table, the
// Market's tick moves to 0.20 underneath it (the freeze-guard race —
// the write landed while the placement was in flight), and a restart
// must fail loudly instead of recovering the Order at a truncated
// price. On the pre-fix code Recover succeeded and the Order came back
// at 50000.00 instead of 50000.10.
//
// The row is inserted directly because recovery IS the surface under
// test: no served endpoint rebuilds a Book, so the rebuild tripwire
// reads and writes the table (review-checklist exception).
func TestRecoveryRefusesRemainderUnderChangedTick(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()

	if _, err := s.pool.Exec(ctx, `
		INSERT INTO orders (id, market, member_id, side, kind, price, amount, filled_amount, turnover, status, seq)
		VALUES ('ord-remainder', 'BTC/USDT', 'alice', 'sell', 'limit', 50000.10, 0.0005, 0, 0, 'open', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE markets SET tick_size = 0.20 WHERE symbol = 'BTC/USDT'`); err != nil {
		t.Fatal(err)
	}

	fresh := NewEngine(s.pool, slog.New(slog.NewTextHandler(os.Stderr, nil)), outbox.New(s.pool))
	err := fresh.Recover(ctx)
	if err == nil {
		t.Fatal("Recover succeeded under a changed tick — the resting order was silently truncated")
	}
	if !strings.Contains(err.Error(), "ord-remainder") || !strings.Contains(err.Error(), "refuses to truncate") {
		t.Fatalf("Recover error = %q, want it to name the order and the truncation refusal", err)
	}
}

// TestRefusedQuantizationEditRevertsRow pins the other half of audit
// #108: when WatchConfig's engine-side freeze guard refuses a
// quantization change (Orders resting), the markets row is reverted to
// the live spec, so the table and the engine reconcile instead of the
// row carrying a grid the next restart would recover onto. The edit is
// written directly, bypassing the admin RPC's write-time guard — the
// race/bypass path the engine backstop exists for.
func TestRefusedQuantizationEditRevertsRow(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()

	// Resting order arms the freeze guard.
	s.newConsumer("revert-orders")
	s.produce(placeCmd("rest-rev", "alice", "sell", "limit", "50000.10", "0.0005"))
	s.drain(t)

	if _, err := s.pool.Exec(ctx,
		`UPDATE markets SET tick_size = 0.20 WHERE symbol = 'BTC/USDT'`); err != nil {
		t.Fatal(err)
	}
	cfgs, err := LoadMarkets(ctx, s.pool)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.engine.applyConfig(ctx, cfgs); err != nil {
		t.Fatal(err)
	}

	var tick string
	if err := s.pool.QueryRow(ctx,
		`SELECT tick_size::text FROM markets WHERE symbol = 'BTC/USDT'`).Scan(&tick); err != nil {
		t.Fatal(err)
	}
	if tick != "0.10" {
		t.Fatalf("tick_size after refusal = %q, want the live spec %q restored", tick, "0.10")
	}
	// The engine never moved: its live cfg still carries the old tick.
	if got := s.engine.cfgs["BTC/USDT"].TickSize; got != "0.10" {
		t.Fatalf("engine live tick = %q, want %q", got, "0.10")
	}
}
