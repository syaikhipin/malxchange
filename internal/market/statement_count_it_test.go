//go:build integration

// Statement-count ITs for the market projection (issues #99, #100,
// #101): each projection step's query count is asserted behind a
// counting wrapper, and the derived rows are asserted identical to the
// reference computation (foldBar for Klines, the plate itself for Depth,
// ComputeTicker's Go fold for Tickers).
package market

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

// countingDB wraps a DB and counts Query calls (ComputeTickers' surface).
type countingDB struct {
	DB
	queries int
}

func (c *countingDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.queries++
	return c.DB.Query(ctx, sql, args...)
}

// TestKlineFoldStatementCountAndEquivalence (issue #99): projecting one
// Fill costs the trades INSERT plus ONE kline upsert for all eight
// intervals (was 17 statements), and the stored bars equal the foldBar
// reference fold of the same Fill sequence — covering a fresh bucket, an
// in-bucket update, an out-of-order Fill that moves the open, and a
// next-day Fill.
func TestKlineFoldStatementCountAndEquivalence(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()

	base := time.Date(2026, 1, 5, 10, 0, 30, 0, time.UTC) // a Monday
	fills := []struct {
		at                      time.Time
		seq                     uint64
		price, amount, turnover string
	}{
		{base, 1, "100", "1", "100"},                         // fresh buckets everywhere
		{base.Add(40 * time.Second), 2, "110", "2", "220"},   // same 1m bucket: close/high move
		{base.Add(-20 * time.Second), 3, "90", "1.5", "135"}, // earlier instant, same 1m bucket: open/low move
		{base.Add(26 * time.Hour), 4, "105", "1", "105"},     // next day: fresh sub-week buckets
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ct := &countingTx{Tx: tx}
	for i, fl := range fills {
		f := events.TradeFill{
			Market: "BTC/USDT", Seq: fl.seq, TakerSide: "buy",
			Price: fl.price, Amount: fl.amount, Turnover: fl.turnover,
		}
		env := events.Envelope{
			ID: fmt.Sprintf("it99-fill-%d", i), Type: events.TopicTradeFill,
			Key: "BTC/USDT", OccurredAt: fl.at,
		}
		before := ct.n
		if err := applyFill(ctx, ct, env, f); err != nil {
			t.Fatalf("applyFill seq %d: %v", fl.seq, err)
		}
		if got := ct.n - before; got > 3 {
			t.Fatalf("projecting fill seq %d used %d statements, want <= 3", fl.seq, got)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}

	// Reference fold: foldBar over the same points, per interval/bucket.
	type barKey struct {
		iv     Interval
		bucket time.Time
	}
	want := map[barKey]barState{}
	for _, fl := range fills {
		p := fillPoint{
			At: fl.at.UTC(), Seq: int64(fl.seq),
			Price: money.MustParse(fl.price), Amount: money.MustParse(fl.amount),
			Turnover: money.MustParse(fl.turnover),
		}
		for _, iv := range StoredIntervals {
			k := barKey{iv, bucketOpen(p.At, iv)}
			want[k] = foldBar(want[k], p)
		}
	}

	rows, err := s.pool.Query(ctx, `
		SELECT "interval", bucket_open, open::text, high::text, low::text, close::text,
		       amount::text, turnover::text, fill_count, first_at, first_seq, last_at, last_seq
		FROM klines WHERE market = 'BTC/USDT'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var ivs, open, high, low, cls, amount, turnover string
		var bucket, firstAt, lastAt time.Time
		var fillCount, firstSeq, lastSeq int64
		if err := rows.Scan(&ivs, &bucket, &open, &high, &low, &cls,
			&amount, &turnover, &fillCount, &firstAt, &firstSeq, &lastAt, &lastSeq); err != nil {
			t.Fatal(err)
		}
		k := barKey{Interval(ivs), bucket}
		w, ok := want[k]
		if !ok {
			t.Fatalf("unexpected stored bar %v", k)
		}
		eq := func(name, got string, wantDec interface{ String() string }) {
			t.Helper()
			if !money.MustParse(got).Equal(money.MustParse(wantDec.String())) {
				t.Errorf("bar %v %s = %s, want %s", k, name, got, wantDec.String())
			}
		}
		eq("open", open, w.Open)
		eq("high", high, w.High)
		eq("low", low, w.Low)
		eq("close", cls, w.Close)
		eq("amount", amount, w.Amount)
		eq("turnover", turnover, w.Turnover)
		if fillCount != w.Fills {
			t.Errorf("bar %v fill_count = %d, want %d", k, fillCount, w.Fills)
		}
		if !firstAt.Equal(w.FirstAt) || firstSeq != w.FirstSeq || !lastAt.Equal(w.LastAt) || lastSeq != w.LastSeq {
			t.Errorf("bar %v keys = (%s,%d)-(%s,%d), want (%s,%d)-(%s,%d)",
				k, firstAt, firstSeq, lastAt, lastSeq, w.FirstAt, w.FirstSeq, w.LastAt, w.LastSeq)
		}
		delete(want, k)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(want) != 0 {
		t.Fatalf("%d expected bars missing from storage: %v", len(want), want)
	}
}

// TestDepthStatementCountAndContents (issue #100): a two-sided plate of
// 100 levels per side persists in 4 statements (was 202), with identical
// depth_levels; a one-sided publish replaces only its side; an explicitly
// empty side clears in 1.
func TestDepthStatementCountAndContents(t *testing.T) {
	s := newStack(t)
	ctx := context.Background()

	levels := func(start, n int) []events.PlateLevel {
		out := make([]events.PlateLevel, n)
		for i := range out {
			out[i] = events.PlateLevel{
				Price:  fmt.Sprintf("%d", start+i),
				Amount: fmt.Sprintf("0.%03d", i+1),
			}
		}
		return out
	}
	plate := events.Plate{Market: "BTC/USDT", Bids: levels(50000, 100), Asks: levels(60000, 100)}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ct := &countingTx{Tx: tx}
	env := events.Envelope{ID: "it100-plate-1", Type: events.TopicMarketPlate, Key: "BTC/USDT", OccurredAt: time.Now().UTC()}
	if err := applyPlate(ctx, ct, env, plate); err != nil {
		t.Fatalf("applyPlate: %v", err)
	}
	if ct.n > 4 {
		t.Fatalf("two-sided plate used %d statements, want <= 4", ct.n)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}

	assertSide := func(side string, want []events.PlateLevel) {
		t.Helper()
		rows, err := s.pool.Query(ctx, `
			SELECT price::text, amount::text FROM depth_levels
			WHERE market = 'BTC/USDT' AND side = $1 ORDER BY price`, side)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []events.PlateLevel
		for rows.Next() {
			var lv events.PlateLevel
			if err := rows.Scan(&lv.Price, &lv.Amount); err != nil {
				t.Fatal(err)
			}
			// NUMERIC text normalizes (0.001 stays 0.001; compare as decimals).
			lv.Price = money.MustParse(lv.Price).String()
			lv.Amount = money.MustParse(lv.Amount).String()
			got = append(got, lv)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("side %s has %d levels, want %d", side, len(got), len(want))
		}
		wantByPrice := map[string]string{}
		for _, lv := range want {
			wantByPrice[money.MustParse(lv.Price).String()] = money.MustParse(lv.Amount).String()
		}
		for _, lv := range got {
			if wantByPrice[lv.Price] != lv.Amount {
				t.Fatalf("side %s level %s amount = %s, want %s", side, lv.Price, lv.Amount, wantByPrice[lv.Price])
			}
		}
	}
	assertSide("buy", plate.Bids)
	assertSide("sell", plate.Asks)

	// One-sided publish: only the buy side is replaced (2 statements).
	tx2, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ct2 := &countingTx{Tx: tx2}
	one := events.Plate{Market: "BTC/USDT", Bids: levels(40000, 3)}
	if err := applyPlate(ctx, ct2, env, one); err != nil {
		t.Fatalf("applyPlate one-sided: %v", err)
	}
	if ct2.n != 2 {
		t.Fatalf("one-sided plate used %d statements, want 2", ct2.n)
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	assertSide("buy", one.Bids)
	assertSide("sell", plate.Asks) // untouched

	// Explicitly empty side: clears with the DELETE alone.
	tx3, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ct3 := &countingTx{Tx: tx3}
	empty := events.Plate{Market: "BTC/USDT", Bids: []events.PlateLevel{}}
	if err := applyPlate(ctx, ct3, env, empty); err != nil {
		t.Fatalf("applyPlate empty side: %v", err)
	}
	if ct3.n != 1 {
		t.Fatalf("empty-side plate used %d statements, want 1", ct3.n)
	}
	if err := tx3.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	assertSide("buy", nil)
	assertSide("sell", plate.Asks)
}

// TestComputeTickersSingleQueryAndIdentical (issue #101): the all-market
// Ticker computation issues exactly ONE query regardless of market
// count, and its results are byte-identical to the per-Market Go fold
// (ComputeTicker) on the same fixture.
func TestComputeTickersSingleQueryAndIdentical(t *testing.T) {
	s := newStack(t)
	s.newConsumer("tickers-batch-1")
	s.seedTickerFills(t, time.Now())

	// A second Market known only through its Depth publish.
	s.producePlate(t, "it101-plate-eth", time.Now(), events.Plate{
		Market: "ETH/USDT",
		Bids:   []events.PlateLevel{{Price: "3000", Amount: "4"}},
	})
	s.drain(t)

	now := time.Now().UTC()
	cdb := &countingDB{DB: s.pool}
	all, err := ComputeTickers(context.Background(), cdb, now)
	if err != nil {
		t.Fatalf("ComputeTickers: %v", err)
	}
	if cdb.queries != 1 {
		t.Fatalf("ComputeTickers issued %d queries, want exactly 1", cdb.queries)
	}
	if len(all) != 2 {
		t.Fatalf("ComputeTickers returned %d markets, want 2: %v", len(all), all)
	}
	for market, got := range all {
		want, err := ComputeTicker(context.Background(), s.pool, market, now)
		if err != nil {
			t.Fatalf("ComputeTicker %s: %v", market, err)
		}
		if got != want {
			t.Errorf("%s: ComputeTickers = %+v, ComputeTicker = %+v — must be byte-identical", market, got, want)
		}
	}
}
