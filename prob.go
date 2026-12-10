package main

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
)

// ---------- probability schema ----------

type SchemaClass int

const (
	ClassDead       SchemaClass = iota // no book
	ClassStale                         // book exists but one-sided dust
	ClassNeutral                       // two-sided, sum ~1.00, wide spread
	ClassTight                         // two-sided, tight spread - making territory
	ClassArbBuy                        // buy both sides < $1.00 (implied asks)
	ClassArbSell                       // sell both sides > $1.00 (hit both bids)
	ClassGuaranteed                    // deterministic rule + winning side known
)

func (c SchemaClass) String() string {
	switch c {
	case ClassDead:
		return "DEAD"
	case ClassStale:
		return "STALE"
	case ClassNeutral:
		return "NEUTRAL"
	case ClassTight:
		return "TIGHT"
	case ClassArbBuy:
		return "ARB_BUY"
	case ClassArbSell:
		return "ARB_SELL"
	case ClassGuaranteed:
		return "GUARANTEED"
	}
	return "?"
}

type ProbabilitySchema struct {
	Ticker         string   `json:"ticker"`
	YesBid         *float64 `json:"yes_bid"`
	NoBid          *float64 `json:"no_bid"`
	YesSize        float64  `json:"yes_size"`
	NoSize         float64  `json:"no_size"`
	MidProb        *float64 `json:"mid_probability"` // fair value from book
	BookSum        *float64 `json:"book_sum"`        // yes_bid + no_bid
	Deviation      *float64 `json:"deviation"`       // book_sum - 1.00
	ImpliedSpread  *float64 `json:"implied_spread"`  // (1-no_bid) - yes_bid
	ImpliedYesAsk  *float64 `json:"implied_yes_ask"` // 1 - no_bid
	ImpliedNoAsk   *float64 `json:"implied_no_ask"`  // 1 - yes_bid
	DepthImbalance *float64 `json:"depth_imbalance"` // (yes-no)/(yes+no), -1..1
	LiquidityScore float64  `json:"liquidity_score"` // 0-100
	SchemaClass    string   `json:"schema_class"`
	Deterministic  bool     `json:"deterministic"`
	Winner         string   `json:"winner,omitempty"`  // "yes" | "no" for GUARANTEED
	EdgePerCtr     *float64 `json:"edge_per_contract"` // $ profit per contract if actionable
	Confidence     float64  `json:"confidence"`        // 0-1
	Series         string   `json:"series"`
	RuleExcerpt    string   `json:"rule_excerpt,omitempty"`
	CloseTime      string   `json:"close_time,omitempty"` // real exchange close time when available
}

// ---------- deterministic rule parser ----------

var (
	reEquals = regexp.MustCompile(`(?i)if\s+(.+?)\s+equals\s+(\S+)\s+at`)
	// arithmetic guard: "1+1", "2+2" style LHS
	reArith = regexp.MustCompile(`^\s*\d+\s*\+\s*\d+\s*$`)
)

// parseDeterministic inspects a rules_primary string; returns winner ("yes"/"no") if outcome is mathematically certain.
func parseDeterministic(rules string) (bool, string) {
	if rules == "" {
		return false, ""
	}
	m := reEquals.FindStringSubmatch(rules)
	if m == nil {
		return false, ""
	}
	lhs, rhs := strings.TrimSpace(m[1]), strings.TrimSpace(m[2])
	if !reArith.MatchString(lhs) {
		return false, ""
	}
	// evaluate LHS: digits + digits (guarded by reArith)
	var a, b int
	if _, err := fmt.Sscanf(lhs, "%d+%d", &a, &b); err != nil {
		return false, ""
	}
	// parse RHS as number
	var r float64
	if _, err := fmt.Sscanf(rhs, "%g", &r); err != nil {
		return false, ""
	}
	claimTrue := float64(a+b) == r

	// which side does a TRUE claim resolve to?
	resolvesTo := "yes"
	if strings.Contains(strings.ToLower(rules), "resolves to no") {
		resolvesTo = "no"
	}

	if claimTrue {
		return true, resolvesTo
	}
	// claim false -> opposite side
	if resolvesTo == "yes" {
		return true, "no"
	}
	return true, "yes"
}

// ---------- classifier ----------

