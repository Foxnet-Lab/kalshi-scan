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
	space             *AgentSpace
	client            *genai.Client
	kclient           *Client // Kalshi trade client for market metadata lookups
	apiKey            string
	or                *openRouterClient // OpenRouter BYOK transport (nil = legacy genai)
	fr                *freeModelRouter  // free model router (nil = single fallback)
	researcherModel   string
	communicatorModel string
	orFreeBackup      bool // alternate to the :free model router on rate limits/drops
	pollEvery         time.Duration
	researchPM        time.Duration // per-market pacing to stay under RPM
	grounding         bool          // enable Google Search grounding (gemini transport only)
	minVerifier       float64       // decision-1 confidence gate for ACTIVE
	verifierLvl       float64       // agreement magnitude: |V-2| >= verifierLvl required
	verbose           bool

	mu      sync.Mutex
	g       *quotaSlim
	dataDir string
	meta    map[string]marketMeta // cached market metadata
	metaLk  sync.Mutex
}

type geminiOpts struct {
	apiKey            string
	openrouterKey     string
	researcherModel   string           // openrouter gemma model for the researcher role
	communicatorModel string           // openrouter gemma model for the communicator role
	orFreeBackup      bool             // fall back to the :free router on rate limits/drops
	fr                *freeModelRouter // shared free-model router (nil = single fallback)
	kclient           *Client
	pollEvery         time.Duration
	grounding         bool
	minVerifier       float64
	verifierLvl       float64 // agreement magnitude: |V-2| >= verifierLvl required (default 0.7)
	verbose           bool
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
		o.verifierLvl = 0.7
	}
	// Gemma 4 research stack via OpenRouter BYOK: researcher = Gemma 4 31B,
	// communicator = Gemma 4 26B, with the :free model router as the
	// rate-limit/connection-drop backup (alternating exponential backoff).
	if o.researcherModel == "" {
		o.researcherModel = orResearcherModelDefault
	}
	if o.communicatorModel == "" {
		o.communicatorModel = orCommunicatorModelDefault
	}
	r := &geminiResearcher{
		space:             space,
		kclient:           o.kclient,
		apiKey:            o.apiKey,
		researcherModel:   o.researcherModel,
		communicatorModel: o.communicatorModel,
		orFreeBackup:      o.orFreeBackup,
		fr:                o.fr,
		pollEvery:         o.pollEvery,
		grounding:         o.grounding,
		minVerifier:       o.minVerifier,
		verifierLvl:       o.verifierLvl,
		verbose:           o.verbose,
		g:                 newQuotaSlim(),
		dataDir:           kalshiDataDir(),
		meta:              map[string]marketMeta{},
	}
	// OpenRouter BYOK transport: all gemma calls (researcher + communicator)
	// go through openrouter.ai with the user's key; the :free router backs up
	// rate limits and dropped connections.
	if o.openrouterKey != "" {
		r.or = newOpenRouterClient(o.openrouterKey)
	}
	// Gemini transport is still needed for the Decision-1 verifier (a Gemini
	// API-only model not served by OpenRouter) and, when no OpenRouter key
	// exists, as the legacy in-house generation path.
	if o.apiKey != "" {
		client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
			APIKey:  o.apiKey,
			Backend: genai.BackendGeminiAPI,
		})
		if err != nil {
			return nil, fmt.Errorf("genai client: %w", err)
		}
		r.client = client
	}
	if r.or == nil && r.client == nil {
		return nil, fmt.Errorf("no research transport: set --openrouter-key or --gemini-key")
	}
	return r, nil
}

