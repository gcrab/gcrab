package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gcrab/gcrab/internal/budget"
)

// ValueModel is one model value routing may pick: its quality score on any
// scale (higher is better, e.g. a leaderboard score) and, optionally, its
// prices and effort. Prices of 0 use gcrab's built-in table.
type ValueModel struct {
	Model            string  `json:"model"`
	Score            float64 `json:"score"`
	Effort           string  `json:"effort,omitempty"`
	InputUSDPerMTok  float64 `json:"input_usd_per_mtok,omitempty"`
	OutputUSDPerMTok float64 `json:"output_usd_per_mtok,omitempty"`
}

// ValueRouting picks a model by difficulty label: the cheapest model whose
// score is at least the label's share of the best score (for example easy
// 0.60, medium 0.75, hard 0.90). When a call on it fails or is refused, the
// call steps up to the next higher-scoring models, up to MaxStepUps of them.
//
// The caller passes only the label, so what counts as easy stays the
// caller's; which model serves each label stays in one place.
type ValueRouting struct {
	// Thresholds maps each label to its share of the best score (0 to 1].
	Thresholds map[string]float64 `json:"thresholds"`
	// Models are the candidates. ScoresFile, when set, replaces them with
	// the file's {"models": [...]} and is re-read when it changes, so a job
	// can refresh scores without a restart.
	Models     []ValueModel `json:"models"`
	ScoresFile string       `json:"scores_file,omitempty"`
	// MaxStepUps bounds the step-up chain (default 2).
	MaxStepUps int `json:"max_step_ups,omitempty"`

	mu       sync.Mutex
	fileMod  time.Time
	fileSize int64
	loaded   []ValueModel
}

// DefaultThresholds are the shares used when none are given.
func DefaultThresholds() map[string]float64 {
	return map[string]float64{"easy": 0.60, "medium": 0.75, "hard": 0.90}
}

func (v *ValueRouting) validate() error {
	if len(v.Thresholds) == 0 {
		v.Thresholds = DefaultThresholds()
	}
	for l, t := range v.Thresholds {
		if strings.TrimSpace(l) == "" || !(t > 0 && t <= 1) {
			return fmt.Errorf("value routing: threshold %q=%v must be above 0 and at most 1", l, t)
		}
	}
	if v.MaxStepUps < 0 {
		return errors.New("value routing: max_step_ups is negative")
	}
	if v.MaxStepUps == 0 {
		v.MaxStepUps = 2
	}
	if v.ScoresFile == "" {
		return checkModels(v.Models)
	}
	_, err := v.models()
	return err
}

func checkModels(ms []ValueModel) error {
	if len(ms) == 0 {
		return errors.New("value routing: no models")
	}
	seen := map[string]bool{}
	for _, m := range ms {
		if strings.TrimSpace(m.Model) == "" || seen[m.Model] {
			return fmt.Errorf("value routing: model %q is empty or listed twice", m.Model)
		}
		seen[m.Model] = true
		if !(m.Score > 0) || math.IsInf(m.Score, 0) {
			return fmt.Errorf("value routing: %s: score must be above 0", m.Model)
		}
		if !validEffort[m.Effort] {
			return fmt.Errorf("value routing: %s: effort %q is not valid", m.Model, m.Effort)
		}
		if m.InputUSDPerMTok < 0 || m.OutputUSDPerMTok < 0 {
			return fmt.Errorf("value routing: %s: a price is negative", m.Model)
		}
	}
	return nil
}

// models returns the current candidates, re-reading ScoresFile when it
// changed. A file that no longer parses keeps the last good list.
func (v *ValueRouting) models() ([]ValueModel, error) {
	if v.ScoresFile == "" {
		return v.Models, nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	fi, err := os.Stat(v.ScoresFile)
	if err != nil {
		if v.loaded != nil {
			return v.loaded, nil
		}
		return nil, fmt.Errorf("value routing: scores_file: %w", err)
	}
	if v.loaded != nil && fi.ModTime().Equal(v.fileMod) && fi.Size() == v.fileSize {
		return v.loaded, nil
	}
	b, err := os.ReadFile(v.ScoresFile)
	var f struct {
		Models []ValueModel `json:"models"`
	}
	if err == nil {
		err = json.Unmarshal(b, &f)
	}
	if err == nil {
		err = checkModels(f.Models)
	}
	if err != nil {
		if v.loaded != nil {
			return v.loaded, nil
		}
		return nil, fmt.Errorf("value routing: scores_file: %w", err)
	}
	v.loaded, v.fileMod, v.fileSize = f.Models, fi.ModTime(), fi.Size()
	return v.loaded, nil
}

// blendedPrice is a rough cost per call for ranking: input weighted 3:1
// over output, as a tool loop mostly resends context.
func blendedPrice(m ValueModel) (float64, bool) {
	in, out, known := budget.PriceFor(m.Model)
	if m.InputUSDPerMTok > 0 {
		in, known = m.InputUSDPerMTok, true
	}
	if m.OutputUSDPerMTok > 0 {
		out = m.OutputUSDPerMTok
	}
	return 3*in + out, known
}

// Pick returns the route for a difficulty label: the chosen model, its
// effort, and the step-up chain as fallbacks.
func (v *ValueRouting) Pick(label string) (Route, error) {
	t, ok := v.Thresholds[label]
	if !ok {
		return Route{}, fmt.Errorf("value routing: no difficulty named %q", label)
	}
	ms, err := v.models()
	if err != nil {
		return Route{}, err
	}
	best := 0.0
	for _, m := range ms {
		best = math.Max(best, m.Score)
	}
	type cand struct {
		m     ValueModel
		price float64
	}
	var eligible []cand
	for _, m := range ms {
		if m.Score < t*best {
			continue
		}
		p, known := blendedPrice(m)
		if !known {
			// An unpriced model cannot be called cheapest; rank it last.
			p = math.Inf(1)
		}
		eligible = append(eligible, cand{m, p})
	}
	sort.SliceStable(eligible, func(i, j int) bool {
		if eligible[i].price != eligible[j].price {
			return eligible[i].price < eligible[j].price
		}
		return eligible[i].m.Score > eligible[j].m.Score
	})
	pick := eligible[0].m // the best model always qualifies
	// Step up: the models scoring above the pick, next-best first.
	var up []ValueModel
	for _, m := range ms {
		if m.Score > pick.Score {
			up = append(up, m)
		}
	}
	sort.SliceStable(up, func(i, j int) bool { return up[i].Score < up[j].Score })
	if len(up) > v.MaxStepUps {
		up = up[:v.MaxStepUps]
	}
	r := Route{Model: pick.Model, Effort: pick.Effort}
	for _, m := range up {
		r.Fallbacks = append(r.Fallbacks, m.Model)
	}
	return r, nil
}
