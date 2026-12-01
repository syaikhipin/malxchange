//go:build integration

// Issue #77 acceptance: one engine batch transaction persists a
// 50-placement/50-fill mix in a bounded statement count (<= 15 for the
// whole batch; the pre-fix fold needed ~4 round-trips per Fill plus one
// inbox insert per command). The batch is driven through the same
// recordDeduped + applyBatchTx path the consumer uses, behind a
// counting transaction wrapper.
package exchange

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// countingTx wraps a transaction and counts every statement issued
// through it (Exec, Query, QueryRow each count once).
type countingTx struct {
	pgx.Tx
	n int
}

func (c *countingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	c.n++
	return c.Tx.Exec(ctx, sql, args...)
}

func (c *countingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.n++
	return c.Tx.Query(ctx, sql, args...)
}

func (c *countingTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.n++
	return c.Tx.QueryRow(ctx, sql, args...)
}

func TestBatchStatementCountBounded(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()

	// 50 resting sells + 50 crossing buys at one price: 100 placements,
	// 50 fills, both sides of every fill completing.
	var batch []decoded
	for i := 0; i < 50; i++ {
		batch = append(batch,
			decoded{envID: fmt.Sprintf("bc-sell-%d", i),
				cmd: placeCmd(fmt.Sprintf("bs-%d", i), "alice", "sell", "limit", "50000.10", "0.0005")},
			decoded{envID: fmt.Sprintf("bc-buy-%d", i),
				cmd: placeCmd(fmt.Sprintf("bb-%d", i), "bob", "buy", "limit", "50000.10", "0.0005")},
		)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ct := &countingTx{Tx: tx}
	fresh, err := recordDeduped(ctx, ct, batch)
	if err != nil {
		t.Fatalf("recordDeduped: %v", err)
	}
	if len(fresh) != len(batch) {
		t.Fatalf("fresh = %d, want all %d commands", len(fresh), len(batch))
	}
	markets, cmds := toPollCommands(fresh)
	if err := s.engine.applyBatchTx(ctx, ct, markets, cmds); err != nil {
		t.Fatalf("applyBatchTx: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	t.Logf("batch of %d commands persisted in %d statements", len(batch), ct.n)
	if ct.n > 15 {
		t.Fatalf("batch used %d statements, want <= 15", ct.n)
	}

	// Effects: every order filled, no open orders left on the book.
	// (Direct fills count: no served surface counts fill rows — this is
	// a fold tripwire read, per the review checklist's exception.)
	var fills int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM fills WHERE market = 'BTC/USDT'`).Scan(&fills); err != nil {
		t.Fatal(err)
	}
	if fills != 50 {
		t.Fatalf("fills = %d, want 50", fills)
	}
	for _, st := range s.engine.Status() {
		if st.Market == "BTC/USDT" && st.OpenOrders != 0 {
			t.Fatalf("BTC/USDT open orders = %d, want 0", st.OpenOrders)
		}
	}

	// Redelivery of the same batch dedupes in ONE insert: nothing fresh.
	tx2, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx2.Rollback(ctx)
	ct2 := &countingTx{Tx: tx2}
	fresh2, err := recordDeduped(ctx, ct2, batch)
	if err != nil {
		t.Fatalf("recordDeduped redelivery: %v", err)
	}
	if len(fresh2) != 0 {
		t.Fatalf("redelivery produced %d fresh commands, want 0", len(fresh2))
	}
	if ct2.n != 1 {
		t.Fatalf("redelivery dedupe used %d statements, want exactly 1", ct2.n)
	}
}
