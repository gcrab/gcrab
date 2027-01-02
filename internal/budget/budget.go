// Package budget is gcrab's spend ledger: a hard, fail-closed cost cap.
//
// The #1 complaint against self-hosted agents is runaway cost with no way to
// stop it — incumbents let you WATCH the bill climb but never halt on it. gcrab
// inverts that: before every provider call the kernel asks the ledger whether
// the call would push the day's (or session's) spend past a configured ceiling,
// and if so the turn stops BEFORE the call is made. The cap is a brake, not a
// gauge.
//
// Two horizons:
//   - Daily: persisted to disk (survives restarts; resets at UTC midnight) so a
//     process bounce can't reset the meter and blow the cap.
//   - Session: in-memory per session id, for a per-conversation ceiling.
//
// Cost is tokens × per-model price. Prices come from a small built-in table
// (approximate — override in config) or explicit config. If no price is known
// the dollar cap is inert but the token cap and meter still work.
package budget

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Limits is the configured ceiling. Any field of 0 means "no cap on that axis".
type Limits struct {
	DailyUSD      float64
	DailyTokens   int
	SessionUSD    float64
	SessionTokens int
	ShowMeter     bool
	// Price overrides (USD per million tokens). 0 = use the built-in table.
	InputUSDPerMTok  float64
	OutputUSDPerMTok float64
}

// Ledger tracks spend and enforces the caps. Safe for concurrent use.
type Ledger struct {
	mu      sync.Mutex
	path    string // daily-ledger file
	limits  Limits
	inRate  float64 // USD per input token
	outRate float64 // USD per output token
	priced  bool    // whether a $ rate is known
	model   string  // the configured model, which the price overrides apply to

	nowUTC func() time.Time // injectable clock for tests

	day         string
	dayTokens   int
	dayUSD      float64
	daySearches int // paid web searches today
	session     map[string]*spend
}

type spend struct {
	tokens int
	usd    float64
}

type dayFile struct {
	Day      string  `json:"day"`
	Tokens   int     `json:"tokens"`
	USD      float64 `json:"usd"`
	Searches int     `json:"searches,omitempty"`
}

// New builds a ledger for a model. dataDir is where the daily file lives.
func New(dataDir, model string, lim Limits) *Ledger {
	inMTok, outMTok, known := priceFor(model)
	if lim.InputUSDPerMTok > 0 {
		inMTok, known = lim.InputUSDPerMTok, true
	}
	if lim.OutputUSDPerMTok > 0 {
		outMTok, known = lim.OutputUSDPerMTok, true
	}
	l := &Ledger{
		path:    filepath.Join(dataDir, "ledger.json"),
		limits:  lim,
		inRate:  inMTok / 1e6,
		outRate: outMTok / 1e6,
		priced:  known,
		model:   model,
		nowUTC:  func() time.Time { return time.Now().UTC() },
		session: map[string]*spend{},
	}
	l.loadDay()
	return l
}

// Priced reports whether dollar amounts are meaningful (a price is known).
func (l *Ledger) Priced() bool { return l.priced }

// Cost of a call in USD (0 if no price is known).
func (l *Ledger) Cost(inTok, outTok int) float64 {
	return float64(inTok)*l.inRate + float64(outTok)*l.outRate
}

func (l *Ledger) loadDay() {
	today := l.nowUTC().Format("2006-01-02")
	l.day = today
	b, err := os.ReadFile(l.path) // #nosec G304 -- fixed path in the data dir
	if err != nil {
		return
	}
	var df dayFile
	if json.Unmarshal(b, &df) == nil && df.Day == today {
		l.dayTokens, l.dayUSD, l.daySearches = df.Tokens, df.USD, df.Searches
	}
	// A stale day (df.Day != today) is intentionally ignored → resets at midnight.
}

// rollDay resets the daily counters if the UTC date changed. Caller holds mu.
func (l *Ledger) rollDay() {
	today := l.nowUTC().Format("2006-01-02")
	if today != l.day {
		l.day, l.dayTokens, l.dayUSD, l.daySearches = today, 0, 0, 0
	}
}

// Allow reports whether a call whose ESTIMATED usage is (estIn, estOut) may
// proceed without pushing any configured cap over. Fail-closed: if it would
// cross a ceiling, it is refused before the call is made.
func (l *Ledger) Allow(session string, estIn, estOut int) (bool, string) {
	return l.AllowModel(session, "", estIn, estOut)
}

