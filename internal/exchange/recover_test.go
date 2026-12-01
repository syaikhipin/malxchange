package exchange

import (
	"strings"
	"testing"

	"github.com/syaikhipin/malxchange/internal/engine"
)

// TestRestoredOrderRefusesRemainder pins audit #108: recovery converts
// persisted decimal strings to tick/lot counts by EXACT division. A
// value carrying a remainder under the Market's current quantization —
// an order placed at tick 0.10 recovered after the tick moved to 0.20 —
// must fail loudly instead of being silently truncated, the precision
// loss ADR-0005 rejected. (Pre-fix, loadOpenOrders divided plainly and
// every "wantErr" case below restored a truncated order.)
func TestRestoredOrderRefusesRemainder(t *testing.T) {
	// The post-edit grid: tick moved 0.10 → 0.20, lot still 0.0001.
	cfg := MarketCfg{
		Market: "BTC/USDT", BaseScale: 8, QuoteScale: 2,
		TickRaw: 20, LotRaw: 10000, TickSize: "0.20", LotSize: "0.0001",
	}
	// A second grid where the LOT moved 0.0001 → 0.001 instead.
	lotCfg := cfg
	lotCfg.LotRaw, lotCfg.LotSize = 100000, "0.001"
	lotCfg.TickRaw, lotCfg.TickSize = 10, "0.10"

	cases := []struct {
		name                   string
		cfg                    MarketCfg
		side, kind             string
		price, amount, filled  string
		wantErr                string // substring; "" = success
		wantTicks, wantLots    int64
		wantTraded, wantBudget int64
	}{
		{
			name: "limit price remainder under changed tick",
			cfg:  cfg, side: "sell", kind: "limit",
			price: "50000.10", amount: "0.0005", filled: "0",
			wantErr: "refuses to truncate",
		},
		{
			name: "limit price and amount exact on the new grid",
			cfg:  cfg, side: "buy", kind: "limit",
			price: "50000.20", amount: "0.0005", filled: "0.0002",
			wantTicks: 250001, wantLots: 5, wantTraded: 2,
		},
		{
			name: "limit amount remainder under changed lot",
			cfg:  lotCfg, side: "buy", kind: "limit",
			price: "50000.10", amount: "0.0005", filled: "0",
			wantErr: "refuses to truncate",
		},
		{
			name: "market sell amount remainder under changed lot",
			cfg:  lotCfg, side: "sell", kind: "market",
			amount: "0.0005", filled: "0",
			wantErr: "refuses to truncate",
		},
		{
			name: "filled amount remainder under changed lot",
			cfg:  lotCfg, side: "sell", kind: "limit",
			price: "50000.10", amount: "0.001", filled: "0.0005",
			wantErr: "refuses to truncate",
		},
		{
			name: "market buy budget carries no quantum",
			cfg:  cfg, side: "buy", kind: "market",
			amount: "100.01", filled: "0",
			wantBudget: 10001,
		},
		{
			name: "unparseable price still refused",
			cfg:  cfg, side: "sell", kind: "limit",
			price: "not-a-price", amount: "0.0005", filled: "0",
			wantErr: "bad persisted price",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := restoredOrder(tc.cfg, "ord-9", "alice", tc.side, tc.kind,
				tc.price, tc.amount, tc.filled, "0", 7)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("restoredOrder succeeded (%+v), want error containing %q", r, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %q, want substring %q", err, tc.wantErr)
				}
				if !strings.Contains(err.Error(), "ord-9") {
					t.Fatalf("error = %q, want it to name the order", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("restoredOrder: %v", err)
			}
			if r.PriceTicks != tc.wantTicks || r.AmountLots != tc.wantLots ||
				r.TradedLots != tc.wantTraded || r.BudgetRaw != tc.wantBudget {
				t.Fatalf("restored = ticks %d lots %d traded %d budget %d, want %d/%d/%d/%d",
					r.PriceTicks, r.AmountLots, r.TradedLots, r.BudgetRaw,
					tc.wantTicks, tc.wantLots, tc.wantTraded, tc.wantBudget)
			}
			if r.Seq != 7 || r.Kind == engine.Limit && r.PriceTicks <= 0 {
				t.Fatalf("restored order malformed: %+v", r)
			}
		})
	}
}
