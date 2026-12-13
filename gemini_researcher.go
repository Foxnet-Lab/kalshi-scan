package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/genai"
)

// ---------- Gemini primary researcher ----------
//
// This is the PRIMARY research pipeline. It replaces the legacy
// deterministic/book-mid researcher for schema targets and publishes
// EnrichedSignals directly into the shared AgentSpace, which the executor
// consumes to place/cancel/pull bets. Every call respects free-tier quotas and
// optionally uses Google Search grounding.

type geminiResearcher struct {
	space       *AgentSpace
	client      *genai.Client
	kclient     *Client // Kalshi trade client for market metadata lookups
	apiKey      string
	pollEvery   time.Duration
	researchPM  time.Duration // per-market pacing to stay under RPM
	grounding   bool          // enable Google Search grounding
	minVerifier float64       // decision-1 confidence gate for ACTIVE
	verifierLvl float64       // decision-1 rubric level (0..4) for agreement
	verbose     bool

	mu      sync.Mutex
	g       *quotaSlim
	dataDir string
	meta    map[string]marketMeta // cached market metadata
	metaLk  sync.Mutex
}

type geminiOpts struct {
	apiKey      string
	kclient     *Client
	pollEvery   time.Duration
	grounding   bool
	minVerifier float64
	verifierLvl float64 // rubric level (0..4) required for agreement, default 3.0
	verbose     bool
}

// marketMeta is the per-market distinguishing context fetched from Kalshi.
type marketMeta struct {
	Title  string `json:"title"`
	Rules  string `json:"rules_primary"`
	Volume string `json:"volume"`
	Close  string `json:"close_time"`
	Status string `json:"status"`
	Strike string `json:"strike"`
}

func newGeminiResearcher(space *AgentSpace, o geminiOpts) (*geminiResearcher, error) {
	if o.pollEvery <= 0 {
		o.pollEvery = 20 * time.Second
	}
	if o.minVerifier <= 0 {
		o.minVerifier = 0.45
	}
	if o.verifierLvl <= 0 {
		o.verifierLvl = 3.0
	}
	client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:  o.apiKey,
		Backend: genai.BackendGeminiAPI,
	})
	if err != nil {
		return nil, fmt.Errorf("genai client: %w", err)
	}
	return &geminiResearcher{
		space:       space,
		client:      client,
		kclient:     o.kclient,
		apiKey:      o.apiKey,
		pollEvery:   o.pollEvery,
		grounding:   o.grounding,
		minVerifier: o.minVerifier,
		verifierLvl: o.verifierLvl,
		verbose:     o.verbose,
		g:           newQuotaSlim(),
		dataDir:     kalshiDataDir(),
		meta:        map[string]marketMeta{},
	}, nil
}

// Run is the research loop.
func (r *geminiResearcher) Run(ctx context.Context) {
	tk := time.NewTicker(r.pollEvery)
	defer tk.Stop()
	fmt.Printf("[GEMINI] primary research pipeline active (poll=%v, grounding=%v, minVerifier=%.2f)\n",
		r.pollEvery, r.grounding, r.minVerifier)
	r.researchAll(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			r.researchAll(ctx)
		}
	}
}

// researchAll researches every TIGHT/book target and publishes a signal.
func (r *geminiResearcher) researchAll(ctx context.Context) {
	targets := r.targets()
	if len(targets) == 0 {
		return
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 2) // researchers+gemma overlap; verifier is serial
	for _, t := range targets {
		if t.Category == "deterministic" {
			continue // deterministic wins are solved locally, not by the LLM
		}
		wg.Add(1)
		go func(t TargetMarket) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			r.researchOne(ctx, t)
		}(t)
	}
	wg.Wait()
	r.saveVerdicts(ctx)
}

