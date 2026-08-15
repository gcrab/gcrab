package budget

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestDollarCapHaltsBeforeOvershoot(t *testing.T) {
	dir := t.TempDir()
	// claude-sonnet: $3/Mtok in, $15/Mtok out (built-in table).
	l := New(dir, "claude-sonnet-4-6", Limits{DailyUSD: 0.10})
	if !l.Priced() {
		t.Fatal("expected a known price for a sonnet model")
	}
	// Spend up toward the cap: 20k out tokens = 20000/1e6*15 = $0.30 would blow
	// a $0.10 cap, so a call estimating that must be refused BEFORE it runs.
	if ok, _ := l.Allow("s", 1000, 20000); ok {
		t.Error("a call that would cross the daily $ cap must be refused")
	}
	// A small call fits.
	if ok, reason := l.Allow("s", 100, 100); !ok {
		t.Errorf("a cheap call should be allowed, got refused: %s", reason)
	}
	// After recording spend up to the cap, further calls are refused.
	l.Record("s", 1000, 6000) // ~$0.093
	l.Record("s", 100, 1000)  // ~$0.0153 -> total ~$0.108 > $0.10
	if ok, reason := l.Allow("s", 10, 10); !ok {
		t.Logf("correctly halted after cap: %s", reason)
	} else {
		t.Error("once over the daily cap, further calls must be refused")
	}
}

func TestTokenCapWorksWithoutPricing(t *testing.T) {
	dir := t.TempDir()
	l := New(dir, "some-unknown-local-model", Limits{DailyTokens: 5000})
	if l.Priced() {
		t.Fatal("unknown model must not be priced")
	}
	if ok, _ := l.Allow("s", 3000, 3000); ok {
		t.Error("a 6000-token call must be refused under a 5000 daily token cap")
	}
	if ok, _ := l.Allow("s", 1000, 1000); !ok {
		t.Error("a 2000-token call fits under 5000")
	}
}

func TestUnlimitedByDefault(t *testing.T) {
	dir := t.TempDir()
	l := New(dir, "claude-sonnet", Limits{}) // no caps
	if ok, _ := l.Allow("s", 1_000_000, 1_000_000); !ok {
		t.Error("with no caps set, nothing should be refused")
	}
}

// The daily total must survive a process restart (a bounce must not reset the
// meter and let the cap be blown).
func TestDailyPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	l1 := New(dir, "claude-sonnet", Limits{DailyUSD: 1.0})
	l1.Record("s", 100000, 100000) // meaningful spend
	tok1, usd1, _, _ := l1.Status()

	l2 := New(dir, "claude-sonnet", Limits{DailyUSD: 1.0}) // "restart"
	tok2, usd2, _, _ := l2.Status()
	if tok2 != tok1 || usd2 != usd1 {
		t.Errorf("daily total not persisted across restart: had (%d,%.4f), reloaded (%d,%.4f)", tok1, usd1, tok2, usd2)
	}
	// And the persisted file is present and well-formed.
	b, err := os.ReadFile(filepath.Join(dir, "ledger.json"))
	if err != nil {
		t.Fatal(err)
	}
	var df dayFile
	if json.Unmarshal(b, &df) != nil || df.Tokens != tok1 {
		t.Errorf("ledger file malformed: %s", b)
	}
}

// A stale ledger from a previous UTC day must reset to zero.
func TestResetsOnNewDay(t *testing.T) {
	dir := t.TempDir()
	// Seed a ledger file dated in the past.
	stale := dayFile{Day: "2000-01-01", Tokens: 999999, USD: 9999}
	b, _ := json.Marshal(stale)
	if err := os.WriteFile(filepath.Join(dir, "ledger.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	l := New(dir, "claude-sonnet", Limits{})
	tok, usd, _, _ := l.Status()
	if tok != 0 || usd != 0 {
		t.Errorf("stale (previous-day) ledger must reset to 0, got (%d, %.2f)", tok, usd)
	}
}

func TestMeterFormatting(t *testing.T) {
	dir := t.TempDir()
	l := New(dir, "claude-sonnet", Limits{ShowMeter: true, DailyUSD: 5.0})
	l.Record("s", 1200, 300)
	m := l.Meter("s", 1200, 300)
	if m == "" {
		t.Fatal("meter should render when ShowMeter is on")
	}
	// Off by default.
	l2 := New(dir, "claude-sonnet", Limits{})
	if l2.Meter("s", 100, 100) != "" {
		t.Error("meter must be empty when ShowMeter is off")
	}
	t.Logf("meter: %s", m)
}

func TestHuman(t *testing.T) {
	cases := map[int]string{0: "0", 940: "940", 1200: "1.2k", 45200: "45.2k", 1_300_000: "1.3M", 1000: "1k"}
	for in, want := range cases {
		if got := human(in); got != want {
			t.Errorf("human(%d) = %q, want %q", in, got, want)
		}
	}
}
