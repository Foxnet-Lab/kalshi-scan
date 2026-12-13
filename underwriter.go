package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"time"
)

// ---------- Underwriter (bookie) agent ----------
//
// The execution agent trades on raw edge; the Underwriter is the "bookie" that
// underwrites each bet before it reaches the exchange. Given the market, the
// live book, and the researcher's read, it returns a position plan:
//
//	{ approved, max_contracts, max_price, min_edge_required, reason }
//
// The executor then caps order size to min(cap, underwriter.max_contracts) and
// refuses bets worse than max_price / min_edge_required. Runs on the OpenRouter
// free model router (":free" primary, paid BYOK fallback) with the same
// alternating exponential backoff as research, so a rate-limited free tier
// never blocks a trade decision — it degrades to the paid BYOK route, and a
// total failure fails open to the static executor caps (already tiny).

// UnderwriteVerdict is the structured plan the bookie returns for one bet.
type UnderwriteVerdict struct {
	Approved        bool    `json:"approved"`
	MaxContracts    float64 `json:"max_contracts"`
	MaxPrice        float64 `json:"max_price"`         // refuse bets above this
	MinEdgeRequired float64 `json:"min_edge_required"` // refuse bets under this (net)
	Reason          string  `json:"reason"`
}

// Underwriter is the bookie contract the executor consults before every bet.
type Underwriter interface {
	Underwrite(ctx context.Context, sig EnrichedSignal, book BookSnapshot) (UnderwriteVerdict, error)
}

// underwriterAgent sizes bets like a bookie. Free-router first, paid BYOK
// fallback, optional cache.
type underwriterAgent struct {
	or          *openRouterClient
	modelFree   string // primary: free model router
	modelPaid   string // backup: paid BYOK route
	verbose     bool
	enableCache bool

	mu    sync.Mutex
	cache map[string]uwCacheEntry // ticker -> last verdict
}

type uwCacheEntry struct {
	verdict UnderwriteVerdict
	expires time.Time
}

// NewUnderwriterAgent builds the bookie. If openrouter client is nil the
// underwriter is unusable (executor ignores it and uses static caps).
func NewUnderwriterAgent(or *openRouterClient, modelFree, modelPaid string, verbose bool) *underwriterAgent {
	if modelFree == "" {
		modelFree = orCommunicatorModelDefault + freeSuffix // gemma-4-26b :free
	}
	if modelPaid == "" {
		modelPaid = orCommunicatorModelDefault
	}
	return &underwriterAgent{
		or:          or,
		modelFree:   modelFree,
		modelPaid:   modelPaid,
		verbose:     verbose,
		enableCache: true,
		cache:       map[string]uwCacheEntry{},
	}
}

// Underwrite asks the bookie to plan a position for ticker given the live
// signal and book. Returns a sane default (approve, conservative) when the
// model is unavailable so the executor's static caps remain the backstop.
func (u *underwriterAgent) Underwrite(ctx context.Context, sig EnrichedSignal, book BookSnapshot) (UnderwriteVerdict, error) {
	v, err := u.underwriteWithModel(ctx, sig, book, u.modelFree)
	if err == nil {
		return v, nil
	}
	if u.verbose {
		fmt.Fprintf(os.Stderr, "[UNDERWRITER] free router failed (%v); trying paid BYOK\n", err)
	}
	v, err2 := u.underwriteWithModel(ctx, sig, book, u.modelPaid)
	if err2 == nil {
		return v, nil
	}
	if u.verbose {
		fmt.Fprintf(os.Stderr, "[UNDERWRITER] underwriter unavailable for %s (%v)\n", sig.Ticker, err2)
	}
	return u.defaultVerdict(sig), err2
}

// defaultVerdict is the fail-open-but-tiny fallback: allow the static cap to
// decide (max_contracts = cap, no price/edge veto).
func (u *underwriterAgent) defaultVerdict(sig EnrichedSignal) UnderwriteVerdict {
	if u.enableCache {
		u.mu.Lock()
		defer u.mu.Unlock()
		if c, ok := u.cache[sig.Ticker]; ok && time.Now().Before(c.expires) {
			return c.verdict
		}
	}
	return UnderwriteVerdict{Approved: true, MaxContracts: 1, MaxPrice: 1.0, MinEdgeRequired: 0, Reason: "underwriter unavailable; static cap fallback"}
}