// AllowModel is Allow for a call made on model ("" = the configured model),
// priced at that model's rates.
func (l *Ledger) AllowModel(session, model string, estIn, estOut int) (bool, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollDay()

	estTok := estIn + estOut
	estUSD := l.costLocked(model, Usage{Input: estIn, Output: estOut})

	if l.limits.DailyTokens > 0 && l.dayTokens+estTok > l.limits.DailyTokens {
		return false, fmt.Sprintf("daily token cap reached (%s used of %s)", human(l.dayTokens), human(l.limits.DailyTokens))
	}
	priced := l.priced
	if model != "" && model != l.model {
		_, _, priced = priceFor(model)
	}
	if l.limits.DailyUSD > 0 && priced && l.dayUSD+estUSD > l.limits.DailyUSD {
		return false, fmt.Sprintf("daily spend cap reached ($%.2f used of $%.2f)", l.dayUSD, l.limits.DailyUSD)
	}
	if s := l.session[session]; s != nil {
		if l.limits.SessionTokens > 0 && s.tokens+estTok > l.limits.SessionTokens {
			return false, fmt.Sprintf("session token cap reached (%s used of %s)", human(s.tokens), human(l.limits.SessionTokens))
		}
		if l.limits.SessionUSD > 0 && priced && s.usd+estUSD > l.limits.SessionUSD {
			return false, fmt.Sprintf("session spend cap reached ($%.2f used of $%.2f)", s.usd, l.limits.SessionUSD)
		}
	}
	return true, ""
}

// Record adds ACTUAL usage after a call and persists the daily total.
func (l *Ledger) Record(session string, inTok, outTok int) {
	l.RecordUsage(session, Usage{Input: inTok, Output: outTok})
}

// Usage is what one call used. Input excludes the cached tokens, as the
// Anthropic API reports it.
type Usage struct {
	Model      string // "" = the configured model
	Input      int
	Output     int
	CacheRead  int // billed at a tenth of the input rate
	CacheWrite int // billed at 1.25 times the input rate (5-minute cache)
}

// Tokens is every token the call was billed for.
func (u Usage) Tokens() int { return u.Input + u.Output + u.CacheRead + u.CacheWrite }

// CostOf prices u at its model's rates (0 when no price is known).
func (l *Ledger) CostOf(u Usage) float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.costLocked(u.Model, u)
}

// PricedModel reports whether dollar amounts are meaningful for model.
func (l *Ledger) PricedModel(model string) bool {
	if model == "" || model == l.model {
		return l.priced
	}
	_, _, known := priceFor(model)
	return known
}

func (l *Ledger) costLocked(model string, u Usage) float64 {
	in, out := l.inRate, l.outRate
	if model != "" && model != l.model {
		inM, outM, _ := priceFor(model)
		in, out = inM/1e6, outM/1e6
	}
	return float64(u.Input)*in + float64(u.Output)*out +
		float64(u.CacheRead)*in*0.1 + float64(u.CacheWrite)*in*1.25
}

// RecordUsage adds ACTUAL usage, cache tokens and the model included.
func (l *Ledger) RecordUsage(session string, u Usage) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollDay()
	tok := u.Tokens()
	usd := l.costLocked(u.Model, u)
	l.dayTokens += tok
	l.dayUSD += usd
	s := l.session[session]
	if s == nil {
		s = &spend{}
		l.session[session] = s
	}
	s.tokens += tok
	s.usd += usd
	l.persist()
}

// ReserveSearch is the brake for web searches, which cost money per request
// rather than per token. It checks the caps and, if the search fits, counts
// it — in one step, so two concurrent turns cannot both take the last one.
//
// usd is the price of one search (0 for a provider that charges nothing);
// dailyCap is the most searches allowed per UTC day (0 = no count cap).
//
// The search is counted when it is RESERVED, before the request is made. A
// request that then fails may not have been billed, so the meter can read
// high. That is the same choice the token estimate makes, for the same
// reason: a cap that can under-count is not a cap.
//
// The dollar check does not depend on the model having a known price, unlike
// Allow: a search's price is known even when the model's is not.
func (l *Ledger) ReserveSearch(usd float64, dailyCap int) (bool, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollDay()
	if dailyCap > 0 && l.daySearches+1 > dailyCap {
		return false, fmt.Sprintf("daily web search cap reached (%d of %d used)", l.daySearches, dailyCap)
	}
	if usd > 0 && l.limits.DailyUSD > 0 && l.dayUSD+usd > l.limits.DailyUSD {
		return false, fmt.Sprintf("daily spend cap reached ($%.2f used of $%.2f)", l.dayUSD, l.limits.DailyUSD)
	}
	l.daySearches++
	l.dayUSD += usd
	l.persist()
	return true, ""
}

