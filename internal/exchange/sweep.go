package exchange

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/syaikhipin/malxchange/internal/engine"
	"github.com/syaikhipin/malxchange/internal/events"
)

// SweepTTL expires resting Orders past their Market's TTL as ordinary
// cancel commands on order.command (ADR-0010: no DB-direct cancellation
// path exists). Envelope ids are deterministic per order ("ttl:<id>") so
// a restart or redelivery can never double-cancel.
func SweepTTL(ctx context.Context, e *Engine, cl *kgo.Client) error {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			rows, err := e.Pool.Query(ctx, `
				SELECT o.id, o.market, o.member_id
				FROM orders o JOIN markets m ON m.symbol = o.market
				WHERE o.status='open'
				  AND m.ttl_seconds IS NOT NULL
				  AND o.created_at + (m.ttl_seconds * interval '1 second') < now()`)
			if err != nil {
				e.Log.Warn("ttl sweep query", "err", err)
				continue
			}
			type exp struct{ id, market, member string }
			var due []exp
			for rows.Next() {
				var x exp
				if err := rows.Scan(&x.id, &x.market, &x.member); err != nil {
					break
				}
				due = append(due, x)
			}
			rows.Close()
			for _, x := range due {
				cmd := events.OrderCommand{Op: "ttl-cancel", OrderID: x.id, Member: x.member, Market: x.market}
				_, body, err := events.New("ttl:"+x.id, x.market, events.TopicOrderCommand, time.Now().UTC(), cmd)
				if err == nil {
					err = cl.ProduceSync(ctx, &kgo.Record{
						Topic: events.TopicOrderCommand, Key: []byte(x.market), Value: body,
					}).FirstErr()
				}
				if err != nil {
					e.Log.Warn("ttl cancel produce", "order", x.id, "err", err) // retried next tick? no —
					// deterministic id means a later retry is deduped safe; keep going
				}
			}
		}
	}
}

// WatchConfig live-applies market config every few seconds (ADR-0009):
// halt/resume follows `enabled`; fees, collars, and minimums take effect
// at fill/validation time straight from the cfg map; tick/lot/scale
// changes are REFUSED while orders rest (the freeze guard — admin edits
// land with #25, this is the engine-side backstop). A refused
// quantization change is also reverted in the markets row, so the table
// reconciles back to the spec the engine is actually running instead
// of diverging until a restart (audit #108). New markets get a fresh
// book. Every accepted change is published as market.updated
// (ticket #29); a failed publish leaves memory untouched and the next
// tick retries.
func WatchConfig(ctx context.Context, e *Engine, every time.Duration) error {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			cfgs, err := LoadMarkets(ctx, e.Pool)
			if err != nil {
				e.Log.Warn("config reload", "err", err)
				continue
			}
			if err := e.applyConfig(ctx, cfgs); err != nil {
				e.Log.Warn("config apply", "err", err) // retried next tick
			}
		}
	}
}

// applyConfig diffs the reloaded configs against the live ones and
// applies accepted changes: unknown Markets get a fresh book, quantization
// moves are refused while orders rest, halt/resume follows enabled, and
// every accepted change is published as one market.updated through the
// outbox (ticket #29). The events are inserted BEFORE the in-memory
// switch, inside the same lock hold, so the durable event exists exactly
// when the change applies; a failed insert applies nothing and the next
// watch tick retries.
func (e *Engine) applyConfig(ctx context.Context, cfgs map[string]MarketCfg) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	// Pass 1: decide which changes are accepted, in stable Market order
	// (map iteration is random; publish order must be deterministic).
	markets := make([]string, 0, len(cfgs))
	for market := range cfgs {
		markets = append(markets, market)
	}
	slices.Sort(markets)

	var accepted []MarketCfg
	var refused []MarketCfg
	for _, market := range markets {
		cfg := cfgs[market]
		old, known := e.cfgs[market]
		if !known || e.books[market] == nil {
			accepted = append(accepted, cfg) // new Market: full row surfaces
			continue
		}
		if old.quant() != cfg.quant() && e.openCountLocked(market) > 0 {
			e.Log.Error("market config edit REFUSED: quantization change with resting orders",
				"market", market, "open", e.openCountLocked(market),
				"old", old.quant(), "new", cfg.quant())
			refused = append(refused, cfg)
			continue // keep the old, working spec; publish nothing
		}
		if old.changed(cfg) {
			accepted = append(accepted, cfg)
		}
	}
	if len(refused) > 0 {
		e.revertRefusedQuantization(ctx, refused)
	}
	if len(accepted) == 0 {
		return nil
	}

	if err := pgx.BeginFunc(ctx, e.Pool, func(tx pgx.Tx) error {
		for _, cfg := range accepted {
			if err := enqueueMarketUpdated(ctx, tx, e.OB, cfg); err != nil {
				return fmt.Errorf("publish market.updated for %s: %w", cfg.Market, err)
			}
		}
		return nil
	}); err != nil {
		return err
	}

	// Pass 2: apply what was published.
	for _, cfg := range accepted {
		market := cfg.Market
		old, known := e.cfgs[market]
		if !known || e.books[market] == nil {
			e.books[market] = engine.NewBook(cfg.Spec())
			e.cfgs[market] = cfg
			e.ready[market] = true
			e.Log.Info("market loaded", "market", market, "enabled", cfg.Enabled)
			continue
		}
		if old.quant() != cfg.quant() {
			// allowed with an empty book: swap in a fresh book at the new spec
			e.books[market] = engine.NewBook(cfg.Spec())
		}
		if old.Enabled != cfg.Enabled {
			cmd := engine.Command{Halt: true}
			if cfg.Enabled {
				cmd = engine.Command{Resume: true}
			}
			e.books[market].Batch([]engine.Command{cmd})
			e.Log.Info("market halt state changed", "market", market, "enabled", cfg.Enabled)
		}
		e.cfgs[market] = cfg
	}
	return nil
}

