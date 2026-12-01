package market

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"time"

	"github.com/shopspring/decimal"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/syaikhipin/malxchange/internal/events"
	"github.com/syaikhipin/malxchange/internal/money"
)

// TickerWindow is the rolling window every Ticker summarizes (ticket #32:
// the 24h range and Turnover).
const TickerWindow = 24 * time.Hour

// WindowFill is one Fill inside the rolling window, as read from the
// Market's own trade history (the sanitized trades table from #30). A
// Trade is the market-wide record of a Fill pair (GLOSSARY); price and
// Turnover are ADR-0005 decimals parsed from the NUMERIC columns.
type WindowFill struct {
	ID       string          // fill ID (the trade.fill envelope ID)
	Price    decimal.Decimal // quote price per base unit
	Turnover decimal.Decimal // quote-side value of the Fill
	At       time.Time       // traded_at
}

// FoldTicker folds one Market's window Fills into its Ticker: last price,
// 24h high, 24h low, 24h Turnover. The fold is a pure function of (now,
// fills) — same history, same answer, in any fold order — so the Ticker
// carries no rebuild state (spec decision, ticket #32). The window is
// [now-24h, now]: a Fill exactly at the lower boundary is inside the
// window, a Fill one nanosecond older has rolled out. All arithmetic is
// decimal-exact (ADR-0005) — high/low compare as decimals, Turnover sums
// exactly, and Last is the newest Fill's price with newest decided by
// (traded_at, fill ID) so same-instant Fills are deterministic. A window
// with no Fills answers empty (see events.Ticker).
func FoldTicker(market string, now time.Time, fills []WindowFill) events.Ticker {
	cutoff := now.Add(-TickerWindow)
	have := false
	var high, low, turnover, last decimal.Decimal
	var lastID string
	var lastAt time.Time
	for _, f := range fills {
		if f.At.Before(cutoff) {
			continue // rolled out of the window
		}
		if !have {
			high, low, turnover, have = f.Price, f.Price, f.Turnover, true
		} else {
			if f.Price.Cmp(high) > 0 {
				high = f.Price
			}
			if f.Price.Cmp(low) < 0 {
				low = f.Price
			}
			turnover = turnover.Add(f.Turnover) // exact decimal sum
		}
		if !have || f.At.After(lastAt) || (f.At.Equal(lastAt) && f.ID > lastID) {
			have = true
			last, lastID, lastAt = f.Price, f.ID, f.At
		}
	}
	if !have {
		return events.Ticker{Market: market, Turnover: decimal.Zero.String()}
	}
	return events.Ticker{
		Market: market, Last: last.String(), High: high.String(),
		Low: low.String(), Turnover: turnover.String(),
	}
}