// Searches returns how many web searches were counted today.
func (l *Ledger) Searches() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollDay()
	return l.daySearches
}

// persist writes the daily total atomically. Caller holds mu.
func (l *Ledger) persist() {
	df := dayFile{Day: l.day, Tokens: l.dayTokens, USD: l.dayUSD, Searches: l.daySearches}
	b, err := json.Marshal(df)
	if err != nil {
		return
	}
	tmp := l.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, l.path)
	}
}

// Meter returns a compact one-line status for a reply, or "" if disabled.
func (l *Ledger) Meter(session string, lastIn, lastOut int) string {
	if !l.limits.ShowMeter {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	last := human(lastIn + lastOut)
	var b strings.Builder
	fmt.Fprintf(&b, "— %s tok", last)
	if l.priced {
		fmt.Fprintf(&b, " · $%.4f", l.Cost(lastIn, lastOut))
	}
	fmt.Fprintf(&b, " · today %s tok", human(l.dayTokens))
	if l.limits.DailyTokens > 0 {
		fmt.Fprintf(&b, "/%s", human(l.limits.DailyTokens))
	}
	if l.priced {
		fmt.Fprintf(&b, " · $%.2f", l.dayUSD)
		if l.limits.DailyUSD > 0 {
			fmt.Fprintf(&b, "/$%.2f", l.limits.DailyUSD)
		}
	}
	return b.String()
}

// Status returns today's totals (for `gcrab budget` / doctor).
func (l *Ledger) Status() (tokens int, usd float64, priced bool, lim Limits) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollDay()
	return l.dayTokens, l.dayUSD, l.priced, l.limits
}

// human formats a token count compactly: 940, 1.2k, 45.2k, 1.3M.
func human(n int) string {
	switch {
	case n < 1000:
		return fmt.Sprintf("%d", n)
	case n < 1_000_000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1000), ".0") + "k"
	default:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e6), ".0") + "M"
	}
}

// priceFor returns approximate USD-per-million-token input/output rates for a
// model, matched by substring. These are ballpark figures for out-of-the-box
// dollar tracking; operators should override with real prices in config.
func priceFor(model string) (inMTok, outMTok float64, known bool) {
	m := strings.ToLower(model)
	table := []struct {
		sub     string
		in, out float64
	}{
		// Most specific first: matching is by substring, in order.
		{"fable-5-2", 8, 40}, {"mythos-5-2", 8, 40}, {"fable", 10, 50}, {"mythos", 10, 50},
		{"opus-5-6", 4, 20}, {"opus-5-5", 4, 20}, {"opus-5", 5, 25},
		{"opus-4-8", 5, 25}, {"opus-4-7", 5, 25}, {"opus-4-6", 5, 25}, {"opus-4-5", 5, 25},
		{"claude-opus", 15, 75}, {"opus", 15, 75},
		{"sonnet-5", 2, 10},
		{"claude-sonnet", 3, 15}, {"sonnet", 3, 15},
		{"haiku-5", 0.1, 0.5}, {"haiku-4-5", 1, 5},
		{"claude-haiku", 0.8, 4}, {"haiku", 0.8, 4},
		{"gpt-4o-mini", 0.15, 0.6}, {"gpt-4o", 2.5, 10}, {"gpt-4.1", 2, 8},
		{"o3", 2, 8}, {"o4", 1.1, 4.4},
		{"glm", 0.5, 1.5}, {"qwen", 0.3, 0.9}, {"deepseek", 0.27, 1.1},
		{"gemini", 0.3, 1.2}, {"mistral", 0.4, 1.2}, {"llama", 0.2, 0.6},
	}
	for _, e := range table {
		if strings.Contains(m, e.sub) {
			return e.in, e.out, true
		}
	}
	return 0, 0, false
}

// ForgetSession drops a session's in-memory spend (its share of the daily
// total stays: that money was spent).
func (l *Ledger) ForgetSession(session string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.session, session)
}

// PriceFor returns gcrab's built-in USD-per-million-token rates for a model,
// and whether the model is known.
func PriceFor(model string) (inMTok, outMTok float64, known bool) { return priceFor(model) }
