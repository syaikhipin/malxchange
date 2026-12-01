package exchange

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/syaikhipin/malxchange/internal/engine"
	"github.com/syaikhipin/malxchange/internal/events"
	"github.com/syaikhipin/malxchange/internal/money"
	"github.com/syaikhipin/malxchange/internal/outbox"
)

// applyEvents persists one market's engine events inside the caller's
// batch transaction: order rows, fill rows, and the outbox events
// (trade.fill, order.completed, cancel.rejected, market.plate). All of it
// commits or none of it does — Postgres is the fold state (ADR-0010).
//
// The writes are collected while the events are walked and flushed as a
// handful of multi-row queries (issue #77): one orders INSERT, one fills
// INSERT, one accrual UPDATE with per-order deltas aggregated in Go, one
// status-flip UPDATE, one outbox INSERT — independent of how many events
// the batch carried. Flush order matters: inserts land first, accruals
// run while every order is still 'open' (its flip is in this same flush),
// flips last among the row writes.
func applyEvents(ctx context.Context, tx pgx.Tx, cfg MarketCfg, evs []engine.Event, ob *outbox.Outbox) error {
	b := &eventBatch{cfg: cfg, accruals: map[string]*accrual{}}
	for _, ev := range evs {
		if ev.Placed != nil {
			b.addOrder(ev.Placed)
		}
		if ev.Canceled != nil {
			b.addFlip(ev.Canceled.ID, "canceled")
			msg, err := completedMessage(cfg, ev.Canceled, "canceled")
			if err != nil {
				return err
			}
			b.msgs = append(b.msgs, msg)
		}
		for _, f := range ev.Fills {
			fees := feesForFill(cfg, f)
			b.addFill(f, fees)
			b.accrue(f)
			msg, err := fillMessage(cfg, f, fees)
			if err != nil {
				return err
			}
			b.msgs = append(b.msgs, msg)
		}
		for _, done := range ev.Completed {
			b.addFlip(done.ID, "filled")
			msg, err := completedMessage(cfg, done, "filled")
			if err != nil {
				return err
			}
			b.msgs = append(b.msgs, msg)
		}
		if ev.PlateBuy != nil || ev.PlateSell != nil {
			msg, err := plateMessage(cfg, ev.PlateBuy, ev.PlateSell)
			if err != nil {
				return err
			}
			b.msgs = append(b.msgs, msg)
		}
	}
	return b.flush(ctx, tx, ob)
}

// accrual is one order's aggregated fill progress within a batch: the
// filled amount (base) and turnover (quote) summed over every fill that
// touched the order, on whichever side it sat.
type accrual struct {
	amount   decimal.Decimal
	turnover decimal.Decimal
}

// statusFlip is one order's terminal transition within a batch.
type statusFlip struct {
	id, status string
}

// eventBatch accumulates one market's writes for applyEvents' flush.
type eventBatch struct {
	cfg      MarketCfg
	orders   []orderRow
	fills    []fillRow
	accruals map[string]*accrual
	accOrder []string // accrual keys in first-seen order (stable flush)
	flips    []statusFlip
	msgs     []outbox.Message
}

type orderRow struct {
	id, member, side, kind string
	price                  *string
	amount, filled         string
	turnover               string
	seq                    int64
}

type fillRow struct {
	seq                                  int64
	buyID, sellID, buyMember, sellMember string
	takerSide                            string
	price, amount, turnover, buyTurnover string
	buyFee, sellFee                      string
}

func (b *eventBatch) addOrder(o *engine.PlacedOrder) {
	spec := b.cfg.Spec()
	var price *string
	if o.Kind == engine.Limit {
		s := spec.PriceString(o.PriceTicks)
		price = &s
	}
	// amount column: base amount, or the quote budget for market buys
	amt := spec.AmountString(o.AmountLots)
	if o.Kind == engine.Market && o.Side == engine.Buy {
		amt = spec.MoneyString(o.BudgetRaw)
	}
	b.orders = append(b.orders, orderRow{
		id: o.ID, member: o.MemberID, side: o.Side.String(), kind: o.Kind.String(),
		price: price, amount: amt,
		filled: spec.AmountString(o.TradedLots), turnover: spec.MoneyString(o.TurnoverRaw),
		seq: int64(o.Seq),
	})
}

