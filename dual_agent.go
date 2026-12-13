package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// dualAgentOpts carries dual-agent mode configuration from main.
type dualAgentOpts struct {
	baseURL           string
	keyID             string
	keyPath           string
	dryRun            bool
	duration          time.Duration
	spaceFile         string
	targetFile        string
	schemaTargets     string
	maxOrderSize      float64
	minEdge           float64
	maxDailyLoss      float64
	maxResting        int
	killAfterLosses   int
	geminiKey         string
	geminiPoll        time.Duration
	geminiGrounding   bool
	geminiVerbose     bool
	geminiVerLvl      float64
	openrouterKey     string
	orResearcher      string
	orCommunicator    string
	orFreeBackup      bool
	maxContractsPer   float64
	posCapScale       float64
	underwriterOn     bool
	settleAlarmEvery  time.Duration
	deepResearcherOff bool
	wsBooks           bool
	tui               bool
	tuiTick           time.Duration
	vectorInfer       bool
	vectorStore       string
	vectorK           int
	vectorMinEdge     float64
	vectorIndex       string
	vectorCapacity    int
	vectorEFSearch    int
}

// loadTargets reads target markets from a JSON file if provided, or from a
// schema output file (GUARANTEED + TIGHT entries become tradeable targets).
// Production runs are schema-driven or file-driven only; there is no
// built-in prototype ticker list.
func loadTargets(path string, schemaPath string) ([]TargetMarket, error) {
	if schemaPath != "" {
		return targetsFromSchema(schemaPath)
	}
	if path == "" {
		// No sources configured: nothing to research. The caller surfaces this.
		return []TargetMarket{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var targets []TargetMarket
	if err := json.Unmarshal(data, &targets); err != nil {
		return nil, err
	}
	return targets, nil
}

// targetsFromSchema converts probability-schema entries into research targets.
// GUARANTEED entries become deterministic targets; TIGHT entries become
// category-tagged targets with strikes derived from their current mid.
func targetsFromSchema(schemaPath string) ([]TargetMarket, error) {
	data, err := os.ReadFile(schemaPath)
	if err != nil {
		return nil, err
	}
	var schema struct {
		Shortlist []ProbabilitySchema `json:"shortlist"`
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		return nil, fmt.Errorf("parse schema: %w", err)
	}

	var targets []TargetMarket
	now := time.Now().UTC()
	for _, s := range schema.Shortlist {
		closeTime := now.Add(2 * time.Hour) // fallback only when schema has no real close time
		if s.CloseTime != "" {
			if parsed, err := time.Parse(time.RFC3339, s.CloseTime); err == nil {
				closeTime = parsed.UTC()
			}
		}
		tm := TargetMarket{
			Ticker:    s.Ticker,
			Series:    s.Series,
			CloseTime: closeTime,
		}
		switch s.SchemaClass {
		case "GUARANTEED":
			tm.Category = "deterministic"
			tm.Rules = s.RuleExcerpt
			targets = append(targets, tm)
		case "TIGHT":
			// no free external feed exists for arbitrary Kalshi markets; the book IS the
			// data source. These go to the researcher as category "book" (see AgentSpace).
			tm.Category = "book"
			if s.MidProb != nil {
				tm.Strike = *s.MidProb
			}
			targets = append(targets, tm)
		}
	}
	return targets, nil
}

// ledgerPoller refreshes the account balance + portfolio value into the shared
// space every interval so the TUI shows a live bank ledger. Degrades to a
// no-op if the client is unavailable.
func ledgerPoller(ctx context.Context, space *AgentSpace, client *Client, interval time.Duration) {
	if client == nil {
		return
	}
	tk := time.NewTicker(interval)
	defer tk.Stop()
	refresh := func() {
		// Poll the exchange's own position accounting so the ledger separates
		// honest equity P/L from unrealized marks and fees (the cash balance
		// alone mislabels buying contracts as a loss).
		bal, pos, err := client.GetPortfolio()
		if err != nil {
			return
		}
		open := len(space.GetActiveOrders())
		space.UpdateLedgerFull(bal.BalanceDollars, bal.PortfolioValue, open, pos)
	}
	refresh()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			refresh()
		}
	}
}

// wsURLForBase converts an HTTPS trade API base into the WS endpoint.
// Base "https://api.elections.kalshi.com/trade-api/v2" ->
// "wss://api.elections.kalshi.com/trade-api/ws/v2".
func wsURLForBase(base string) string {
	u := strings.TrimSuffix(base, "/")
	if strings.HasSuffix(u, "/v2") {
		u = u[:len(u)-3] // drop "/v2"
	}
	if !strings.Contains(u, "/ws") {
		u += "/ws"
	}
	u += "/v2"
	u = strings.Replace(u, "https://", "wss://", 1)
	u = strings.Replace(u, "http://", "ws://", 1)
	return u
}

