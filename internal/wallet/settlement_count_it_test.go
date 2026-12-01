//go:build integration

// Issue #76 acceptance: settling a 500-Fill batch through SettleEnvelope
// costs fewer than 8 statements per Fill (the pre-fix fold cost ~23:
// three per Post, an UPDATE + guard SELECT per settleHold, plus the
// inbox insert), and the Ledger still folds exactly to the Journal.
package wallet

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/syaikhipin/malxchange/internal/events"
	"github.com/syaikhipin/malxchange/internal/money"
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

func TestSettlementStatementCountPerFill(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()

	// Fund both sides (review-checklist rule: every Fill has a real hold
	// behind both orders).
	if err := Credit(ctx, s.pool, "alice", "USDT", KindAdjustment,
		"test faucet", "it76-faucet:alice", money.MustParse("100000"), "", "test"); err != nil {
		t.Fatal(err)
	}
	if err := Credit(ctx, s.pool, "bob", "BTC", KindAdjustment,
		"test faucet", "it76-faucet:bob", money.MustParse("10"), "", "test"); err != nil {
		t.Fatal(err)
	}

	const fills = 500
	envs := make([]events.Envelope, 0, fills)
	for i := 1; i <= fills; i++ {
		buyID := fmt.Sprintf("ob-%d", i)
		sellID := fmt.Sprintf("os-%d", i)
		if err := Freeze(ctx, s.pool, buyID, "alice", "BTC/USDT", "buy", "USDT", money.MustParse("10.00002")); err != nil {
			t.Fatalf("freeze buy %d: %v", i, err)
		}
		if err := Freeze(ctx, s.pool, sellID, "bob", "BTC/USDT", "sell", "BTC", money.MustParse("0.0002")); err != nil {
			t.Fatalf("freeze sell %d: %v", i, err)
		}
		fill := events.TradeFill{
			Market: "BTC/USDT", Seq: uint64(i),
			BuyOrderID: buyID, SellOrderID: sellID,
			BuyMemberID: "alice", SellMemberID: "bob", TakerSide: "buy",
			Price: "50000.10", Amount: "0.0002", Turnover: "10.00002", BuyTurnover: "10.00002",
			BuyFee: "0.0000002", SellFee: "0.01",
		}
		env, _, err := events.New(fmt.Sprintf("it76-fill-%d", i), "BTC/USDT",
			events.TopicTradeFill, time.Now().UTC(), fill)
		if err != nil {
			t.Fatal(err)
		}
		envs = append(envs, env)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ct := &countingTx{Tx: tx}
	for _, env := range envs {
		if err := SettleEnvelope(ctx, ct, env); err != nil {
			t.Fatalf("settle %s: %v", env.ID, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	per := float64(ct.n) / float64(fills)
	t.Logf("settled %d fills in %d statements (%.2f per fill)", fills, ct.n, per)
	if per >= 8 {
		t.Fatalf("statements per fill = %.2f, want < 8", per)
	}

	// The fold still holds for every Coin, and both holds fully settled.
	folds, err := VerifyFold(ctx, s.pool, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range folds {
		if !f.OK {
			t.Errorf("fold broken for %s: ledger %s/%s journal %s/%s",
				f.Coin, f.LedgerAvail, f.LedgerFrozen, f.JournalAvail, f.JournalFrozen)
		}
	}
	_, aFrozen := s.balance(t, "alice", "USDT")
	s.mustEqual(t, "alice USDT frozen", aFrozen, "0")
	_, bFrozen := s.balance(t, "bob", "BTC")
	s.mustEqual(t, "bob BTC frozen", bFrozen, "0")
}
