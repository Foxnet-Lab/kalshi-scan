package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TargetMarket defines a market tracked for live research.
type TargetMarket struct {
	Ticker     string
	Series     string
	Category   string // "crypto", "weather", "deterministic", "fx", "quake", "metar", "alerts", "sports", "econ", "fees"
	Strike     float64
	TargetDate string
	CloseTime  time.Time
	City       string  // for weather
	Lat        float64 // for weather
	Lon        float64 // for weather
	Rules      string
	Feed       string // feed ID to drive this market (see feeds.go); empty = legacy category evaluator
	FeedKey    string // feed key, e.g. "BTC", "KJFK", "CPI", "NY"

	// ResearchOnly marks prototype feed targets whose tickers are not verified
	// to exist on the production exchange. Research publishes signals for them;
	// the executor refuses to trade them. Never set this false unless the
	// ticker has been confirmed real on the production API.
	ResearchOnly bool
}

// ResearchAgent constantly monitors live real-world inputs and publishes heightened odds.
type ResearchAgent struct {
	mu           sync.Mutex
	space        *AgentSpace
	client       *Client
	httpClient   *http.Client
	targets      []TargetMarket
	pollInterval time.Duration
	prevObserved map[string]float64
	vols         *VolEstimator
}

// NewResearchAgent initializes the live research engine.
func NewResearchAgent(space *AgentSpace, client *Client, pollInterval time.Duration) *ResearchAgent {
	if pollInterval <= 0 {
		pollInterval = 3 * time.Second
	}
	return &ResearchAgent{
		space:        space,
		client:       client,
		httpClient:   &http.Client{Timeout: 8 * time.Second},
		targets:      make([]TargetMarket, 0),
		pollInterval: pollInterval,
		prevObserved: make(map[string]float64),
		vols:         NewVolEstimator(),
	}
}

// AddTarget registers a market to be actively researched. Safe to call while
// the research loop is running (progressive schema sync calls this).
func (ra *ResearchAgent) AddTarget(tm TargetMarket) {
	ra.mu.Lock()
	defer ra.mu.Unlock()
	for _, t := range ra.targets {
		if t.Ticker == tm.Ticker {
			return
		}
	}
	ra.targets = append(ra.targets, tm)
}

// Run starts the continuous research loop.
func (ra *ResearchAgent) Run(ctx context.Context) {
	ticker := time.NewTicker(ra.pollInterval)
	defer ticker.Stop()

	// Initial sweep immediately
	ra.ResearchAll()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ra.ResearchAll()
		}
	}
}

// ResearchAll iterates through registered targets and updates AgentSpace.
func (ra *ResearchAgent) ResearchAll() {
	ra.mu.Lock()
	targets := make([]TargetMarket, len(ra.targets))
	copy(targets, ra.targets)
	ra.mu.Unlock()

	for _, target := range targets {
		// Feed-driven targets are owned by the FeedHub, not the legacy evaluators.
		if target.Feed != "" {
			continue
		}
		var sig *EnrichedSignal
		var err error

		switch target.Category {
		case "crypto":
			sig, err = ra.researchCrypto(target)
		case "weather":
			sig, err = ra.researchWeather(target)
		case "deterministic":
			sig, err = ra.researchDeterministic(target)
		case "book":
			sig, err = ra.researchBookOnly(target)
		default:
			continue
		}

		if err != nil {
			// Book-only targets without a key are intentionally read-only/no-client.
			// Do not spam the terminal every research tick; this is normal in --dry-run.
			continue
		}
		if sig == nil {
			continue
		}

		// Check if previously observed value changed drastically, triggering a PULL
		if prev, ok := ra.prevObserved[target.Ticker]; ok {
			// If crypto dropped below strike after being above, pull open bets!
			if target.Category == "crypto" && prev >= target.Strike && sig.ObservedValue < target.Strike {
				ra.space.PullSignal(target.Ticker, fmt.Sprintf("BTC spot dropped from $%.2f below strike $%.2f", prev, target.Strike))
				ra.prevObserved[target.Ticker] = sig.ObservedValue
				continue
			}
		}
		ra.prevObserved[target.Ticker] = sig.ObservedValue

		// Publish fresh enriched odds
		ra.space.PublishSignal(*sig)
	}
	_ = ra.space.SaveToFile()
}

// ---------- Live Evaluators ----------

