package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// dualAgentOpts carries dual-agent mode configuration from main.
type dualAgentOpts struct {
	baseURL         string
	keyID           string
	keyPath         string
	dryRun          bool
	duration        time.Duration
	spaceFile       string
	targetFile      string
	schemaTargets   string
	maxOrderSize    float64
	minEdge         float64
	maxDailyLoss    float64
	maxResting      int
	killAfterLosses int
	feeds           bool
	tui             bool
	vectorInfer     bool
	vectorStore     string
	vectorK         int
	vectorMinEdge   float64
	vectorIndex     string
	vectorCapacity  int
	vectorEFSearch  int
}

// defaultTargets returns a prototype target set spanning every verified free feed.
func defaultTargets() []TargetMarket {
	now := time.Now().UTC()
	return []TargetMarket{
		// True streaming crypto.
		{Ticker: "KXBTC1M-WS-T49000", Series: "KXBTC1M", Category: "crypto", Feed: FeedCoinbaseWS, FeedKey: "BTC", Strike: 49000, CloseTime: now.Add(15 * time.Minute)},
		{Ticker: "KXBTC1M-KRAKEN-T49000", Series: "KXBTC1M", Category: "crypto", Feed: FeedKrakenWS, FeedKey: "XBT/USD", Strike: 49000, CloseTime: now.Add(15 * time.Minute)},

		// Fast REST crypto.
		{Ticker: "KXBTC1M-CBREST-T50000", Series: "KXBTC1M", Category: "crypto", Feed: FeedCoinbaseREST, FeedKey: "BTC", Strike: 50000, CloseTime: now.Add(20 * time.Minute)},
		{Ticker: "KXETH-CBREST-T1500", Series: "KXETH", Category: "crypto", Feed: FeedCoinbaseREST, FeedKey: "ETH", Strike: 1500, CloseTime: now.Add(20 * time.Minute)},
		{Ticker: "KXBTC-KRAKENREST-T49000", Series: "KXBTC", Category: "crypto", Feed: FeedKrakenREST, FeedKey: "BTC", Strike: 49000, CloseTime: now.Add(20 * time.Minute)},
		{Ticker: "KXBTC-COINGECKO-T50000", Series: "KXBTC", Category: "crypto", Feed: FeedCoinGecko, FeedKey: "BTC", Strike: 50000, CloseTime: now.Add(20 * time.Minute)},

		// Weather.
		{Ticker: "KXWEATHER-OPENMETEO-NYC", Series: "KXWEATHER", Category: "weather", Feed: FeedOpenMeteo, FeedKey: "NYC", City: "New York", Lat: 40.71, Lon: -74.01, Strike: 50, CloseTime: now.Add(30 * time.Minute)},
		{Ticker: "KXWEATHER-METAR-KJFK", Series: "KXWEATHER", Category: "weather", Feed: FeedMETAR, FeedKey: "KJFK", Strike: 50, CloseTime: now.Add(30 * time.Minute)},
		{Ticker: "KXWEATHER-NWSALERTS-NY", Series: "KXWEATHER", Category: "weather", Feed: FeedNWSAlerts, FeedKey: "NY", Strike: 0, CloseTime: now.Add(30 * time.Minute)},

		// FX.
		{Ticker: "KXFX-EURUSD", Series: "KXFX", Category: "fx", Feed: FeedFrankfurter, FeedKey: "EUR", Strike: 0.92, CloseTime: now.Add(24 * time.Hour)},
		{Ticker: "KXFX-EURUSD-ALT", Series: "KXFX", Category: "fx", Feed: FeedExchangeRate, FeedKey: "EUR", Strike: 0.92, CloseTime: now.Add(24 * time.Hour)},

		// Bitcoin network fees.
		{Ticker: "KXFEES-MEMPOOL", Series: "KXFEES", Category: "fees", Feed: FeedMempool, FeedKey: "BTC", Strike: 3, CloseTime: now.Add(time.Hour)},
		{Ticker: "KXFEES-BLOCKSTREAM", Series: "KXFEES", Category: "fees", Feed: FeedBlockstream, FeedKey: "BTC", Strike: 3, CloseTime: now.Add(time.Hour)},

		// Events / macro / sports.
		{Ticker: "KXQUAKE-GLOBAL", Series: "KXQUAKE", Category: "quake", Feed: FeedUSGS, FeedKey: "GLOBAL", Strike: 4.5, CloseTime: now.Add(time.Hour)},
		{Ticker: "KXSPORTS-NBA", Series: "KXSPORTS", Category: "sports", Feed: FeedESPN, FeedKey: "GLOBAL", Strike: 0, CloseTime: now.Add(3 * time.Hour)},
		{Ticker: "KXECON-CPI-FRED", Series: "KXECON", Category: "econ", Feed: FeedFRED, FeedKey: "CPIAUCSL", Strike: 337, CloseTime: now.Add(24 * time.Hour)},
		{Ticker: "KXECON-CPI-BLS", Series: "KXECON", Category: "econ", Feed: FeedBLS, FeedKey: "CUUR0000SA0", Strike: 337, CloseTime: now.Add(24 * time.Hour)},
	}
}

// loadTargets reads target markets from a JSON file if provided, or from a
// schema output file (GUARANTEED + TIGHT entries become tradeable targets).
func loadTargets(path string, schemaPath string) ([]TargetMarket, error) {
	if schemaPath != "" {
		return targetsFromSchema(schemaPath)
	}
	if path == "" {
		return defaultTargets(), nil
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

// runDualAgentMode wires the Research Agent and Execution Agent together through AgentSpace.
func runDualAgentMode(o dualAgentOpts) {
	// fmt.Println(...)

	space := NewAgentSpace(o.spaceFile)

	// Build a real client for signed reads/writes. In dry-run the executor won't send orders,
	// but research still uses live public data sources directly.
	var client *Client
	cfg := Config{
		BaseURL:    o.baseURL,
		APIKeyID:   o.keyID,
		KeyPath:    o.keyPath,
		Workers:    4,
		TokenCost:  10,
		BucketCap:  600,
		RefillRate: 200,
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
	// Verified live-feed targets (crypto spot, weather, FX) ride alongside
	// schema-derived markets so research has real external data, not just books.
	if o.feeds {
		targets = append(targets, defaultTargets()...)
	}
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
	// fmt.Printf(...)

	ctx, cancel := context.WithTimeout(context.Background(), o.duration)
	defer cancel()

	// Seed the shared space synchronously so the executor has data at t=0.
	feedHub.PollAllOnce()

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
		tui = NewTUI(space, store, true)
		if tui.enabled {
			go tui.Pump()
			go tui.RenderLoop(500 * time.Millisecond)
			// fmt.Println(...)
		}
	}

	// All agents run concurrently, communicating only through the shared AgentSpace.
	go researcher.Run(ctx)
	go feedHub.Run(ctx)
	go executor.Run(ctx)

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