func (b *eventBatch) addFill(f engine.Fill, fees fillFees) {
	spec := b.cfg.Spec()
	b.fills = append(b.fills, fillRow{
		seq: int64(f.Seq), buyID: f.BuyOrderID, sellID: f.SellOrderID,
		buyMember: f.BuyMemberID, sellMember: f.SellMemberID,
		takerSide:   f.TakerSide.String(),
		price:       spec.PriceString(f.PriceTicks),
		amount:      spec.AmountString(f.AmountLots),
		turnover:    spec.MoneyString(f.TurnoverRaw),
		buyTurnover: spec.MoneyString(f.BuyTurnoverRaw),
		buyFee:      spec.BaseMoneyString(fees.BuyFeeRaw),
		sellFee:     spec.MoneyString(fees.SellFeeRaw),
	})
}

// accrue aggregates one fill's progress onto both order rows. The buy
// side's turnover includes burned dust (BuyTurnoverRaw). Aggregation in
// Go is what makes a self-trade (same order on both sides — impossible
// here, but the same resting order in many fills is routine) land as one
// delta per order.
func (b *eventBatch) accrue(f engine.Fill) {
	spec := b.cfg.Spec()
	amt := money.MustParse(spec.AmountString(f.AmountLots))
	add := func(id string, turnoverRaw int64) {
		a := b.accruals[id]
		if a == nil {
			a = &accrual{}
			b.accruals[id] = a
			b.accOrder = append(b.accOrder, id)
		}
		a.amount = a.amount.Add(amt)
		a.turnover = a.turnover.Add(money.MustParse(spec.MoneyString(turnoverRaw)))
	}
	add(f.BuyOrderID, f.BuyTurnoverRaw)
	add(f.SellOrderID, f.TurnoverRaw)
}

func (b *eventBatch) addFlip(id, status string) {
	b.flips = append(b.flips, statusFlip{id: id, status: status})
}

// flush executes the collected writes: inserts → accruals → flips →
// outbox, one query each.
func (b *eventBatch) flush(ctx context.Context, tx pgx.Tx, ob *outbox.Outbox) error {
	if err := b.flushOrders(ctx, tx); err != nil {
		return err
	}
	if err := b.flushFills(ctx, tx); err != nil {
		return err
	}
	if err := b.flushAccruals(ctx, tx); err != nil {
		return err
	}
	if err := b.flushFlips(ctx, tx); err != nil {
		return err
	}
	return ob.EnqueueBatch(ctx, tx, b.msgs)
}

func (b *eventBatch) flushOrders(ctx context.Context, tx pgx.Tx) error {
	if len(b.orders) == 0 {
		return nil
	}
	var sb strings.Builder
	sb.WriteString(`INSERT INTO orders (id, market, member_id, side, kind, price, amount, filled_amount, turnover, status, seq) VALUES `)
	args := make([]any, 0, len(b.orders)*10)
	for i, o := range b.orders {
		if i > 0 {
			sb.WriteByte(',')
		}
		n := len(args)
		fmt.Fprintf(&sb, "($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,'open',$%d)",
			n+1, n+2, n+3, n+4, n+5, n+6, n+7, n+8, n+9, n+10)
		args = append(args, o.id, b.cfg.Market, o.member, o.side, o.kind,
			o.price, o.amount, o.filled, o.turnover, o.seq)
	}
	sb.WriteString(` ON CONFLICT (id) DO NOTHING`)
	_, err := tx.Exec(ctx, sb.String(), args...)
	return err
}

func (b *eventBatch) flushFills(ctx context.Context, tx pgx.Tx) error {
	if len(b.fills) == 0 {
		return nil
	}
	var sb strings.Builder
	sb.WriteString(`INSERT INTO fills (market, seq, buy_order_id, sell_order_id, buy_member_id, sell_member_id, taker_side, price, amount, turnover, buy_turnover, buy_fee, sell_fee) VALUES `)
	args := make([]any, 0, len(b.fills)*13)
	for i, f := range b.fills {
		if i > 0 {
			sb.WriteByte(',')
		}
		n := len(args)
		fmt.Fprintf(&sb, "($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
			n+1, n+2, n+3, n+4, n+5, n+6, n+7, n+8, n+9, n+10, n+11, n+12, n+13)
		args = append(args, b.cfg.Market, f.seq, f.buyID, f.sellID, f.buyMember, f.sellMember,
			f.takerSide, f.price, f.amount, f.turnover, f.buyTurnover, f.buyFee, f.sellFee)
	}
	sb.WriteString(` ON CONFLICT (market, seq) DO NOTHING`)
	_, err := tx.Exec(ctx, sb.String(), args...)
	return err
}