// tickerList returns the distinct target tickers configured for this run
// (schema-driven and/or explicit ticker file).
func (o dualAgentOpts) tickerList() []string {
	seen := map[string]bool{}
	var out []string
	if o.schemaTargets != "" {
		if ts, err := targetsFromSchema(o.schemaTargets); err == nil {
			for _, t := range ts {
				if !seen[t.Ticker] {
					seen[t.Ticker] = true
					out = append(out, t.Ticker)
				}
			}
		}
	}
	if o.targetFile != "" {
		if ts, err := loadTargets(o.targetFile, ""); err == nil {
			for _, t := range ts {
				if !seen[t.Ticker] {
					seen[t.Ticker] = true
					out = append(out, t.Ticker)
				}
			}
		}
	}
	return out
}

// proxySchemaReload polls the schema file the sweep is progressively rewriting
// and adds newly surfaced tickers to the researcher and the WS book stream.
// Graceful: never removed a target, only added.
func proxySchemaReload(ctx context.Context, schemaPath string, seeded []TargetMarket, researcher *ResearchAgent, wsHub *WSBookHub) {
	seen := map[string]bool{}
	for _, t := range seeded {
		seen[t.Ticker] = true
	}
	tk := time.NewTicker(15 * time.Second)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
		if _, err := os.Stat(schemaPath); err != nil {
			continue
		}
		ts, err := targetsFromSchema(schemaPath)
		if err != nil || len(ts) == 0 {
			continue
		}
		// Keep the WS stream fed with the full current set (SetTickers is a
		// replace, so removals are respected too). Researched targets stay in
		// the researcher; the stream mirrors the live schema.
		var all []string
		var fresh []string
		for _, t := range ts {
			if t.Ticker == "" {
				continue
			}
			all = append(all, t.Ticker)
			if !seen[t.Ticker] {
				seen[t.Ticker] = true
				researcher.AddTarget(t)
				fresh = append(fresh, t.Ticker)
			}
		}
		if len(all) > 0 && wsHub != nil {
			wsHub.SetTickers(all)
		}
		if len(fresh) > 0 {
			fmt.Fprintf(os.Stderr, "[SCHEMA-RELOAD] +%d new targets from progressive sync (stream=%d)\n", len(fresh), len(all))
		}
	}
}

