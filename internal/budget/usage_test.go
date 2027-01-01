package budget

import (
	"math"
	"testing"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestCachePricing(t *testing.T) {
	l := New(t.TempDir(), "claude-sonnet-5-6", Limits{})
	// $2 in / $10 out per million: 1M cache reads cost $0.20, 1M writes $2.50.
	got := l.CostOf(Usage{Input: 1e6, Output: 1e6, CacheRead: 1e6, CacheWrite: 1e6})
	if !near(got, 2+10+0.2+2.5) {
		t.Fatalf("cost = %v", got)
	}
}

func TestPerModelPricing(t *testing.T) {
	l := New(t.TempDir(), "claude-sonnet-5-6", Limits{InputUSDPerMTok: 7})
	if got := l.CostOf(Usage{Model: "claude-haiku-5-5", Input: 1e6}); !near(got, 0.1) {
		t.Errorf("haiku 5.5 = %v", got)
	}
	// The override applies to the configured model only.
	if got := l.CostOf(Usage{Input: 1e6}); !near(got, 7) {
		t.Errorf("configured model = %v", got)
	}
	if got := l.CostOf(Usage{Model: "claude-opus-5-6", Input: 1e6}); !near(got, 4) {
		t.Errorf("opus 5.6 = %v", got)
	}
	if got := l.CostOf(Usage{Model: "claude-opus-4-1", Input: 1e6}); !near(got, 15) {
		t.Errorf("opus 4.1 = %v", got)
	}
}

func TestAllowModelUsesThatModelsPrice(t *testing.T) {
	l := New(t.TempDir(), "claude-haiku-5-5", Limits{DailyUSD: 1})
	if ok, _ := l.AllowModel("s", "", 1e6, 0); !ok {
		t.Error("$0.10 of haiku refused under a $1 cap")
	}
	if ok, _ := l.AllowModel("s", "claude-fable-5-2", 1e6, 0); ok {
		t.Error("$8 of fable allowed under a $1 cap")
	}
}

func TestRecordUsageCountsCacheTokens(t *testing.T) {
	l := New(t.TempDir(), "claude-sonnet-5-6", Limits{})
	l.RecordUsage("s", Usage{Input: 10, Output: 5, CacheRead: 100, CacheWrite: 20})
	if tok, _, _, _ := l.Status(); tok != 135 {
		t.Fatalf("tokens = %d", tok)
	}
}