// metadataOf returns cached market metadata, fetching once from Kalshi on
// first use. Gives the model real per-market context (title, rules, volume)
// so reads vary instead of defaulting to the uniform book.
func (r *geminiResearcher) metadataOf(ticker string) marketMeta {
	r.metaLk.Lock()
	if m, ok := r.meta[ticker]; ok {
		r.metaLk.Unlock()
		return m
	}
	r.metaLk.Unlock()

	m := marketMeta{Status: "unknown"}
	if r.kclient != nil {
		if body, err := r.kclient.authedGet("/markets/"+ticker, nil); err == nil {
			var mr struct {
				Market struct {
					Title     string `json:"title"`
					Rules     string `json:"rules_primary"`
					Volume    string `json:"volume"`
					CloseTime string `json:"close_time"`
					Status    string `json:"status"`
					SubTitle  string `json:"sub_title"`
				} `json:"market"`
			}
			if json.Unmarshal(body, &mr) == nil {
				m = marketMeta{
					Title:  mr.Market.Title,
					Rules:  firstN(mr.Market.Rules, 140),
					Volume: mr.Market.Volume,
					Close:  mr.Market.CloseTime,
					Status: mr.Market.Status,
				}
				if mr.Market.SubTitle != "" {
					m.Title += " — " + firstN(mr.Market.SubTitle, 60)
				}
			}
		}
	}
	r.metaLk.Lock()
	r.meta[ticker] = m
	r.metaLk.Unlock()
	return m
}

// researchOne runs the researcher -> communicator -> verifier stack for one
// market and publishes the EnrichedSignal.
func (r *geminiResearcher) researchOne(ctx context.Context, t TargetMarket) {
	book, ok := r.space.GetBook(t.Ticker)
	if !ok {
		return
	}
	meta := r.metadataOf(t.Ticker)
	ctxPrompt := researchContextPrompt(t, book, meta)

	// Researchers (2x flash-lite, parallel, optional grounding).
	resCh := make(chan researchResultLite, 2)
	modelIDs := []string{"gemini-3.1-flash-lite", "gemini-3.5-flash-lite"}
	for _, m := range modelIDs {
		go func(m string) {
			res, _ := r.generate(ctx, m, researcherPrompt(ctxPrompt), false, false)
			resCh <- res
		}(m)
	}

	// Communicator (gemma, priority tier, optional grounding) waits for the
	// researcher pool then synthesizes a single probability.
	var pool []string
	for i := 0; i < len(modelIDs); i++ {
		select {
		case res := <-resCh:
			if res.text != "" {
				pool = append(pool, "["+res.model+"] "+res.text)
			}
		case <-ctx.Done():
			return
		}
	}
	est, err := r.generateStructuredGrounding(ctx, communicatorPrompt(ctxPrompt, pool), true, r.grounding)
	if err != nil {
		est = researchEstimate{Probability: math.NaN(), Side: "", Confidence: 0.5, Note: "communicator unavailable: " + err.Error()}
	}

	prob := est.Probability
	if math.IsNaN(prob) {
		prob = bookMid(book)
	}

	// Verifier: Gemini Decision 1 independent confirmation.
	vlv, verr := r.verify(ctx, t.Ticker, book, prob)

	side := "yes"
	if prob < 0.5 {
		side = "no"
	}

	conf := 0.5
	if verr == nil {
		conf = vlv.Confidence
	}

	// Direction-aware verifier gate. Level is a 0..4 rubric where
	// 0=Strong NO, 2=Neutral, 4=Strong YES. For the research read to go
	// ACTIVE, the verifier must AGREE in direction, not just clear a level
	// bar: a research-YES read needs Level >= verifierLvl; a research-NO
	// read needs Level <= (4 - verifierLvl). Agreement with sufficient
	// confidence is the only ACTIVE path.
	agrees := false
	if side == "yes" && vlv.Level >= r.verifierLvl {
		agrees = true
	} else if side == "no" && vlv.Level <= (4-r.verifierLvl) {
		agrees = true
	}

	// Strong opposition: verifier reliably points the other way. That is an
	// override, not just a weak read — mark PULL so standing bets get pulled.
	opposes := false
	if (side == "yes" && vlv.Level <= (4-r.verifierLvl)) ||
		(side == "no" && vlv.Level >= r.verifierLvl) {
		opposes = true
	}

	action := ActionNeutral
	switch {
	case verr != nil:
		// no verifier: research-only signal, never tradeable
		action = ActionNeutral
	case opposes && conf >= 0.6:
		// verifier contradicts the trade direction with conviction
		action = ActionPull
		if side == "yes" {
			side = "no"
		} else {
			side = "yes"
		}
	case agrees && conf >= r.minVerifier:
		// Extreme-probability reads need extra confidence: a p=0.98 claim with
		// conf 0.45 is a false positive; a p=0.98 claim needs ~0.85 confidence
		// to be believed. Scale the bar with how far from 0.5 we are.
		need := r.minVerifier
		dev := math.Abs(prob - 0.5)
		if dev > 0.40 {
			need = 0.80
		} else if dev > 0.25 {
			need = 0.65
		}
		if conf >= need {
			action = ActionActive
		} else {
			action = ActionNeutral
		}
	default:
		action = ActionNeutral
	}

	sig := EnrichedSignal{
		Ticker:        t.Ticker,
		Series:        t.Series,
		Category:      t.Category,
		TrueProbYES:   math.Round(prob*1000) / 1000,
		TrueProbNO:    math.Round((1-prob)*1000) / 1000,
		Confidence:    math.Round(conf*100) / 100,
		TargetSide:    side,
		FairPriceYES:  math.Round(prob*100) / 100,
		FairPriceNO:   math.Round((1-prob)*100) / 100,
		MinEdge:       0.03,
		MaxBuyPrice:   prob,
		Action:        action,
		Source:        "gemini-verified",
		ObservedValue: math.Round(prob*1000) / 1000,
		StrikeValue:   t.Strike,
		VerifierLevel: vlv.Level,
		VerifierConf:  vlv.Confidence,
		GroundingUsed: r.grounding,
		Rationale:     fmt.Sprintf("Gemini research p=%.3f verifier_level=%.2f conf=%.2f | %s", prob, vlv.Level, conf, firstN(est.Note, 90)),
		ExpiresAt:     t.CloseTime,
	}
	r.space.PublishSignal(sig)
	if r.verbose {
		fmt.Fprintf(os.Stderr, "[GEMINI][%s] p=%.3f side=%s action=%s verifier=%.2f conf=%.2f\n",
			t.Ticker, prob, side, action, vlv.Level, conf)
	}
}