// runDualAgentMode wires the Research Agent and Execution Agent together through AgentSpace.
func runDualAgentMode(o dualAgentOpts) {
	// fmt.Println(...)

	space := NewAgentSpace(o.spaceFile)

	// Build a real client for signed reads/writes. In dry-run the executor won't send orders,
	// but research still uses live public data sources directly.
	var client *Client
	cfg := Config{
		BaseURL:   o.baseURL,
		APIKeyID:  o.keyID,
		KeyPath:   o.keyPath,
		Workers:   4,
		TokenCost: 10,
		// Basic-tier read budget is 200 tokens/s = 20 req/s total on the key.
		// Engine takes ~12 req/s, the background sweeper ~8 req/s (480 rpm),
		// so the combined plan fits the real limit instead of 429-ing.
		BucketCap:  360,
		RefillRate: 120,
	}
	if c, err := NewClient(cfg); err == nil {
		client = c
	} else {
		fmt.Fprintf(os.Stderr, "client init warning (continuing in read-only/mock): %v\n", err)
	}

	targets, err := loadTargets(o.targetFile, o.schemaTargets)
	if err != nil {
		fmt.Fprintln(os.Stderr, "load targets:", err)
		os.Exit(1)
	}
	if len(targets) == 0 && o.targetFile != "" && o.schemaTargets == "" {
		fmt.Fprintln(os.Stderr, "no research targets configured: pass --targets-from-schema or --tickers")
		os.Exit(1)
	}
	if len(targets) == 0 {
		fmt.Fprintln(os.Stderr, "schema target file currently empty (progressive sync in flight); waiting for first streaming flush")
	}
	currentSchemaTargets = o.schemaTargets
	sp := space
	currentSpace = func() *AgentSpace { return sp }
	// Production rule: every schema/file target must be verified against the
	// exchange before the executor will trade it; prototype tickers never ship
	// in the binary.
	// fmt.Printf(...)

	executor := NewExecutionAgent(space, client, o.dryRun)
	if o.maxOrderSize > 0 {
		executor.maxOrderSize = o.maxOrderSize
	}
	if o.minEdge > 0 {
		executor.minEdge = o.minEdge
	}
	if o.maxDailyLoss > 0 {
		executor.maxDailyLoss = o.maxDailyLoss
	}
	if o.maxResting > 0 {
		executor.maxRestingOrders = o.maxResting
	}
	if o.killAfterLosses > 0 {
		executor.killAfterLosses = o.killAfterLosses
	}
	// Per-market concentration cap + operator scale override.
	executor.SetPositionCap(o.maxContractsPer, o.posCapScale)
	// Bookie/underwriter agent: free model router first, paid BYOK fallback.
	// It can only tighten below the static cap.
	if o.underwriterOn && o.openrouterKey != "" {
		uw := NewUnderwriterAgent(
			newOpenRouterClient(o.openrouterKey),
			orCommunicatorModelDefault+freeSuffix,
			orCommunicatorModelDefault,
			o.geminiVerbose,
		)
		executor.SetUnderwriter(uw)
		fmt.Fprintln(os.Stderr, "[UNDERWRITER] bookie agent attached (free router primary, paid BYOK fallback)")
	} else if o.underwriterOn {
		fmt.Fprintln(os.Stderr, "[UNDERWRITER] --underwriter requires --openrouter-key; using static caps only")
	}
	// Settlement alarm: poll /portfolio/settlements on an interval and log any
	// ticker we hold that resolves, so live outcomes are never missed.
	if o.settleAlarmEvery > 0 {
		go settleAlarmLoop(space, client, o.settleAlarmEvery)
	}

	researcher := NewResearchAgent(space, client, 2*time.Second)
	feedHub := NewFeedHub(space)
	feedCount := 0
	for _, t := range targets {
		if t.Feed != "" {
			feedHub.AddTarget(t)
			feedCount++
		} else {
			researcher.AddTarget(t)
		}
	}
	// Primary pipeline: when a Gemini API key or an OpenRouter BYOK key is
	// provided the Gemini researcher replaces the legacy researcher for
	// book/tight markets and publishes verified signals into the same
	// AgentSpace the executor reads. Researcher = Gemma 4 31B, communicator =
	// Gemma 4 26B, both routed through OpenRouter (free :free router backup).
	var geminiRes *geminiResearcher
	if o.geminiKey != "" || o.openrouterKey != "" {
		geminiRes, err = newGeminiResearcher(space, geminiOpts{
			apiKey:            o.geminiKey,
			openrouterKey:     o.openrouterKey,
			researcherModel:   o.orResearcher,
			communicatorModel: o.orCommunicator,
			orFreeBackup:      o.orFreeBackup,
			fr:                NewFreeModelRouter(), // routes across ALL free models on rate limits
			kclient:           client,
			pollEvery:         o.geminiPoll,
			grounding:         o.geminiGrounding,
			minVerifier:       0.45,
			verifierLvl:       o.geminiVerLvl,
			verbose:           o.geminiVerbose,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "gemini researcher init failed, falling back to legacy:", err)
			geminiRes = nil
		}
	}
	// fmt.Printf(...)

	var ctx context.Context
	var cancel context.CancelFunc
	if o.duration <= 0 {
		// duration 0 = run forever (no teardown/restart).
		ctx, cancel = context.WithCancel(context.Background())
		fmt.Fprintln(os.Stderr, "agent duration 0: running until terminated")
	} else {
		ctx, cancel = context.WithTimeout(context.Background(), o.duration)
	}
	defer cancel()

	// Seed the shared space synchronously so the executor has data at t=0.
	feedHub.PollAllOnce()

	// Real-time orderbooks over WS: the executor reads live books from the
	// shared space instead of REST-polling each ticker every second.
	var wsHub *WSBookHub
	if o.wsBooks && o.keyID != "" {
		wsURL := wsURLForBase(o.baseURL)
		wsHub = NewWSBookHub(space, WsConfig{
			WSURL:      wsURL,
			APIKeyID:   o.keyID,
			KeyPath:    o.keyPath,
			Tickers:    o.tickerList(),
			Channels:   []string{"orderbook_delta"},
			Interval:   0,
			StatsEvery: 30 * time.Second,
		})
		// Seed the buffered stream with the current target set so books flow
		// at t=0; the schema reloader keeps it growing as the sweep lands.
		if list := o.tickerList(); len(list) > 0 {
			wsHub.SetTickers(list)
		}
		go wsHub.Run(ctx)
		fmt.Printf("[WS-BOOKS] live orderbook stream enabled, seed=%d markets via %s (buffered)\n",
			wsHub.TickerCount(), wsURL)
	}

	// Progressive schema sync: while the schema sweep walks the board, new
	// tradeable targets land in schema.json incrementally. Poll it and add
	// fresh targets to the researcher / WS stream without a restart.
	if o.schemaTargets != "" {
		go proxySchemaReload(ctx, o.schemaTargets, targets, researcher, wsHub)
	}

	// Durable space: persist orders/signals/ledger every 15s so a restart
	// resumes the dashboard (counters, resting orders) instead of resetting.
	go func() {
		tk := time.NewTicker(15 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				if err := space.SaveToFile(); err != nil {
					fmt.Fprintln(os.Stderr, "space autosave:", err)
				}
			}
		}
	}()

	// The executor reads books from the buffered WS stream first.
	executor.wsHub = wsHub

	// Optional live dashboard. Renders at the bottom of the terminal without
	// touching the log stream; silently disabled on non-TTY or --tui=false.
	var tui *TUI
	var store VectorStore
	if o.vectorStore != "" {
		ms := NewMemoryVectorStore()
		_ = ms.Load(o.vectorStore)
		store = ms
	}
	if o.tui {
		// Capture each agent's stderr into the TUI's live-output page BEFORE
		// agents start logging. Only when the TUI is enabled — otherwise the
		// engine keeps plain stderr (critical when running headless/systemd).
		installAgentTee()
		tui = NewTUI(space, store, true)
		if tui.enabled {
			tick := o.tuiTick
			if tick <= 0 {
				tick = 500 * time.Millisecond
			}
			go tui.Pump()
			go tui.RenderLoop(tick)
			// fmt.Println(...)
		}
	}

	// All agents run concurrently, communicating only through the shared AgentSpace.
	if geminiRes != nil {
		go geminiRes.Run(ctx)
	} else {
		go researcher.Run(ctx)
	}
	go feedHub.Run(ctx)
	go executor.Run(ctx)

	// Live bank ledger: refresh account balance + portfolio every 15s (the 1s
	// TUI heartbeat renders the cached snapshot). Frequent polling trips the API
	// rate limit; the balance only moves on fills/settlements.
	go ledgerPoller(ctx, space, client, 15*time.Second)

	// Deep researcher: injects external domain context (sports injuries,
	// scores, weather, FX, race headlines) for every active book series into
	// the shared space, where the Gemini researcher's prompt builder consumes
	// it. Runs continuously, cached + rate-limited.
	if !o.deepResearcherOff {
		go NewDeepResearcher(space).Run(ctx)
		fmt.Fprintln(os.Stderr, "[DEEP-RESEARCH] external context injector active (injuries/scores/weather/races per series)")
	}

	if o.vectorInfer {
		var store VectorStore
		indexKind := o.vectorIndex
		if indexKind == "" {
			indexKind = "hnsw"
		}
		if indexKind == "hnsw" {
			hs, e := NewHnswVectorStore(o.vectorCapacity, 16, 200, o.vectorEFSearch)
			if e != nil {
				fmt.Fprintln(os.Stderr, "hnsw init failed, falling back to exact:", e)
				store = NewMemoryVectorStore()
			} else {
				store = hs
				defer hs.Close()
			}
		} else {
			store = NewMemoryVectorStore()
		}
		inference := NewInferenceAgent(space, store, InferenceOpts{
			K:                   o.vectorK,
			MinEdge:             o.vectorMinEdge,
			MinLabeledNeighbors: 10,
			Interval:            2 * time.Second,
			StorePath:           o.vectorStore,
		})
		// fmt.Printf(...)
		go inference.Run(ctx)
		defer func() {
			brier, n := BrierScore(store)
			if o.vectorStore != "" {
				if e := store.Save(o.vectorStore); e != nil {
					fmt.Fprintln(os.Stderr, "vector store save:", e)
				}
			}
			fmt.Printf("Walk-forward Brier: %.4f over %d held-out samples; %d vectors persisted\n", brier, n, store.Count())
		}()
	}

	// fmt.Printf(...)

	<-ctx.Done()
	cancel()

	// Stop the dashboard before the final flush so the summary prints clean.
	if tui != nil {
		tui.Close()
	}

	// Final flush of shared state.
	if err := space.SaveToFile(); err != nil {
		fmt.Fprintln(os.Stderr, "space save:", err)
	}

	fmt.Println("\n=== FINAL AGENT SPACE SNAPSHOT ===")
	snap := space.Snapshot()
	out, _ := json.MarshalIndent(snap, "", "  ")
	fmt.Println(string(out))
	fmt.Println("\nDual-agent prototype complete.")
}
