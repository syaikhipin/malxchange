package exchange

import (
	"strings"
	"testing"

	"github.com/syaikhipin/malxchange/internal/engine"
)

// Issue #78: the MaxOpen cap reads the in-memory per-Member count, never
// SQL. These tests build the Engine with NO pool at all — any database
// round-trip inside validatePlace would panic on the nil pool, so a
// passing run proves the cap check performs zero SQL (the pre-fix code
// ran a count(*) per placement and, worse, skipped the cap entirely when
// that query errored).

func capCfg(maxOpen int32) MarketCfg {
	return MarketCfg{
		Market: "BTC/USDT", BaseCoin: "BTC", QuoteCoin: "USDT",
		BaseScale: 8, QuoteScale: 2, TickRaw: 1, LotRaw: 10000,
		TickSize: "0.01", LotSize: "0.0001",
		MakerFee: "0.001", TakerFee: "0.002",
		MarketOrders: true, Enabled: true,
		MaxOpen: &maxOpen,
	}
}

func limitPlace(member string) engine.PlaceIn {
	return engine.PlaceIn{
		ID: "ord-1", Member: member,
		Side: engine.Buy, Kind: engine.Limit,
		Price: "100", Amount: "0.5",
	}
}

func TestValidatePlaceMaxOpenAtCapRejected(t *testing.T) {
	e := &Engine{openCounts: map[string]map[string]int{
		"BTC/USDT": {"alice": 2},
	}}
	reason := e.validatePlace(capCfg(2), limitPlace("alice"), nil)
	if !strings.Contains(reason, "open order cap (2) reached") {
		t.Fatalf("at-cap place: reason = %q, want the cap rejection", reason)
	}
}

func TestValidatePlaceMaxOpenCountsBatchPending(t *testing.T) {
	e := &Engine{openCounts: map[string]map[string]int{
		"BTC/USDT": {"alice": 1},
	}}
	// One resting order + one already validated in this batch = at cap.
	reason := e.validatePlace(capCfg(2), limitPlace("alice"), map[string]int{"alice": 1})
	if !strings.Contains(reason, "open order cap (2) reached") {
		t.Fatalf("pending-aware place: reason = %q, want the cap rejection", reason)
	}
}

func TestValidatePlaceMaxOpenBelowCapPasses(t *testing.T) {
	e := &Engine{openCounts: map[string]map[string]int{
		"BTC/USDT": {"alice": 1},
	}}
	if reason := e.validatePlace(capCfg(2), limitPlace("alice"), nil); reason != "" {
		t.Fatalf("below-cap place: reason = %q, want pass", reason)
	}
	// Another Member's count is independent.
	if reason := e.validatePlace(capCfg(2), limitPlace("bob"), nil); reason != "" {
		t.Fatalf("other-member place: reason = %q, want pass", reason)
	}
	// A market with no seeded counts at all reads as zero.
	e2 := &Engine{}
	if reason := e2.validatePlace(capCfg(1), limitPlace("carol"), nil); reason != "" {
		t.Fatalf("unseeded place: reason = %q, want pass", reason)
	}
}

func TestValidatePlaceNoCapConfigured(t *testing.T) {
	e := &Engine{openCounts: map[string]map[string]int{
		"BTC/USDT": {"alice": 1000},
	}}
	cfg := capCfg(0)
	cfg.MaxOpen = nil
	if reason := e.validatePlace(cfg, limitPlace("alice"), nil); reason != "" {
		t.Fatalf("uncapped place: reason = %q, want pass", reason)
	}
}

// TestTrackOpenLockedFoldsEvents pins the maintenance the cap depends
// on: placed +1, canceled −1, completed −1, per Member.
func TestTrackOpenLockedFoldsEvents(t *testing.T) {
	e := &Engine{}
	e.trackOpenLocked("BTC/USDT", []engine.Event{
		{Placed: &engine.PlacedOrder{ID: "o1", MemberID: "alice"}},
		{Placed: &engine.PlacedOrder{ID: "o2", MemberID: "alice"}},
		{Placed: &engine.PlacedOrder{ID: "o3", MemberID: "bob"}},
		{Canceled: &engine.PlacedOrder{ID: "o1", MemberID: "alice"}},
		{Completed: []*engine.PlacedOrder{{ID: "o3", MemberID: "bob"}}},
	})
	got := e.openCounts["BTC/USDT"]
	if got["alice"] != 1 || got["bob"] != 0 {
		t.Fatalf("counts = %v, want alice 1, bob 0", got)
	}
}
