package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/genai"
)

// currentSchemaTargets is set by dual_agent so geminiResearcher can re-derive
// targets from the live schema path (proxySchemaReload keeps it fresh).
var currentSchemaTargets string

// ---------- research types ----------

type researchResultLite struct {
	model string
	text  string
}

type verifyLite struct {
	Level      float64
	Confidence float64
}

type decisionRequestLite struct {
	Model     string                `json:"model"`
	Input     string                `json:"input"`
	Questions map[string]scoreQLite `json:"questions"`
}

type scoreQLite struct {
	Type         string   `json:"type"`
	Criteria     []string `json:"criteria"`
	Instructions string   `json:"instructions"`
}

// ---------- prompt builders ----------

// researchContextPrompt builds a rich oracle context from the live book plus
// per-market metadata (title, rules, volume) and any external observations.
func researchContextPrompt(t TargetMarket, b BookSnapshot, meta marketMeta) string {
	yesBid := fOr0(b.YesBid)
	yesAsk := fOr0(b.YesAsk)
	noBid := fOr0(b.NoBid)
	noAsk := fOr0(b.NoAsk)
	mid := bookMid(b)
	spread := 0.0
	if yesAsk > yesBid {
		spread = yesAsk - yesBid
	}
	bookSum := yesBid + noBid
	depth := b.YesDepth + b.NoDepth

	oracleHints := make([]string, 0)
	for _, obs := range agentSpaceObservations(t) {
		oracleHints = append(oracleHints, fmt.Sprintf("%s=%.4g%s", obs.Key, obs.Value, obs.Text))
	}
	var orb string
	if len(oracleHints) > 0 {
		orb = "\nOracle observations: " + strings.Join(oracleHints, "; ") + "."
	}

	metaStr := ""
	if meta.Title != "" {
		metaStr = fmt.Sprintf("\nMarket: %s. Status=%s Volume=%s Close=%s.",
			meta.Title, meta.Status, meta.Volume, meta.Close)
	}
	if meta.Rules != "" {
		metaStr += fmt.Sprintf(" Rules: %s.", meta.Rules)
	}

	return fmt.Sprintf("Kalshi market %s (series %s, category %s).%s\n"+
		"LIVE BOOK: yes_bid=%.3f yes_ask=%.3f no_bid=%.3f no_ask=%.3f mid=%.3f spread=%.3f depth=%.0f "+
		"book_sum=%.4f. Strike=%.3f. Close=%s.%s",
		t.Ticker, t.Series, t.Category, metaStr,
		yesBid, yesAsk, noBid, noAsk, mid, spread, depth, bookSum, t.Strike,
		t.CloseTime.UTC().Format("15:04 Jan 02"), orb)
}

// currentSpace is the shared agent space; set at dual-agent startup.
var currentSpace func() *AgentSpace

// agentSpaceObservations returns observations whose key references the market
// series, so weather/temp/price oracles can steer the read.
func agentSpaceObservations(t TargetMarket) []FeedObservation {
	if currentSpace == nil {
		return nil
	}
	space := currentSpace()
	if space == nil {
		return nil
	}
	var out []FeedObservation
	for _, obs := range space.GetAllObservations() {
		if strings.Contains(obs.FeedID, t.Series) || strings.Contains(obs.Key, t.Series) ||
			strings.EqualFold(obs.FeedID, t.Feed) || strings.EqualFold(obs.Key, t.FeedKey) {
			out = append(out, obs)
		}
	}
	return out
}

func researcherPrompt(ctx string) string {
	return "You are a Kalshi market researcher. Given this live context:\n" + ctx +
		"\nGive a 2-3 sentence directional read with an explicit probability 0..1 for YES. " +
		"End with 'P=<number>'."
}

func communicatorPrompt(ctx string, pool []string) string {
	joined := strings.Join(pool, "\n")
	return "You are the senior trader synthesizing the research pool:\n" + ctx +
		"\n\nResearch pool:\n" + joined +
		"\n\nProduce a 1-paragraph independent synthesis with an explicit probability 0..1 for YES. " +
		"End with 'P=<number>'."
}

func bookMid(b BookSnapshot) float64 {
	bid := fOr0(b.YesBid)
	ask := fOr0(b.YesAsk)
	if ask <= 0 || ask > 1 {
		ask = bid + 0.05
	}
	return (bid + ask) / 2
}

func fOr0(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

// parseProbability extracts the trailing P=<number> from a model response.
// Returns math.NaN on failure; callers gate with math.IsNaN.
func parseProbability(text string) float64 {
	t := strings.ToUpper(text)
	i := strings.LastIndex(t, "P=")
	if i < 0 {
		return math.NaN()
	}
	tok := strings.TrimSpace(t[i+2:])
	for _, sep := range []string{" ", "\n", ",", ")"} {
		if j := strings.Index(tok, sep); j >= 0 {
			tok = tok[:j]
		}
	}
	v, err := strconv.ParseFloat(tok, 64)
	if err != nil || v < 0 || v > 1 {
		// only reinterpret as a percentage if it literally ends in %
		if strings.HasSuffix(tok, "%") {
			if pv, perr := strconv.ParseFloat(strings.TrimSuffix(tok, "%"), 64); perr == nil && pv >= 0 && pv <= 100 {
				return pv / 100
			}
		}
		return math.NaN()
	}
	return v
}

func firstN(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func partsToText(resp *genai.GenerateContentResponse) string {
	var b strings.Builder
	if resp == nil {
		return ""
	}
	for _, c := range resp.Candidates {
		if c.Content == nil {
			continue
		}
		for _, p := range c.Content.Parts {
			if p.Text != "" {
				b.WriteString(p.Text)
			}
		}
	}
	return b.String()
}

// ---------- lightweight free-tier quota gate (same published limits) ----------

type quotaSlim struct {
	mu      sync.Mutex
	day     map[string]int
	lastDay time.Time
}

func newQuotaSlim() *quotaSlim {
	return &quotaSlim{day: map[string]int{}, lastDay: time.Now()}
}

// take increments the model's daily counter and returns whether the RPD cap
// was NOT exceeded.
func (q *quotaSlim) take(model string, rpd int) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := time.Now()
	if now.Day() != q.lastDay.Day() || now.Sub(q.lastDay) >= 24*time.Hour {
		q.day = map[string]int{}
		q.lastDay = now
	}
	if rpd > 0 && q.day[model] >= rpd {
		return false
	}
	q.day[model]++
	return true
}