func (e *Engine) openCountLocked(market string) int {
	st := e.books[market].State()
	return len(st.OpenLimit) + len(st.OpenMkt)
}

// revertRefusedQuantization reconciles the markets table with the spec
// the engine kept after a freeze-guard refusal (audit #108): the row's
// quantization fields are written back to the live values, so the table
// stops carrying a spec no engine run would apply — left in place, the
// next restart would recover resting Orders onto that grid, and any
// Order not whole on it now aborts recovery (see restoredOrder). The
// write is optimistic on the refused values: if the row moved again
// since the refusal (a newer edit), it is left alone and the next watch
// tick re-diffs. Only the quantization fields are reverted — any other
// field the same edit carried still differs afterwards and is accepted
// (and published) by a later tick. A failed revert is logged, never
// fatal: the in-memory refusal stands either way, and the next tick
// retries the reconciliation.
func (e *Engine) revertRefusedQuantization(ctx context.Context, refused []MarketCfg) {
	for _, cfg := range refused {
		live := e.cfgs[cfg.Market]
		tag, err := e.Pool.Exec(ctx, `
			UPDATE markets
			SET tick_size = $2, lot_size = $3, base_scale = $4, quote_scale = $5,
			    updated_at = now()
			WHERE symbol = $1
			  AND tick_size = $6 AND lot_size = $7 AND base_scale = $8 AND quote_scale = $9`,
			cfg.Market, live.TickSize, live.LotSize, live.BaseScale, live.QuoteScale,
			cfg.TickSize, cfg.LotSize, cfg.BaseScale, cfg.QuoteScale)
		switch {
		case err != nil:
			e.Log.Error("market config refusal revert failed", "market", cfg.Market, "err", err)
		case tag.RowsAffected() == 0:
			e.Log.Warn("market config refusal revert skipped: row changed since refusal",
				"market", cfg.Market)
		default:
			e.Log.Error("market config edit reverted in table: refused quantization restored to the live spec",
				"market", cfg.Market, "live", live.quant(), "refused", cfg.quant())
		}
	}
}

// StatusSnapshot is the internal engine status view (ADR-0010: replaces
// the legacy monitor endpoints; consumed by admin-api in #25).
type StatusSnapshot struct {
	Market     string `json:"market"`
	Ready      bool   `json:"ready"`
	Enabled    bool   `json:"enabled"`
	Halted     bool   `json:"halted"`
	OpenOrders int    `json:"openOrders"`
	LastSeq    uint64 `json:"lastSeq"`
}

func (e *Engine) Status() []StatusSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]StatusSnapshot, 0, len(e.books))
	for market, book := range e.books {
		st := book.State()
		out = append(out, StatusSnapshot{
			Market: market, Ready: e.ready[market], Enabled: e.cfgs[market].Enabled,
			Halted: st.Halted, OpenOrders: len(st.OpenLimit) + len(st.OpenMkt), LastSeq: st.Seq,
		})
	}
	// Map iteration order is random; callers index or diff snapshots by
	// market, so publish a stable market order.
	slices.SortFunc(out, func(a, b StatusSnapshot) int { return strings.Compare(a.Market, b.Market) })
	return out
}
