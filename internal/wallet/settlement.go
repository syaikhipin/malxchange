package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/syaikhipin/malxchange/internal/events"
	"github.com/syaikhipin/malxchange/internal/inbox"
	"github.com/syaikhipin/malxchange/internal/money"
)

// Fill settlement (spec #22 stories 7/25): consume trade.fill through
// the idempotent inbox; gross credit plus an explicit fee entry per
// side so the journal is queryable line by line. Redelivery can never
// double-credit — the whole settlement is one transaction behind one
// inbox row.

// ApplyFill settles one TradeFill inside tx. Idempotent: each Journal
// entry carries its own key, so a partial replay is a no-op.
//
// Two paths with identical semantics (issue #76): the batched fast path
// (one idem pre-check, one multi-row Journal insert, one open-at-zero
// insert, one aggregated balance UPDATE, then the two hold settles — 6
// statements) taken when no entry for this Fill exists yet and every
// entry moves value; and the sequential path — the original per-entry
// Post loop — taken on any replay or degenerate entry, where Post's
// per-entry idempotency and validation are the contract.
func ApplyFill(ctx context.Context, tx pgx.Tx, f events.TradeFill) error {
	base, quote, err := marketCoins(f.Market)
	if err != nil {
		return err
	}
	amount, err := money.Parse(f.Amount)
	if err != nil {
		return fmt.Errorf("fill amount: %w", err)
	}
	turnover, err := money.Parse(f.Turnover)
	if err != nil {
		return fmt.Errorf("fill turnover: %w", err)
	}
	buyTurnover, err := money.Parse(f.BuyTurnover)
	if err != nil {
		return fmt.Errorf("fill buy turnover: %w", err)
	}
	buyFee, err := money.Parse(f.BuyFee)
	if err != nil {
		return fmt.Errorf("fill buy fee: %w", err)
	}
	sellFee, err := money.Parse(f.SellFee)
	if err != nil {
		return fmt.Errorf("fill sell fee: %w", err)
	}

	fes := fillEntries(f, base, quote, amount, turnover, buyTurnover, buyFee, sellFee)

	keys := make([]string, len(fes))
	fast := true
	for i, fe := range fes {
		keys[i] = fe.entry.IdemKey
		if postAmount(fe.entry).IsZero() {
			fast = false // Post would refuse a zero-move entry; keep its exact error
		}
	}
	if fast {
		var present int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM journal WHERE idem_key = ANY($1)`, keys).Scan(&present); err != nil {
			return err
		}
		if present == 0 {
			return applyFillBatched(ctx, tx, fes)
		}
	}
	return applyFillSequential(ctx, tx, fes)
}

// fillEntry is one Journal entry of a Fill settlement, in legacy posting
// order. A hold entry additionally carries the hold it consumes, settled
// immediately after its Post in the sequential path and after the batch
// balance update in the batched path.
type fillEntry struct {
	entry     Entry
	holdOrder string // "" when this entry consumes no hold
	consumed  decimal.Decimal
}

// fillEntries builds a Fill's entries: per side, the hold consumption
// (frozen down by what the Fill took), the gross credit in the received
// Coin, and the explicit fee entry (journal line) when the fee is
// positive — buyer held quote and receives base (fee in base, ADR-0009),
// seller held base and receives quote (fee in quote).
func fillEntries(f events.TradeFill, base, quote string,
	amount, turnover, buyTurnover, buyFee, sellFee decimal.Decimal) []fillEntry {
	buy := sideEntries(f, "buy", f.BuyOrderID, f.BuyMemberID,
		quote, base, buyTurnover, amount, buyFee)
	sell := sideEntries(f, "sell", f.SellOrderID, f.SellMemberID,
		base, quote, amount, turnover, sellFee)
	return append(buy, sell...)
}

func sideEntries(f events.TradeFill, side, orderID, member,
	holdCoin, creditCoin string, consumed, gross, fee decimal.Decimal) []fillEntry {
	prefix := fmt.Sprintf("fill:%s:%d:%s", f.Market, f.Seq, side)
	out := []fillEntry{
		{
			entry: Entry{
				Member: member, Coin: holdCoin, Kind: KindFillDebit,
				FrozenDelta: consumed.Neg(),
				Reason:      fmt.Sprintf("%s fill seq %d", f.Market, f.Seq),
				IdemKey:     prefix + ":hold", RefID: orderID,
			},
			holdOrder: orderID, consumed: consumed,
		},
		{
			entry: Entry{
				Member: member, Coin: creditCoin, Kind: KindFill,
				AvailDelta: gross,
				Reason:     fmt.Sprintf("%s fill seq %d gross", f.Market, f.Seq),
				IdemKey:    prefix + ":credit", RefID: orderID,
			},
		},
	}
	if fee.IsPositive() {
		out = append(out, fillEntry{entry: Entry{
			Member: member, Coin: creditCoin, Kind: KindFee,
			AvailDelta: fee.Neg(),
			Reason:     fmt.Sprintf("%s fill seq %d fee", f.Market, f.Seq),
			IdemKey:    prefix + ":fee", RefID: orderID,
		}})
	}
	return out
}

// applyFillSequential is the original settlement: Post each entry in
// order (a replayed entry is a no-op), settling each side's hold right
// after its hold entry posts.
func applyFillSequential(ctx context.Context, tx pgx.Tx, fes []fillEntry) error {
	for _, fe := range fes {
		if err := Post(ctx, tx, fe.entry); err != nil && !errors.Is(err, ErrAlreadyApplied) {
			return err
		}
		if fe.holdOrder != "" {
			if err := settleHold(ctx, tx, fe.holdOrder, fe.consumed); err != nil {
				return err
			}
		}
	}
	return nil
}

// applyFillBatched settles a Fill whose entries are all new (the caller
// pre-checked) in a constant number of statements: the Journal appends
// as one multi-row insert, the accounts open at zero in one insert, the
// balance moves as one UPDATE with per-(Member, Coin) deltas aggregated
// in Go, and the two holds settle last — the same order of effects as
// the sequential path, with Post's CHECK-violation classification kept
// via classifyPost.
func applyFillBatched(ctx context.Context, tx pgx.Tx, fes []fillEntry) error {
	// Journal append.
	var sb strings.Builder
	sb.WriteString(`INSERT INTO journal (id, member_id, coin, kind, avail_delta, frozen_delta,
	                     amount, reason, idem_key, ref_id, actor) VALUES `)
	args := make([]any, 0, len(fes)*11)
	for i, fe := range fes {
		e := fe.entry
		if i > 0 {
			sb.WriteByte(',')
		}
		n := len(args)
		fmt.Fprintf(&sb, "($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,NULLIF($%d,''),NULLIF($%d,''))",
			n+1, n+2, n+3, n+4, n+5, n+6, n+7, n+8, n+9, n+10, n+11)
		args = append(args, uuid.NewString(), e.Member, e.Coin, e.Kind,
			e.AvailDelta.String(), e.FrozenDelta.String(), postAmount(e).String(),
			e.Reason, e.IdemKey, e.RefID, e.Actor)
	}
	if _, err := tx.Exec(ctx, sb.String(), args...); err != nil {
		return classifyPost(err)
	}

	// Open every touched account at zero (one insert), then move the
	// balances with a plain UPDATE — the open-at-zero discipline Post
	// documents: an upsert would evaluate the CHECK constraints against
	// the proposed (negative-delta) row before conflict resolution.
	type acctKey struct{ member, coin string }
	seen := map[acctKey]bool{}
	var accts []acctKey
	deltas := map[acctKey]*[2]decimal.Decimal{}
	for _, fe := range fes {
		k := acctKey{fe.entry.Member, fe.entry.Coin}
		if !seen[k] {
			seen[k] = true
			accts = append(accts, k)
		}
		d := deltas[k]
		if d == nil {
			d = &[2]decimal.Decimal{}
			deltas[k] = d
		}
		d[0] = d[0].Add(fe.entry.AvailDelta)
		d[1] = d[1].Add(fe.entry.FrozenDelta)
	}
	var ob strings.Builder
	ob.WriteString(`INSERT INTO ledger_accounts (member_id, coin) VALUES `)
	oargs := make([]any, 0, len(accts)*2)
	for i, k := range accts {
		if i > 0 {
			ob.WriteByte(',')
		}
		n := len(oargs)
		fmt.Fprintf(&ob, "($%d,$%d)", n+1, n+2)
		oargs = append(oargs, k.member, k.coin)
	}
	ob.WriteString(` ON CONFLICT (member_id, coin) DO NOTHING`)
	if _, err := tx.Exec(ctx, ob.String(), oargs...); err != nil {
		return classifyPost(err)
	}

	var ub strings.Builder
	ub.WriteString(`UPDATE ledger_accounts a
		SET available = a.available + d.avail, frozen = a.frozen + d.frozen, updated_at = now()
		FROM (VALUES `)
	uargs := make([]any, 0, len(accts)*4)
	for i, k := range accts {
		if i > 0 {
			ub.WriteByte(',')
		}
		n := len(uargs)
		fmt.Fprintf(&ub, "($%d,$%d,$%d::numeric,$%d::numeric)", n+1, n+2, n+3, n+4)
		d := deltas[k]
		uargs = append(uargs, k.member, k.coin, d[0].String(), d[1].String())
	}
	ub.WriteString(`) AS d(member_id, coin, avail, frozen)
		WHERE a.member_id = d.member_id AND a.coin = d.coin`)
	if _, err := tx.Exec(ctx, ub.String(), uargs...); err != nil {
		return classifyPost(err)
	}

	// Holds settle after the balances move, as in the sequential path.
	for _, fe := range fes {
		if fe.holdOrder != "" {
			if err := settleHold(ctx, tx, fe.holdOrder, fe.consumed); err != nil {
				return err
			}
		}
	}
	return nil
}

// ApplyCompleted releases a finished order's hold remainder (canceled:
// everything not settled; filled: any dust remainder).
func ApplyCompleted(ctx context.Context, tx pgx.Tx, oc events.OrderCompleted) error {
	idem := "complete:" + oc.OrderID
	reason := "order " + oc.Status
	return releaseHold(ctx, tx, oc.OrderID, idem, reason)
}

// ApplyMemberRegistered opens Ledger accounts for a new Member so
// balances exist before the first deposit (spec #22 story 27).
func ApplyMemberRegistered(ctx context.Context, tx pgx.Tx, env events.Envelope) error {
	var reg events.MemberRegistered
	if err := json.Unmarshal(env.Data, &reg); err != nil {
		return fmt.Errorf("member.register payload: %w", err)
	}
	if reg.MemberID == "" {
		return fmt.Errorf("member.register payload: empty memberId")
	}
	return OpenAccounts(ctx, tx, reg.MemberID)
}

// SettleEnvelope routes one consumed envelope to its applier, all
// inside the caller's transaction and behind the inbox dedupe.
func SettleEnvelope(ctx context.Context, tx pgx.Tx, env events.Envelope) error {
	switch env.Type {
	case events.TopicTradeFill:
		var f events.TradeFill
		if err := json.Unmarshal(env.Data, &f); err != nil {
			return fmt.Errorf("trade.fill payload: %w", err)
		}
		return inbox.Apply(ctx, tx, "fill:"+f.Market, env.ID, func(tx pgx.Tx) error {
			return ApplyFill(ctx, tx, f)
		})
	case events.TopicOrderCompleted:
		var oc events.OrderCompleted
		if err := json.Unmarshal(env.Data, &oc); err != nil {
			return fmt.Errorf("order.completed payload: %w", err)
		}
		return inbox.Apply(ctx, tx, "complete:"+oc.OrderID, env.ID, func(tx pgx.Tx) error {
			return ApplyCompleted(ctx, tx, oc)
		})
	case events.TopicMemberRegister:
		return inbox.Apply(ctx, tx, "register:"+env.Key, env.ID, func(tx pgx.Tx) error {
			return ApplyMemberRegistered(ctx, tx, env)
		})
	default:
		return fmt.Errorf("wallet: unexpected topic %s", env.Type)
	}
}

// marketCoins splits a Market symbol into its base and quote Coin
// names. Symbols are "<base>/<quote>" by construction (markets table).
func marketCoins(symbol string) (base, quote string, err error) {
	i := strings.IndexByte(symbol, '/')
	if i <= 0 || i == len(symbol)-1 {
		return "", "", fmt.Errorf("market symbol %q is not <base>/<quote>", symbol)
	}
	return symbol[:i], symbol[i+1:], nil
}
