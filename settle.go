package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
)

// runBalance prints the Kalshi account balance and portfolio value.
func runBalance(baseURL, keyID, keyPath string) {
	client := newAuthedClient(baseURL, keyID, keyPath)
	if client == nil {
		return
	}
	bal, err := client.GetBalance()
	if err != nil {
		fmt.Fprintf(os.Stderr, "balance fetch failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Balance:        $%.2f\n", bal.BalanceDollars)
	fmt.Printf("Portfolio value: $%.2f\n", bal.PortfolioValue)
}

// runSettleLabel pulls /portfolio/settlements from Kalshi and stamps settled
// outcomes (YES=1, NO=0) into the vector store. Settlement results are the
// only trustworthy labels; this job should run periodically against the
// production API.
func runSettleLabel(baseURL, keyID, keyPath, storePath string) {
	client := newAuthedClient(baseURL, keyID, keyPath)
	if client == nil {
		return
	}

	type settlement struct {
		MarketTicker string  `json:"market_ticker"`
		Ticker       string  `json:"ticker"`
		Result       string  `json:"result"`
		Winner       string  `json:"winner"`
		Outcome      string  `json:"outcome"`
		Side         string  `json:"side"`
		Count        float64 `json:"count,string"`
	}

	store := NewMemoryVectorStore()
	if err := store.Load(storePath); err != nil {
		fmt.Fprintf(os.Stderr, "settle-label: load %s: %v\n", storePath, err)
		os.Exit(1)
	}

	seen := map[string]bool{}
	total, stamped := 0, 0
	cursor := ""

	for page := 0; page < 20; page++ {
		params := url.Values{}
		params.Set("limit", "200")
		if cursor != "" {
			params.Set("cursor", cursor)
		}
		body, err := client.authedGet("/portfolio/settlements", params)
		if err != nil {
			fmt.Fprintf(os.Stderr, "settle-label: fetch page %d: %v\n", page, err)
			os.Exit(1)
		}

		var resp struct {
			Settlements []settlement `json:"settlements"`
			Cursor      string       `json:"cursor"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			fmt.Fprintf(os.Stderr, "settle-label: parse page %d: %v\n", page, err)
			os.Exit(1)
		}

		for _, s := range resp.Settlements {
			total++
			ticker := s.MarketTicker
			if ticker == "" {
				ticker = s.Ticker
			}
			if ticker == "" || seen[ticker] {
				continue
			}
			winner := s.Result
			if winner == "" {
				winner = s.Winner
			}
			if winner == "" {
				winner = s.Outcome
			}
			if winner == "" {
				continue
			}
			var outcome float64
			switch winner {
			case "yes", "YES":
				outcome = 1.0
			case "no", "NO":
				outcome = 0.0
			default:
				continue
			}
			if n := store.Label(ticker, outcome); n > 0 {
				stamped++
				seen[ticker] = true
				fmt.Printf("settled %s -> %s (%d records labeled)\n", ticker, winner, n)
			}
		}

		if resp.Cursor == "" || len(resp.Settlements) == 0 {
			break
		}
		cursor = resp.Cursor
	}

	if err := store.Save(storePath); err != nil {
		fmt.Fprintf(os.Stderr, "settle-label: save: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Settlement labeling complete: %d entries seen, %d tickers stamped, %d records in store\n",
		total, stamped, store.Count())
}

func newAuthedClient(baseURL, keyID, keyPath string) *Client {
	cfg := Config{
		BaseURL:    baseURL,
		APIKeyID:   keyID,
		KeyPath:    keyPath,
		Workers:    4,
		TokenCost:  10,
		BucketCap:  600,
		RefillRate: 200,
	}
	client, err := NewClient(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "client init: %v\n", err)
		return nil
	}
	return client
}
