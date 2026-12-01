package api

import (
	"net/http/httptest"
	"testing"
)

// TestValidatePlaceAmountsBudgetDenomination pins the api side of the
// audit #109 semantics (ADR-0015): a market buy's amount is a quote-Coin
// budget and is measured in quote terms — the quote scale decides its
// precision, never the base scale or the base-denominated amount
// bounds. Base-quantity amounts (limit, market sell) are measured in
// base terms: base scale and whole lot multiples.
func TestValidatePlaceAmountsBudgetDenomination(t *testing.T) {
	mkt := marketSummary{
		Market: "BTC/USDT", BaseCoin: "BTC", QuoteCoin: "USDT",
		BaseScale: 8, QuoteScale: 2, TickSize: "0.10", LotSize: "0.0001",
	}
	cases := []struct {
		name   string
		side   string
		kind   string
		price  string
		amount string
		wantOK bool
	}{
		// Market buy: budget in quote terms.
		{"budget at quote precision", "buy", "market", "", "100.00", true},
		{"budget beyond quote scale", "buy", "market", "", "100.005", false},
		{"budget at base precision is not quote precision", "buy", "market", "", "0.00000001", false},
		{"budget needs no lot multiple", "buy", "market", "", "10.01", true},

		// Market sell: amount in base terms.
		{"sell amount whole lots", "sell", "market", "", "0.0005", true},
		{"sell amount off lot", "sell", "market", "", "0.00005", false},
		{"sell amount beyond base scale", "sell", "market", "", "0.000000001", false},

		// Limit: price in quote terms (tick), amount in base terms (lot).
		{"limit on tick and lot", "buy", "limit", "50000.10", "0.0005", true},
		{"limit price off tick", "buy", "limit", "50000.15", "0.0005", false},
		{"limit amount off lot", "sell", "limit", "50000.10", "0.00005", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := placeOrderRequest{
				Market: "BTC/USDT", Side: tc.side, Kind: tc.kind,
				Price: tc.price, Amount: tc.amount,
			}
			_, _, ok := validatePlaceAmounts(rec, req, mkt)
			if ok != tc.wantOK {
				t.Fatalf("validatePlaceAmounts(%s %s amount %s) ok = %v, want %v (status %d)",
					tc.kind, tc.side, tc.amount, ok, tc.wantOK, rec.Code)
			}
		})
	}
}