// researchCrypto pulls live BTC spot price from Coinbase and computes heightened odds.
func (ra *ResearchAgent) researchCrypto(target TargetMarket) (*EnrichedSignal, error) {
	// Query live Coinbase API
	resp, err := ra.httpClient.Get("https://api.coinbase.com/v2/prices/BTC-USD/spot")
	if err != nil {
		return nil, fmt.Errorf("coinbase api: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var cbResp struct {
		Data struct {
			Amount string `json:"amount"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &cbResp); err != nil {
		return nil, fmt.Errorf("json decode: %w", err)
	}

	spot, err := strconv.ParseFloat(cbResp.Data.Amount, 64)
	if err != nil {
		return nil, fmt.Errorf("parse spot: %w", err)
	}

	// Calculate remaining time to close
	now := time.Now().UTC()
	timeRemaining := target.CloseTime.Sub(now)
	if timeRemaining <= 0 {
		return &EnrichedSignal{
			Ticker:    target.Ticker,
			Action:    ActionExpired,
			Rationale: "Market closed",
		}, nil
	}

	// Calculate probability using EWMA-vol barrier-hit model:
	// these are "will the HIGH exceed strike" markets -> reflection principle,
	// NOT terminal-value N(d). Vol comes from the shared estimator seeded with
	// BTC-typical init and refined by live ticks when available.
	hoursRemaining := timeRemaining.Hours()
	if hoursRemaining < 0.02 {
		hoursRemaining = 0.02
	}
	volPerHour := math.Sqrt(defaultInitVar("BTC")) // 1.2%/hr seed
	if ra.vols != nil {
		if v, _ := ra.vols.Observe("legacy/"+target.Ticker, spot, now); v > 0 {
			volPerHour = v
		}
	}

	probYes := ProbMaxAbove(spot, target.Strike, hoursRemaining, volPerHour)

	targetSide := "yes"
	action := ActionActive
	if probYes < 0.40 {
		targetSide = "no"
	}
	if probYes >= 0.45 && probYes <= 0.55 {
		action = ActionNeutral
	}

	rationale := fmt.Sprintf("Live BTC Spot=$%.2f vs Strike=$%.2f (Remaining=%.1fm, Delta=%+.1f, vol/hr=%.2f%% barrier-model)",
		spot, target.Strike, timeRemaining.Minutes(), spot-target.Strike, volPerHour*100)

	return &EnrichedSignal{
		Ticker:        target.Ticker,
		Series:        target.Series,
		Category:      "crypto",
		TrueProbYES:   math.Round(probYes*1000) / 1000,
		TrueProbNO:    math.Round((1.0-probYes)*1000) / 1000,
		Confidence:    0.92,
		TargetSide:    targetSide,
		FairPriceYES:  math.Round(probYes*100) / 100,
		FairPriceNO:   math.Round((1.0-probYes)*100) / 100,
		MinEdge:       0.04, // 4 cents edge hurdle
		MaxBuyPrice:   math.Round((probYes-0.04)*100) / 100,
		Action:        action,
		Source:        "coinbase-live-spot",
		ObservedValue: spot,
		StrikeValue:   target.Strike,
		Rationale:     rationale,
		ExpiresAt:     target.CloseTime,
	}, nil
}

// researchWeather pulls live temperature from Open-Meteo and computes probability.
func (ra *ResearchAgent) researchWeather(target TargetMarket) (*EnrichedSignal, error) {
	url := fmt.Sprintf("https://api.open-meteo.com/v1/forecast?latitude=%.2f&longitude=%.2f&current_weather=true&temperature_unit=fahrenheit",
		target.Lat, target.Lon)

	resp, err := ra.httpClient.Get(url)
	if err != nil {
		return nil, fmt.Errorf("open-meteo api: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var wResp struct {
		CurrentWeather struct {
			Temperature float64 `json:"temperature"`
		} `json:"current_weather"`
	}
	if err := json.Unmarshal(body, &wResp); err != nil {
		return nil, fmt.Errorf("json parse: %w", err)
	}

	observedTemp := wResp.CurrentWeather.Temperature
	now := time.Now().UTC()

	// Diurnal-bridge model with time weighting (replaces hand-tuned ladder):
	// P(daily high >= strike) given current temp and hours remaining.
	hoursRemaining := target.CloseTime.Sub(now).Hours()
	probYes := ProbWeatherHighAbove(observedTemp, target.Strike, hoursRemaining, 0)

	targetSide := "yes"
	action := ActionActive
	if probYes < 0.35 {
		targetSide = "no"
	}

	diff := observedTemp - target.Strike
	rationale := fmt.Sprintf("Observed %s Temp=%.1f°F vs Strike=%.1f°F (Diff=%+.1f°F, %.1fh left, diurnal-model P=%.2f)",
		target.City, observedTemp, target.Strike, diff, hoursRemaining, probYes)

	return &EnrichedSignal{
		Ticker:        target.Ticker,
		Series:        target.Series,
		Category:      "weather",
		TrueProbYES:   probYes,
		TrueProbNO:    1.0 - probYes,
		Confidence:    0.88,
		TargetSide:    targetSide,
		FairPriceYES:  probYes,
		FairPriceNO:   1.0 - probYes,
		MinEdge:       0.05,
		MaxBuyPrice:   probYes - 0.05,
		Action:        action,
		Source:        "open-meteo-weather",
		ObservedValue: observedTemp,
		StrikeValue:   target.Strike,
		Rationale:     rationale,
		ExpiresAt:     target.CloseTime,
	}, nil
}

// researchBookOnly handles markets with no external feed: pull the live book,
// derive fair probability from the mid, and report the book's own stats.
// This is the honest baseline for TIGHT markets — the model learns nothing
// external yet, so it refuses to claim an edge better than the book itself.
func (ra *ResearchAgent) researchBookOnly(target TargetMarket) (*EnrichedSignal, error) {
	if ra.client == nil {
		return nil, fmt.Errorf("no client for book research")
	}
	body, err := ra.client.authedGet("/markets/"+target.Ticker, nil)
	if err != nil {
		return nil, err
	}
	var mr struct {
		Market struct {
			YesBidDollars *string `json:"yes_bid_dollars"`
			YesAskDollars *string `json:"yes_ask_dollars"`
			Status        string  `json:"status"`
			CloseTime     string  `json:"close_time"`
		} `json:"market"`
	}
	if err := json.Unmarshal(body, &mr); err != nil {
		return nil, err
	}
	m := mr.Market
	if m.Status != "active" {
		return &EnrichedSignal{
			Ticker: target.Ticker, Series: target.Series, Category: "book",
			Action: ActionExpired, Source: "book",
			Rationale: "Market not active: " + m.Status,
		}, nil
	}

	var mid float64 = 0.5
	fair := mid
	if m.YesBidDollars != nil && m.YesAskDollars != nil {
		yb, e1 := strconv.ParseFloat(*m.YesBidDollars, 64)
		ya, e2 := strconv.ParseFloat(*m.YesAskDollars, 64)
		if e1 == nil && e2 == nil && ya > 0 {
			mid = (yb + ya) / 2
			fair = mid // book mid IS the fair estimate absent external info
		}
	}

	// With no external edge source, action is neutral unless book is crossed/degenerate.
	targetSide := "yes"
	if mid < 0.5 {
		targetSide = "no"
	}
	action := ActionNeutral

	return &EnrichedSignal{
		Ticker:        target.Ticker,
		Series:        target.Series,
		Category:      "book",
		TrueProbYES:   math.Round(fair*1000) / 1000,
		TrueProbNO:    math.Round((1.0-fair)*1000) / 1000,
		Confidence:    0.5, // honest: we have no independent information
		TargetSide:    targetSide,
		FairPriceYES:  math.Round(fair*100) / 100,
		FairPriceNO:   math.Round((1.0-fair)*100) / 100,
		MinEdge:       0.50, // refuse to trade without external info
		MaxBuyPrice:   math.Round((fair)*100) / 100,
		Action:        action,
		Source:        "book-mid",
		ObservedValue: mid,
		StrikeValue:   target.Strike,
		Rationale:     fmt.Sprintf("book-mid=%.3f (no external feed; refusing to claim edge)", mid),
		ExpiresAt:     target.CloseTime,
	}, nil
}

// researchDeterministic evaluates deterministic arithmetic fixtures (1+1=2).
func (ra *ResearchAgent) researchDeterministic(target TargetMarket) (*EnrichedSignal, error) {
	det, winner := parseDeterministic(target.Rules)
	if !det {
		return nil, nil
	}

	probYes := 0.0
	targetSide := "no"
	if strings.ToLower(winner) == "yes" {
		probYes = 1.0
		targetSide = "yes"
	}

	return &EnrichedSignal{
		Ticker:        target.Ticker,
		Series:        target.Series,
		Category:      "deterministic",
		TrueProbYES:   probYes,
		TrueProbNO:    1.0 - probYes,
		Confidence:    1.0,
		TargetSide:    targetSide,
		FairPriceYES:  probYes,
		FairPriceNO:   1.0 - probYes,
		MinEdge:       0.02,
		MaxBuyPrice:   0.95, // guaranteed outcome: any ask < 0.95 is +5c or better on $1 payout
		Action:        ActionActive,
		Source:        "arithmetic-rule-solver",
		ObservedValue: 1.0,
		StrikeValue:   1.0,
		Rationale:     fmt.Sprintf("Deterministic rule confirmed: %s", target.Rules),
		ExpiresAt:     target.CloseTime,
	}, nil
}

// normalCDF approximation (Abramowitz and Stegun)
func normalCDF(x float64) float64 {
	return 0.5 * (1.0 + math.Erf(x/math.Sqrt2))
}