func classify(b BookInfo, deterministic bool, winner string, rules string) *ProbabilitySchema {
	s := &ProbabilitySchema{
		Ticker: b.Ticker,
		YesBid: b.YesBid, NoBid: b.NoBid,
		YesSize: b.YesSize, NoSize: b.NoSize,
		Deterministic: deterministic,
		Series:        seriesOf(b.Ticker),
		RuleExcerpt:   truncateStr(rules, 90),
	}
	if winner != "" && deterministic {
		s.Winner = winner
	}

	// implied values
	if b.NoBid != nil {
		v := 1.0 - *b.NoBid
		s.ImpliedYesAsk = &v
	}
	if b.YesBid != nil {
		v := 1.0 - *b.YesBid
		s.ImpliedNoAsk = &v
	}

	// book sum & deviation
	if b.YesBid != nil && b.NoBid != nil {
		sum := *b.YesBid + *b.NoBid
		s.BookSum = &sum
		dev := sum - 1.0
		s.Deviation = &dev
		spread := *s.ImpliedYesAsk - *b.YesBid
		s.ImpliedSpread = &spread

		// mid probability: midpoint of [yes_bid, implied_yes_ask] clamped
		mid := (*b.YesBid + *s.ImpliedYesAsk) / 2
		if mid < 0 {
			mid = 0
		}
		if mid > 1 {
			mid = 1
		}
		s.MidProb = &mid

		// depth imbalance
		total := b.YesSize + b.NoSize
		if total > 0 {
			imb := (b.YesSize - b.NoSize) / total
			s.DepthImbalance = &imb
		}

		// liquidity score: log-scaled depth, penalized by spread
		depthScore := math.Log10(1+total) / math.Log10(1+2_000_000) * 100 // 2M = 100
		tightness := 1.0
		if s.ImpliedSpread != nil {
			tightness = math.Max(0, 1-*s.ImpliedSpread/0.10) // 10c spread = 0
		}
		s.LiquidityScore = math.Min(100, depthScore*(0.5+0.5*tightness))
	}

	// classification + edge
	hasYes := b.YesBid != nil && *b.YesBid > 0
	hasNo := b.NoBid != nil && *b.NoBid > 0

	switch {
	case deterministic:
		s.SchemaClass = ClassGuaranteed.String()
		// edge = (1 - cost) per contract on winning side at current implied ask
		if s.Winner == "yes" && s.ImpliedYesAsk != nil {
			e := 1.0 - *s.ImpliedYesAsk
			s.EdgePerCtr = &e
			s.Confidence = 1.0
		} else if s.Winner == "no" && s.ImpliedNoAsk != nil {
			e := 1.0 - *s.ImpliedNoAsk
			s.EdgePerCtr = &e
			s.Confidence = 1.0
		}
	case hasYes && hasNo && s.Deviation != nil && *s.Deviation > 0.002: // sell both > $1.00
		s.SchemaClass = ClassArbSell.String()
		e := *s.Deviation // collect sum-1.00
		s.EdgePerCtr = &e
		s.Confidence = depthConfidence(s.LiquidityScore)
	case hasYes && hasNo && s.Deviation != nil && *s.Deviation < -0.02 && s.ImpliedSpread != nil && *s.ImpliedSpread < 0:
		// crossed: implied asks sum < 1 => buy both guaranteed
		s.SchemaClass = ClassArbBuy.String()
		e := -*s.Deviation
		s.EdgePerCtr = &e
		s.Confidence = depthConfidence(s.LiquidityScore)
	case hasYes && hasNo:
		if s.ImpliedSpread != nil && *s.ImpliedSpread <= 0.02 && s.LiquidityScore > 20 {
			s.SchemaClass = ClassTight.String()
		} else {
			s.SchemaClass = ClassNeutral.String()
		}
		s.Confidence = depthConfidence(s.LiquidityScore) * 0.5
	case hasYes || hasNo:
		s.SchemaClass = ClassStale.String()
		s.Confidence = 0.1
	default:
		s.SchemaClass = ClassDead.String()
	}
	return s
}

func depthConfidence(liq float64) float64 {
	return math.Min(1.0, liq/100.0)
}

func seriesOf(ticker string) string {
	// KXBTC1M-D-27JAN0809-T49025.57 -> KXBTC1M
	if i := strings.Index(ticker, "-"); i > 0 {
		return ticker[:i]
	}
	return ticker
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// ---------- narrowing / ranking ----------

type ProbFilter struct {
	MinLiquidity   float64 // 0-100
	MinDepth       float64 // contracts
	Classes        []SchemaClass
	MaxPerSeries   int
	OnlyActionable bool // GUARANTEED, ARB_* only
}

// Narrow takes all schemas and returns the ranked shortlist.
func Narrow(all []*ProbabilitySchema, f ProbFilter) []*ProbabilitySchema {
	allowed := map[string]bool{}
	for _, c := range f.Classes {
		allowed[c.String()] = true
	}
	if len(allowed) == 0 {
		for _, c := range []SchemaClass{ClassGuaranteed, ClassArbSell, ClassArbBuy, ClassTight} {
			allowed[c.String()] = true
		}
	}

	out := make([]*ProbabilitySchema, 0, len(all))
	for _, s := range all {
		if !allowed[s.SchemaClass] {
			continue
		}
		if f.OnlyActionable && s.SchemaClass != ClassGuaranteed.String() &&
			s.SchemaClass != ClassArbSell.String() && s.SchemaClass != ClassArbBuy.String() {
			continue
		}
		if s.LiquidityScore < f.MinLiquidity {
			continue
		}
		if s.YesSize+s.NoSize < f.MinDepth {
			continue
		}
		out = append(out, s)
	}

	// rank: guaranteed first, then edge descending, then liquidity
	sort.Slice(out, func(i, j int) bool {
		ri, rj := classRank(out[i]), classRank(out[j])
		if ri != rj {
			return ri < rj
		}
		ei, ej := 0.0, 0.0
		if out[i].EdgePerCtr != nil {
			ei = *out[i].EdgePerCtr
		}
		if out[j].EdgePerCtr != nil {
			ej = *out[j].EdgePerCtr
		}
		if ei != ej {
			return ei > ej
		}
		return out[i].LiquidityScore > out[j].LiquidityScore
	})

	// cap per series so one ladder doesn't drown everything
	if f.MaxPerSeries > 0 {
		seen := map[string]int{}
		capped := out[:0]
		for _, s := range out {
			if seen[s.Series] < f.MaxPerSeries {
				capped = append(capped, s)
				seen[s.Series]++
			}
		}
		out = capped
	}
	return out
}

func classRank(s *ProbabilitySchema) int {
	switch s.SchemaClass {
	case "GUARANTEED":
		return 0
	case "ARB_SELL":
		return 1
	case "ARB_BUY":
		return 2
	case "TIGHT":
		return 3
	}
	return 9
}