func (b *eventBatch) flushAccruals(ctx context.Context, tx pgx.Tx) error {
	if len(b.accOrder) == 0 {
		return nil
	}
	var sb strings.Builder
	sb.WriteString(`UPDATE orders o SET filled_amount = o.filled_amount + d.amt,
		turnover = o.turnover + d.turnover
		FROM (VALUES `)
	args := make([]any, 0, len(b.accOrder)*3+1)
	for i, id := range b.accOrder {
		if i > 0 {
			sb.WriteByte(',')
		}
		n := len(args)
		fmt.Fprintf(&sb, "($%d,$%d::numeric,$%d::numeric)", n+1, n+2, n+3)
		a := b.accruals[id]
		args = append(args, id, a.amount.String(), a.turnover.String())
	}
	args = append(args, b.cfg.Market)
	fmt.Fprintf(&sb, `) AS d(id, amt, turnover)
		WHERE o.market = $%d AND o.id = d.id AND o.status = 'open'`, len(args))
	_, err := tx.Exec(ctx, sb.String(), args...)
	return err
}

// flushFlips flips every collected order to its terminal state in one
// UPDATE. Progress was already accrued by the fills; a flip that matches
// no open row means the command stream replayed (dedupe should have
// prevented it) — the same diagnosis the per-row flip produced, found by
// re-reading the mismatched rows before the batch aborts.
func (b *eventBatch) flushFlips(ctx context.Context, tx pgx.Tx) error {
	if len(b.flips) == 0 {
		return nil
	}
	var sb strings.Builder
	sb.WriteString(`UPDATE orders o SET status = d.status,
		canceled_at = CASE WHEN d.status = 'canceled' THEN now() ELSE o.canceled_at END
		FROM (VALUES `)
	args := make([]any, 0, len(b.flips)*2+1)
	for i, f := range b.flips {
		if i > 0 {
			sb.WriteByte(',')
		}
		n := len(args)
		fmt.Fprintf(&sb, "($%d,$%d)", n+1, n+2)
		args = append(args, f.id, f.status)
	}
	args = append(args, b.cfg.Market)
	fmt.Fprintf(&sb, `) AS d(id, status)
		WHERE o.id = d.id AND o.market = $%d AND o.status = 'open'`, len(args))
	tag, err := tx.Exec(ctx, sb.String(), args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == int64(len(b.flips)) {
		return nil
	}
	// Name the first flip that did not land, with the legacy error shape.
	ids := make([]string, len(b.flips))
	for i, f := range b.flips {
		ids[i] = f.id
	}
	rows, qerr := tx.Query(ctx, `
		SELECT id, status FROM orders WHERE market = $1 AND id = ANY($2)`, b.cfg.Market, ids)
	if qerr != nil {
		return qerr
	}
	defer rows.Close()
	statusByID := map[string]string{}
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			return err
		}
		statusByID[id] = status
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, f := range b.flips {
		if statusByID[f.id] != f.status {
			return fmt.Errorf("exchange: set %s %s: order not open (duplicate command?)", f.status, f.id)
		}
	}
	return fmt.Errorf("exchange: flip batch matched %d of %d orders", tag.RowsAffected(), len(b.flips))
}

func enqueueFill(ctx context.Context, tx pgx.Tx, ob *outbox.Outbox, cfg MarketCfg, f engine.Fill, fees fillFees) error {
	msg, err := fillMessage(cfg, f, fees)
	if err != nil {
		return err
	}
	return ob.Enqueue(ctx, tx, msg.Topic, msg.Key, msg.Payload)
}

func fillMessage(cfg MarketCfg, f engine.Fill, fees fillFees) (outbox.Message, error) {
	spec := cfg.Spec()
	data := events.TradeFill{
		Market: cfg.Market, Seq: f.Seq,
		BuyOrderID: f.BuyOrderID, SellOrderID: f.SellOrderID,
		BuyMemberID: f.BuyMemberID, SellMemberID: f.SellMemberID,
		TakerSide:   f.TakerSide.String(),
		Price:       spec.PriceString(f.PriceTicks),
		Amount:      spec.AmountString(f.AmountLots),
		Turnover:    spec.MoneyString(f.TurnoverRaw),
		BuyTurnover: spec.MoneyString(f.BuyTurnoverRaw),
		BuyFee:      spec.BaseMoneyString(fees.BuyFeeRaw),
		SellFee:     spec.MoneyString(fees.SellFeeRaw),
	}
	_, body, err := events.New(uuid.NewString(), cfg.Market, events.TopicTradeFill, time.Now().UTC(), data)
	if err != nil {
		return outbox.Message{}, err
	}
	return outbox.Message{Topic: events.TopicTradeFill, Key: cfg.Market, Payload: body}, nil
}