// windowFills reads one Market's in-window trade history oldest first —
// the same [now-24h, now] boundary FoldTicker applies, so the query and
// the fold can never disagree about what is inside. Money values come
// back as NUMERIC text and parse at the ADR-0005 boundary.
func windowFills(ctx context.Context, db DB, market string, now time.Time) ([]WindowFill, error) {
	rows, err := db.Query(ctx, `
		SELECT fill_id, price::text, turnover::text, traded_at
		FROM trades
		WHERE market = $1 AND traded_at >= $2
		ORDER BY traded_at ASC, fill_id ASC`, market, now.Add(-TickerWindow))
	if err != nil {
		return nil, fmt.Errorf("window fills %s: %w", market, err)
	}
	defer rows.Close()
	var out []WindowFill
	for rows.Next() {
		var f WindowFill
		var price, turnover string
		if err := rows.Scan(&f.ID, &price, &turnover, &f.At); err != nil {
			return nil, fmt.Errorf("window fills %s: %w", market, err)
		}
		if f.Price, err = money.Parse(price); err != nil {
			return nil, fmt.Errorf("window fills %s: price %q: %w", market, price, err)
		}
		if f.Turnover, err = money.Parse(turnover); err != nil {
			return nil, fmt.Errorf("window fills %s: turnover %q: %w", market, turnover, err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ComputeTicker answers the Market's current Ticker: the pure fold over
// its own trade history, the same computation the publish loop puts on
// the ticker topic — REST and the stream cannot disagree.
func ComputeTicker(ctx context.Context, db DB, market string, now time.Time) (events.Ticker, error) {
	fills, err := windowFills(ctx, db, market, now)
	if err != nil {
		return events.Ticker{}, err
	}
	return FoldTicker(market, now, fills), nil
}

// ComputeTickers answers every known Market's Ticker in ONE query
// (issue #101): the known-Markets set — any Market with config (the
// market.updated copy from #33), trade history, or a last-known Depth
// publish, so a zero-Fill Market publishes its empty summary too —
// LEFT JOINed to a per-Market aggregate over the 24h window. The pre-fix
// pass ran the enumeration plus one window read per Market per second,
// and the /tickers handler repeated the N+1 per request.
//
// The aggregate mirrors FoldTicker exactly: high/low are the window's
// price extremes, Turnover the exact sum, and Last the price of the
// newest Fill with newest decided by (traded_at, fill ID) — the ID
// compared under COLLATE "C" so the ordering is bytewise, matching the
// Go fold's string comparison. Values cross as NUMERIC text and render
// through money.Parse, so the strings are byte-identical to the fold's.
// A known Market with no in-window Fills gets the empty Ticker.
func ComputeTickers(ctx context.Context, db DB, now time.Time) (map[string]events.Ticker, error) {
	rows, err := db.Query(ctx, `
		WITH known AS (
			SELECT market FROM markets
			UNION
			SELECT market FROM trades
			UNION
			SELECT market FROM depth_levels
		), agg AS (
			SELECT market,
			       max(price)::text AS high,
			       min(price)::text AS low,
			       sum(turnover)::text AS turnover,
			       (array_agg(price ORDER BY traded_at DESC, fill_id COLLATE "C" DESC))[1]::text AS last
			FROM trades
			WHERE traded_at >= $1
			GROUP BY market
		)
		SELECT k.market, a.high, a.low, a.turnover, a.last
		FROM known k
		LEFT JOIN agg a ON a.market = k.market
		ORDER BY k.market`, now.Add(-TickerWindow))
	if err != nil {
		return nil, fmt.Errorf("compute tickers: %w", err)
	}
	defer rows.Close()
	out := map[string]events.Ticker{}
	for rows.Next() {
		var market string
		var high, low, turnover, last *string
		if err := rows.Scan(&market, &high, &low, &turnover, &last); err != nil {
			return nil, fmt.Errorf("compute tickers: %w", err)
		}
		t := events.Ticker{Market: market, Turnover: decimal.Zero.String()}
		if last != nil {
			render := func(name, raw string) (string, error) {
				d, err := money.Parse(raw)
				if err != nil {
					return "", fmt.Errorf("compute tickers %s: %s %q: %w", market, name, raw, err)
				}
				return d.String(), nil
			}
			var err error
			if t.Last, err = render("last", *last); err != nil {
				return nil, err
			}
			if t.High, err = render("high", *high); err != nil {
				return nil, err
			}
			if t.Low, err = render("low", *low); err != nil {
				return nil, err
			}
			if t.Turnover, err = render("turnover", *turnover); err != nil {
				return nil, err
			}
		}
		out[market] = t
	}
	return out, rows.Err()
}

// tickerEmit is one decided publish: the envelope, its full wire form,
// and the marshaled Ticker payload the loop records as the published
// state — but only once the broker acked the produce.
type tickerEmit struct {
	env   events.Envelope
	body  []byte
	state string
}

// tickerPass decides what one publish pass emits: a Market publishes only
// when its Ticker differs from the last one actually published for it —
// the in-memory cadence state (single-replica stance) that keeps the loop
// at most one message per Market per pass. The pass is a pure gate: it
// reads published and never writes it — the producing loop records a
// Market's state only after the broker acked its produce, so a failed
// produce is re-decided and retried wholesale on the next pass. Markets
// are visited in sorted order and each carries the Market as record key,
// so no caller can observe map order. Envelope ids are deterministic per
// (Market, second) — a restart or produce retry within the same second
// can only re-send a byte-identical message (the SweepTTL deterministic-id
// precedent).
func tickerPass(now time.Time, tickers map[string]events.Ticker, published map[string]string) []tickerEmit {
	markets := make([]string, 0, len(tickers))
	for m := range tickers {
		markets = append(markets, m)
	}
	sort.Strings(markets)
	out := make([]tickerEmit, 0, len(markets))
	for _, m := range markets {
		body, err := json.Marshal(tickers[m])
		if err != nil {
			// events.Ticker is all strings; marshaling cannot fail.
			panic(fmt.Sprintf("marshal ticker %s: %v", m, err))
		}
		if string(body) == published[m] {
			continue
		}
		id := "ticker:" + m + ":" + strconv.FormatInt(now.Unix(), 10)
		env, raw, err := events.New(id, m, events.TopicTicker, now, tickers[m])
		if err != nil {
			panic(fmt.Sprintf("build ticker envelope %s: %v", m, err))
		}
		out = append(out, tickerEmit{env: env, body: raw, state: string(body)})
	}
	return out
}

// tickerPublishEvery is the publish cadence: one pass per second, so a
// Market publishes at most one message per second no matter how fast
// Fills land (ticket #32).
const tickerPublishEvery = time.Second

// PublishTickers is the Ticker publish loop: once per cadence, enumerate
// the known Markets, fold each one's Ticker from its own trade history,
// and publish what changed onto the ticker topic. A failed pass is logged
// and retried on the next tick (the SweepTTL precedent for paced loops):
// a missed sample is harmless because the next pass republishes anything
// still different from the last published state.
func PublishTickers(ctx context.Context, db Pool, log *slog.Logger, cl *kgo.Client) error {
	t := time.NewTicker(tickerPublishEvery)
	defer t.Stop()
	published := make(map[string]string)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if err := publishPass(ctx, db, log, cl, published); err != nil {
				log.Warn("market: ticker publish pass", "err", err)
			}
		}
	}
}

// publishPass computes and produces one pass. The gate (tickerPass) picks
// what to send; produceTickerEmits produces each envelope synchronously
// and records the published state only after the broker acked it, so a
// failed produce is retried wholesale on the next pass.
func publishPass(ctx context.Context, db Pool, log *slog.Logger, cl *kgo.Client, published map[string]string) error {
	now := time.Now().UTC()
	tickers, err := ComputeTickers(ctx, db, now)
	if err != nil {
		return err
	}
	// ProduceSync's promise wait does not unblock on a canceled context,
	// so each produce carries its own deadline: a wedged broker fails
	// this pass (warned, retried next tick) and the loop keeps answering
	// ctx.Done within the bound.
	produce := func(rec *kgo.Record) error {
		pctx, cancel := context.WithTimeout(ctx, produceDeadline)
		defer cancel()
		return cl.ProduceSync(pctx, rec).FirstErr()
	}
	return produceTickerEmits(produce, tickerPass(now, tickers, published), published)
}

// produceTickerEmits produces each decided publish through produce and
// records the published state only after produce reported the broker's
// ack. A produce that fails records nothing and aborts the pass, so the
// next pass re-decides the same Market and retries wholesale.
func produceTickerEmits(produce func(*kgo.Record) error, emits []tickerEmit, published map[string]string) error {
	for _, emit := range emits {
		if err := produce(&kgo.Record{
			Topic: events.TopicTicker, Key: []byte(emit.env.Key), Value: emit.body,
		}); err != nil {
			return fmt.Errorf("publish ticker %s: %w", emit.env.Key, err)
		}
		published[emit.env.Key] = emit.state
	}
	return nil
}

// produceDeadline bounds one ProduceSync wait; the pass retries on the
// next tick, so a timed-out publish only delays that sample.
const produceDeadline = 10 * time.Second
