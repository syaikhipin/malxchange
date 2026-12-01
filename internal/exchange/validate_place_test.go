package exchange

import (
	"context"
	"strings"
	"testing"

	"github.com/syaikhipin/malxchange/internal/engine"
)

// TestValidatePlaceAmountBoundsDenomination pins the audit #109
// semantics: MinAmount/MaxAmount are base-Coin quantity bounds — they
// govern the orders whose amount IS a base quantity (limit orders,
// market sells). A market buy's amount is a quote-Coin budget, not a
// base quantity, so the base bounds must not be compared against it;
// the budget's quote-terms floor is MinTurnover. On the pre-fix code
// the market-buy cases fail: a 100 USDT budget on BTC/USDT was
// rejected by the 50 BTC max_amount, a dimension mismatch.
func TestValidatePlaceAmountBoundsDenomination(t *testing.T) {
	cfg := MarketCfg{
		Market: "BTC/USDT", BaseScale: 8, QuoteScale: 2,
		MinAmount: "0.001", MaxAmount: "50", MinTurnover: "5",
		MarketOrders: true,
	}
	e := &Engine{}
	cases := []struct {
		name    string
		side    engine.Side
		kind    engine.Kind
		price   string
		amount  string
		wantSub string // "" = accepted; otherwise a substring of the rejection
	}{
		// Market buy: amount is the quote budget. Base bounds (0.001 /
		// 50 BTC) must not be compared against it.
		{"market buy budget above base max", engine.Buy, engine.Market, "", "100", ""},
		{"market buy budget within turnover floor", engine.Buy, engine.Market, "", "10", ""},
		{"market buy budget below min turnover", engine.Buy, engine.Market, "", "3", "budget"},
		{"market buy tiny budget", engine.Buy, engine.Market, "", "0.0005", "budget"},

		// Limit orders: amount is a base quantity, bounds apply.
		{"limit buy below min amount", engine.Buy, engine.Limit, "50000", "0.0005", "below the minimum"},
		{"limit buy at min amount", engine.Buy, engine.Limit, "50000", "0.001", ""},
		{"limit sell at max amount", engine.Sell, engine.Limit, "50000", "50", ""},
		{"limit sell above max amount", engine.Sell, engine.Limit, "50000", "60", "above the maximum"},

		// Market sell: amount is a base quantity, bounds apply.
		{"market sell below min amount", engine.Sell, engine.Market, "", "0.0005", "below the minimum"},
		{"market sell at min amount", engine.Sell, engine.Market, "", "0.001", ""},
		{"market sell above max amount", engine.Sell, engine.Market, "", "60", "above the maximum"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := engine.PlaceIn{
				ID: "ord-1", Member: "alice",
				Side: tc.side, Kind: tc.kind, Price: tc.price, Amount: tc.amount,
			}
			// MaxOpen is unset, so validatePlace never touches tx.
			got := e.validatePlace(context.Background(), nil, cfg, in)
			if tc.wantSub == "" {
				if got != "" {
					t.Fatalf("validatePlace = %q, want accepted", got)
				}
				return
			}
			if got == "" {
				t.Fatalf("validatePlace accepted, want rejection containing %q", tc.wantSub)
			}
			if !strings.Contains(got, tc.wantSub) {
				t.Fatalf("validatePlace = %q, want rejection containing %q", got, tc.wantSub)
			}
		})
	}
}