func enqueueCompleted(ctx context.Context, tx pgx.Tx, ob *outbox.Outbox, cfg MarketCfg, o *engine.PlacedOrder, status string) error {
	msg, err := completedMessage(cfg, o, status)
	if err != nil {
		return err
	}
	return ob.Enqueue(ctx, tx, msg.Topic, msg.Key, msg.Payload)
}

func completedMessage(cfg MarketCfg, o *engine.PlacedOrder, status string) (outbox.Message, error) {
	spec := cfg.Spec()
	data := events.OrderCompleted{
		Market: cfg.Market, OrderID: o.ID, MemberID: o.MemberID,
		Side: o.Side.String(), Kind: o.Kind.String(), Status: status,
		FilledAmount: spec.AmountString(o.TradedLots),
		Turnover:     spec.MoneyString(o.TurnoverRaw),
	}
	_, body, err := events.New(uuid.NewString(), cfg.Market, events.TopicOrderCompleted, time.Now().UTC(), data)
	if err != nil {
		return outbox.Message{}, err
	}
	return outbox.Message{Topic: events.TopicOrderCompleted, Key: cfg.Market, Payload: body}, nil
}

func enqueuePlate(ctx context.Context, tx pgx.Tx, ob *outbox.Outbox, cfg MarketCfg, bids, asks *engine.Plate) error {
	msg, err := plateMessage(cfg, bids, asks)
	if err != nil {
		return err
	}
	return ob.Enqueue(ctx, tx, msg.Topic, msg.Key, msg.Payload)
}

func plateMessage(cfg MarketCfg, bids, asks *engine.Plate) (outbox.Message, error) {
	spec := cfg.Spec()
	data := events.Plate{Market: cfg.Market}
	if bids != nil {
		data.Bids = plateLevels(spec, *bids)
	}
	if asks != nil {
		data.Asks = plateLevels(spec, *asks)
	}
	_, body, err := events.New(uuid.NewString(), cfg.Market, events.TopicMarketPlate, time.Now().UTC(), data)
	if err != nil {
		return outbox.Message{}, err
	}
	return outbox.Message{Topic: events.TopicMarketPlate, Key: cfg.Market, Payload: body}, nil
}

func plateLevels(spec engine.MarketSpec, p engine.Plate) []events.PlateLevel {
	out := make([]events.PlateLevel, 0, len(p.Items))
	for _, it := range p.Items {
		out = append(out, events.PlateLevel{Price: spec.PriceString(it.PriceTicks), Amount: spec.AmountString(it.AmountLots)})
	}
	return out
}

// enqueueMarketUpdated publishes the full Market row on market.updated
// (ticket #29): the lawful source for market's Market copy and api's
// listings, so no consumer needs a cross-schema read. Keyed by Market
// for per-Market ordering, like trade.fill.
func enqueueMarketUpdated(ctx context.Context, tx pgx.Tx, ob *outbox.Outbox, cfg MarketCfg) error {
	data := events.MarketUpdated{
		Market: cfg.Market, BaseCoin: cfg.BaseCoin, QuoteCoin: cfg.QuoteCoin,
		BaseScale: cfg.BaseScale, QuoteScale: cfg.QuoteScale,
		TickSize: cfg.TickSize, LotSize: cfg.LotSize,
		MakerFeeRate: cfg.MakerFee, TakerFeeRate: cfg.TakerFee,
		MinPrice: cfg.MinPrice, MaxPrice: cfg.MaxPrice,
		MinAmount: cfg.MinAmount, MaxAmount: cfg.MaxAmount,
		MinTurnover:         cfg.MinTurnover,
		MarketOrdersEnabled: cfg.MarketOrders,
		Enabled:             cfg.Enabled,
		Visible:             cfg.Visible,
		Sort:                cfg.Sort, Zone: cfg.Zone, Featured: cfg.Featured,
		MaxOpenOrders: cfg.MaxOpen, TTLSeconds: cfg.TTLSeconds,
	}
	_, body, err := events.New(uuid.NewString(), cfg.Market, events.TopicMarketUpdated, time.Now().UTC(), data)
	if err != nil {
		return err
	}
	return ob.Enqueue(ctx, tx, events.TopicMarketUpdated, cfg.Market, body)
}

// enqueueRejected publishes a placement rejection or unknown-cancel
// answer on cancel.rejected (the api service answers the Member from it).
func enqueueRejected(ctx context.Context, tx pgx.Tx, ob *outbox.Outbox, r events.CancelRejected) error {
	_, body, err := events.New(uuid.NewString(), r.Market, events.TopicCancelRejected, time.Now().UTC(), r)
	if err != nil {
		return err
	}
	return ob.Enqueue(ctx, tx, events.TopicCancelRejected, r.Market, body)
}