// underwriteWithModel routes one structured ask through the OpenRouter client
// with alternating free<->paid fallback baked in by chatWithFallback.
func (u *underwriterAgent) underwriteWithModel(ctx context.Context, sig EnrichedSignal, book BookSnapshot, prefer string) (UnderwriteVerdict, error) {
	if u.or == nil {
		return UnderwriteVerdict{}, fmt.Errorf("no openrouter client")
	}
	if u.enableCache {
		u.mu.Lock()
		if c, ok := u.cache[sig.Ticker]; ok && time.Now().Before(c.expires) {
			u.mu.Unlock()
			return c.verdict, nil
		}
		u.mu.Unlock()
	}

	system := "You are the UNDERWRITER (bookie) for a Kalshi trading desk. You set position limits and price limits per bet. " +
		"Reply with ONLY a JSON object: {\"approved\": bool, \"max_contracts\": number, \"max_price\": 0..1, \"min_edge_required\": 0..1, \"reason\": \"one sentence\"}. " +
		"Be conservative: this account has a small runway. max_contracts defaults to 1 unless the read is unusually strong. Never exceed 5."
	prompt := fmt.Sprintf(
		"Market %s (%s, %s). Target side=%s researcher_p=%.3f confidence=%.2f verifier_level=%.2f edge_after_fee=%.3f. "+
			"Book: yes_bid=%.3f yes_ask=%.3f no_bid=%.3f no_ask=%.3f depth=%.0f. Close=%s. "+
			"Rationale: %s. How many contracts is it safe to hold on this market, at what max price, and with what min edge?",
		sig.Ticker, sig.Series, sig.Category, sig.TargetSide, sig.TrueProbYES, sig.Confidence,
		sig.VerifierLevel, sig.MinEdge, fOr0(book.YesBid), fOr0(book.YesAsk), fOr0(book.NoBid), fOr0(book.NoAsk),
		book.YesDepth+book.NoDepth, sig.ExpiresAt.UTC().Format("15:04 Jan 02"), firstN(sig.Rationale, 160))

	// free router primary, paid BYOK alternate — chatWithFallback already
	// alternates + backs off exponentially on 429/5xx/connection drops.
	text, used, err := u.or.chatWithFallback(ctx, prefer, u.modelPaid, system, prompt, 96, true)
	if err != nil {
		return UnderwriteVerdict{}, err
	}
	obj, err := extractJSONObject(text)
	if err != nil {
		return UnderwriteVerdict{}, fmt.Errorf("underwriter parse: %w (%s)", err, clipFirst(text, 80))
	}
	var v struct {
		Approved        bool    `json:"approved"`
		MaxContracts    float64 `json:"max_contracts"`
		MaxPrice        float64 `json:"max_price"`
		MinEdgeRequired float64 `json:"min_edge_required"`
		Reason          string  `json:"reason"`
	}
	if err := json.Unmarshal([]byte(obj), &v); err != nil {
		return UnderwriteVerdict{}, fmt.Errorf("underwriter parse: %w (%s)", err, clipFirst(text, 80))
	}
	vd := UnderwriteVerdict{
		Approved:        v.Approved,
		MaxContracts:    clampContracts(v.MaxContracts),
		MaxPrice:        v.MaxPrice,
		MinEdgeRequired: clampEdge(v.MinEdgeRequired),
		Reason:          firstN(strings.TrimSpace(v.Reason), 120),
	}
	// 0 / unset max_price means "no price veto" — never block the whole market.
	if vd.MaxPrice <= 0 || vd.MaxPrice > 1 {
		vd.MaxPrice = 1.0
	}
	if u.verbose {
		fmt.Fprintf(os.Stderr, "[UNDERWRITER] %s approve=%v n=%.0f maxprice=%.3f minedge=%.3f via %s\n",
			sig.Ticker, vd.Approved, vd.MaxContracts, vd.MaxPrice, vd.MinEdgeRequired, used)
	}
	if u.enableCache {
		u.mu.Lock()
		u.cache[sig.Ticker] = uwCacheEntry{verdict: vd, expires: time.Now().Add(45 * time.Second)}
		u.mu.Unlock()
	}
	return vd, nil
}

// clampContracts bounds the bookie's size opinion to a sane desk range.
func clampContracts(n float64) float64 {
	if math.IsNaN(n) || n <= 0 {
		return 1
	}
	if n > 5 {
		return 5
	}
	return math.Round(n)
}

// clampEdge bounds the edge requirement to a sane range (0 .. 0.25).
func clampEdge(e float64) float64 {
	if math.IsNaN(e) || e < 0 {
		return 0
	}
	if e > 0.25 {
		return 0.25
	}
	return e
}