// Run is the research loop.
func (r *geminiResearcher) Run(ctx context.Context) {
	tk := time.NewTicker(r.pollEvery)
	defer tk.Stop()
	transport := "genai"
	if r.or != nil {
		transport = fmt.Sprintf("openrouter BYOK (%s researcher / %s communicator", r.researcherModel, r.communicatorModel)
		if r.orFreeBackup {
			transport += " + :free router backup"
		}
		transport += ")"
	}
	fmt.Printf("[GEMINI] primary research pipeline active (poll=%v, transport=%s, grounding=%v, minVerifier=%.2f)\n",
		r.pollEvery, transport, r.grounding, r.minVerifier)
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

	// Researchers (2x parallel reads from the primary researcher model,
	// Gemma 4 31B; routed via OpenRouter, :free router is the rate-limit
	// backup).
	resCh := make(chan researchResultLite, 2)
	modelIDs := []string{r.researcherModel, r.researcherModel}
	for _, m := range modelIDs {
		go func(m string) {
			res, _ := r.generate(ctx, m, researcherPrompt(ctxPrompt), false, false)
			resCh <- res
		}(m)
	}

	// Communicator (Gemma 4 26B, priority tier, optional grounding) waits for
	// the researcher pool then synthesizes a single probability.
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
	// 0=Strong NO, 2=Neutral, 4=Strong YES. The verifier must AGREE in
	// direction with the research read. Agreement threshold is calibrated to
	// real Decision-1 output (consistently 1-2.5 on thin sport markets): we
	// require |V - 2| >= 0.7 (YES needs V>=2.7, NO needs V<=1.3) not a perfect
	// 3.0+. The executor's size cap + fee math are the risk control, not a
	// veto at near-certainty.
	agreeMag := r.verifierLvl
	agrees := false
	if side == "yes" && vlv.Level >= (2+agreeMag) {
		agrees = true
	} else if side == "no" && vlv.Level <= (2-agreeMag) {
		agrees = true
	}

	// Strong opposition: verifier reliably points the other way. That is an
	// override, not just a weak read — mark PULL so standing bets get pulled.
	opposes := false
	if (side == "yes" && vlv.Level <= (2-agreeMag)) ||
		(side == "no" && vlv.Level >= (2+agreeMag)) {
		opposes = true
	}

	action := ActionNeutral
	switch {
	case verr != nil:
		// no verifier: research-only signal, never tradeable
		action = ActionNeutral
	case opposes && conf >= 0.55:
		// verifier contradicts the trade direction with conviction
		action = ActionPull
		if side == "yes" {
			side = "no"
		} else {
			side = "yes"
		}
	case agrees && conf >= r.minVerifier:
		// Research and verifier agree in direction with adequate confidence.
		action = ActionActive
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

// generate calls one generative model with optional grounding. When the
// OpenRouter BYOK transport is configured, the call goes there (primary
// model, :free router back up on rate limits/drops, alternating exponential
// backoff); otherwise it falls back to the in-house genai path.
func (r *geminiResearcher) generate(ctx context.Context, model, prompt string, priority, grounding bool) (researchResultLite, error) {
	if r.or != nil {
		free := ""
		if r.orFreeBackup {
			free = model + freeSuffix
		}
		text, used, err := r.or.chatWithRouter(ctx, model, free, r.fr, "", prompt, 220, false)
		if err != nil {
			return researchResultLite{model: model}, err
		}
		return researchResultLite{model: used, text: text}, nil
	}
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

// verify runs the verifier for one market. Preference order:
//  1. OpenRouter Decision-1 (google/gemini-decision-1 via /api/alpha/decisions,
//     BYOK) when an OpenRouter key is configured — one robust connection for
//     everything. No :free variant exists, so on hard failure:
//  2. gemma verifier (communicator model via OpenRouter, free-router backup)
//  3. direct Gemini Decisions REST (only when no OpenRouter key).
func (r *geminiResearcher) verify(ctx context.Context, ticker string, book BookSnapshot, prob float64) (verifyLite, error) {
	if r.or != nil {
		state := fmt.Sprintf("Market %s book yes_bid=%.3f yes_ask_implied=%.3f. Research probability=%.3f.",
			ticker, fOr0(book.YesBid), fOr0(book.YesAsk), prob)
		qs := map[string]orDecisionQuestion{
			"q1": {
				Type:         "score",
				Criteria:     []string{"Strong NO", "Weak NO", "Neutral", "Weak YES", "Strong YES"},
				Instructions: "Score how confident the market resolves YES. 0=NO certain, 4=YES certain.",
			},
		}
		// Primary: Gemini Decision-1 (BYOK). On a transient failure, run the
		// free decider pool (Perplexity Decider / LingDT) as the router.
		if lvl, conf, err := r.or.decide(ctx, state, qs); err == nil {
			return verifyLite{Level: lvl, Confidence: conf}, nil
		} else if r.verbose {
			fmt.Fprintf(os.Stderr, "[GEMINI-VERIFY] Decision-1 via OpenRouter unavailable (%v); free decider pool\n", err)
		}
		for _, dm := range freeDecisionPool {
			if lvl, conf, err := r.or.decideModel(ctx, dm, state, qs); err == nil {
				if r.verbose {
					fmt.Fprintf(os.Stderr, "[GEMINI-VERIFY] %s level=%.2f conf=%.2f\n", ticker, lvl, conf)
				}
				return verifyLite{Level: lvl, Confidence: conf}, nil
			}
		}
		return r.verifyViaOR(ctx, ticker, book, prob)
	}
	if r.apiKey == "" {
		return verifyLite{}, fmt.Errorf("no verifier transport: set --openrouter-key or --gemini-key")
	}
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

// verifyViaOR drives the 0..4 YES-certainty rubric with the communicator
// model (Gemma 4 26B) over the OpenRouter BYOK transport, using the same
// exponential-backoff/free-router alternation as the research calls. Used
// when no Gemini API key is configured.
func (r *geminiResearcher) verifyViaOR(ctx context.Context, ticker string, book BookSnapshot, prob float64) (verifyLite, error) {
	if !r.g.take("or-verifier", 10000) {
		return verifyLite{}, fmt.Errorf("verifier daily quota exhausted")
	}
	system := "You are an independent Kalshi market verifier. Reply with ONLY a JSON object: " +
		`{"level": <0..4>, "confidence": <0..1>}. ` +
		"level rubric: 0=NO certain, 1=Weak NO, 2=Neutral, 3=Weak YES, 4=YES certain. No prose."
	prompt := fmt.Sprintf("Market %s (ticker %s). Book: yes_bid=%.3f yes_ask_implied=%.3f. "+
		"Primary researcher probability of YES=%.3f. Score level 0..4 how confident the market resolves YES, and confidence 0..1 in that score.",
		ticker, ticker, fOr0(book.YesBid), fOr0(book.YesAsk), prob)
	free := ""
	if r.orFreeBackup {
		free = r.communicatorModel + freeSuffix
	}
	raw, used, err := r.or.chatWithRouter(ctx, r.communicatorModel, free, r.fr, system, prompt, 48, true)
	if err != nil {
		return verifyLite{}, err
	}
	obj, err := extractJSONObject(raw)
	if err != nil {
		return verifyLite{}, fmt.Errorf("verifier parse: %w (%s)", err, clipFirst(raw, 80))
	}
	var vr struct {
		Level      float64 `json:"level"`
		Confidence float64 `json:"confidence"`
	}
	if err := json.Unmarshal([]byte(obj), &vr); err != nil {
		return verifyLite{}, fmt.Errorf("verifier parse: %w (%s)", err, clipFirst(raw, 80))
	}
	if vr.Level < 0 || vr.Level > 4 {
		return verifyLite{}, fmt.Errorf("verifier level out of range: %v", vr.Level)
	}
	if r.verbose {
		fmt.Fprintf(os.Stderr, "[GEMINI-VERIFY] %s level=%.2f conf=%.2f via %s\n", ticker, vr.Level, vr.Confidence, used)
	}
	return verifyLite{Level: vr.Level, Confidence: vr.Confidence}, nil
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

// generateStructuredGrounding asks the communicator (Gemma 4 26B via
// OpenRouter BYOK, :free backup) for a strict JSON probability estimate with
// optional Google Search grounding. Exact extraction instead of prose
// parsing: the model must emit {probability, side, confidence}.
func (r *geminiResearcher) generateStructuredGrounding(ctx context.Context, prompt string, priority, grounding bool) (researchEstimate, error) {
	if r.or != nil {
		free := ""
		if r.orFreeBackup {
			free = r.communicatorModel + freeSuffix
		}
		system := "You are a strict structured-output model. Reply with ONLY a JSON object matching " +
			`{"probability": <0..1>, "side": "yes"|"no", "confidence": <0..1>, "note": "<one sentence>"}. ` +
			"No markdown, no prose outside the object."
		raw, used, err := r.or.chatWithRouter(ctx, r.communicatorModel, free, r.fr, system, prompt, 128, true)
		if err != nil {
			return researchEstimate{}, err
		}
		if r.verbose {
			fmt.Fprintf(os.Stderr, "[COMMUNICATOR] %s (%s)\n", clipFirst(raw, 200), used)
		}
		obj, err := extractJSONObject(raw)
		if err != nil {
			return researchEstimate{}, fmt.Errorf("structured parse: %w (%s)", err, clipFirst(raw, 80))
		}
		var est researchEstimate
		if err := json.Unmarshal([]byte(obj), &est); err != nil {
			return researchEstimate{}, fmt.Errorf("structured parse: %w (%s)", err, clipFirst(raw, 80))
		}
		if math.IsNaN(est.Probability) || est.Probability < 0 || est.Probability > 1 {
			return researchEstimate{}, fmt.Errorf("structured prob invalid: %v", est.Probability)
		}
		return est, nil
	}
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
			fmt.Fprintf(os.Stderr, "[COMMUNICATOR] %s\n", clipFirst(raw, 200))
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