// generate calls one generative model with optional grounding.
func (r *geminiResearcher) generate(ctx context.Context, model, prompt string, priority, grounding bool) (researchResultLite, error) {
	cfg := &genai.GenerateContentConfig{MaxOutputTokens: 220}
	if priority {
		cfg.ServiceTier = genai.ServiceTierPriority
	}
	if grounding {
		cfg.Tools = []*genai.Tool{{GoogleSearch: &genai.GoogleSearch{}}}
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		resp, err := r.client.Models.GenerateContent(ctx, model, genai.Text(prompt), cfg)
		if err == nil {
			return researchResultLite{model: model, text: partsToText(resp)}, nil
		}
		lastErr = err
		if isTransientError(err) {
			time.Sleep(time.Duration(attempt+2) * 2 * time.Second)
			continue
		}
		break
	}
	return researchResultLite{model: model}, lastErr
}

// verify runs Gemini Decision 1 over the market context.
func (r *geminiResearcher) verify(ctx context.Context, ticker string, book BookSnapshot, prob float64) (verifyLite, error) {
	if !r.g.take("gemini-decision-1", 10000) {
		return verifyLite{}, fmt.Errorf("verifier daily quota exhausted")
	}
	payload, _ := json.Marshal(decisionRequestLite{
		Model: "models/gemini-decision-1",
		Input: fmt.Sprintf("Market %s book yes_bid=%.3f yes_ask_implied=%.3f. Research probability=%.3f.", ticker, fOr0(book.YesBid), fOr0(book.YesAsk), prob),
		Questions: map[string]scoreQLite{
			"q1": {
				Type:         "score",
				Criteria:     []string{"Strong NO", "Weak NO", "Neutral", "Weak YES", "Strong YES"},
				Instructions: "Score how confident the market resolves YES. 0=NO certain, 4=YES certain.",
			},
		},
	})
	hc := &http.Client{Timeout: 45 * time.Second}
	req, err := http.NewRequestWithContext(ctx, "POST", "https://generativelanguage.googleapis.com/v1beta/decisions", bytes.NewReader(payload))
	if err != nil {
		return verifyLite{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", r.apiKey)
	resp, err := hc.Do(req)
	if err != nil {
		return verifyLite{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return verifyLite{}, err
	}
	var dr struct {
		Answers map[string]struct {
			Confidence float64 `json:"confidence"`
			Score      float64 `json:"score"`
		} `json:"answers"`
	}
	if err := json.Unmarshal(raw, &dr); err != nil {
		return verifyLite{}, err
	}
	if a, ok := dr.Answers["q1"]; ok {
		return verifyLite{Level: a.Score, Confidence: a.Confidence}, nil
	}
	return verifyLite{}, fmt.Errorf("no answer")
}

// targets pulls the researcher's target list from the shared space pattern.
func (r *geminiResearcher) targets() []TargetMarket {
	// Schema targets are loaded by dual_agent; the researcher re-derives them
	// from the live schema file so hot-reloaded markets are included.
	if o := currentSchemaTargets; o != "" {
		if ts, err := targetsFromSchema(o); err == nil {
			return ts
		}
	}
	return nil
}

func (r *geminiResearcher) saveVerdicts(ctx context.Context) {
	// placeholder for verdict persistence; signals already published to space
}

// researchEstimate is the structured probability extraction output asked of
// the LLM: {probability, side, confidence, note}.
type researchEstimate struct {
	Probability float64 `json:"probability"`
	Side        string  `json:"side"`
	Confidence  float64 `json:"confidence"`
	Note        string  `json:"note,omitempty"`
}

// generateStructuredGrounding asks the communicator (gemma) for a strict JSON
// probability estimate with optional Google Search grounding. Exact extraction
// instead of prose parsing: the model must emit {probability, side, confidence}.
func (r *geminiResearcher) generateStructuredGrounding(ctx context.Context, prompt string, priority, grounding bool) (researchEstimate, error) {
	schema := &genai.Schema{
		Type: genai.TypeObject,
		Properties: map[string]*genai.Schema{
			"probability": {Type: genai.TypeNumber, Description: "0..1 probability the market resolves YES", Minimum: floatPtr(0), Maximum: floatPtr(1)},
			"side":        {Type: genai.TypeString, Enum: []string{"yes", "no"}},
			"confidence":  {Type: genai.TypeNumber, Description: "0..1 confidence in this call", Minimum: floatPtr(0), Maximum: floatPtr(1)},
			"note":        {Type: genai.TypeString, Description: "one sentence rationale"},
		},
		Required: []string{"probability", "side", "confidence"},
	}
	cfg := &genai.GenerateContentConfig{
		MaxOutputTokens:  128,
		ResponseMIMEType: "application/json",
		ResponseSchema:   schema,
	}
	if priority {
		cfg.ServiceTier = genai.ServiceTierPriority
	}
	if grounding {
		cfg.Tools = []*genai.Tool{{GoogleSearch: &genai.GoogleSearch{}}}
	}
	var est researchEstimate
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		resp, err := r.client.Models.GenerateContent(ctx, "gemma-4-31b-it", genai.Text(prompt), cfg)
		if err != nil {
			lastErr = err
			// Retry transient network + rate-limit errors (503/429 timeouts and
			// context-deadline errors), which the earlier code skipped.
			if isTransientError(err) {
				time.Sleep(time.Duration(attempt+2) * 2 * time.Second)
				continue
			}
			break
		}
		raw := partsToText(resp)
		if r.verbose {
			fmt.Fprintf(os.Stderr, "[GEMINI-RAW] %s\n", clipFirst(raw, 200))
		}
		if err := json.Unmarshal([]byte(raw), &est); err != nil {
			lastErr = fmt.Errorf("structured parse: %w (%s)", err, clipFirst(raw, 60))
			continue
		}
		if math.IsNaN(est.Probability) || est.Probability < 0 || est.Probability > 1 {
			lastErr = fmt.Errorf("structured prob invalid: %v", est.Probability)
			continue
		}
		return est, nil
	}
	return est, lastErr
}

// isTransientError reports errors worth retrying: 429/503, timeouts, and
// network resets.
func isTransientError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	for _, sub := range []string{"429", "503", "UNAVAILABLE", "timeout", "deadline", "connection", "reset", "EOF"} {
		if strings.Contains(strings.ToLower(s), strings.ToLower(sub)) {
			return true
		}
	}
	return false
}

func floatPtr(f float64) *float64 { return &f }

func clipFirst(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
