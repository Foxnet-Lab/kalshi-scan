package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// ---------- scanner bridge: verify live agent-space signals ----------
//
// Reads the kalshi-scanner agent space (~/.kalshi/data/agent_space.json),
// takes the ACTIVE tradeable signals, and runs Gemini Decision 1 over each to
// produce an independent probabilistic confirmation. Output is written to the
// data dir as gemini_verdicts.json and printed table-style.

type verdict struct {
	Ticker     string  `json:"ticker"`
	Action     string  `json:"action"`
	Source     string  `json:"source"`
	ThumbProb  float64 `json:"scanner_probability"`
	Level      float64 `json:"decision_level"` // 0..4 rubric
	Confidence float64 `json:"decision_confidence"`
	Question   string  `json:"question"`
	Tokens     int64   `json:"tokens"`
	Err        string  `json:"err,omitempty"`
}

type agentSpaceFile struct {
	Signals map[string]struct {
		Ticker       string  `json:"ticker"`
		Action       string  `json:"action"`
		Source       string  `json:"source"`
		TrueProbYES  float64 `json:"true_prob_yes"`
		FairPriceYES float64 `json:"fair_price_yes"`
		Rationale    string  `json:"rationale"`
	} `json:"signals"`
	Updated string `json:"updated"`
}

// activeSignals lists ACTIVE signals from the scanner's agent space.
func activeSignals(path string, n int) ([]map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var sp agentSpaceFile
	if err := json.Unmarshal(data, &sp); err != nil {
		return nil, err
	}
	var list []map[string]any
	for _, sig := range sp.Signals {
		if sig.Action != "ACTIVE" {
			continue
		}
		list = append(list, map[string]any{
			"ticker": sig.Ticker, "action": sig.Action, "source": sig.Source,
			"prob": sig.TrueProbYES, "price": sig.FairPriceYES, "rationale": sig.Rationale,
		})
	}
	if len(list) > n {
		list = list[:n]
	}
	return list, nil
}

// cmdVerifySpace verifies up to n ACTIVE scanner signals with Decision 1.
func cmdVerifySpace(ctx context.Context, n int, outPath string) error {
	data, err := os.ReadFile(defaultDataFile("agent_space.json"))
	if err != nil {
		return fmt.Errorf("agent space: %w", err)
	}
	var sp agentSpaceFile
	if err := json.Unmarshal(data, &sp); err != nil {
		return fmt.Errorf("parse agent space: %w", err)
	}

	var active []map[string]any
	for _, sig := range sp.Signals {
		if sig.Action != "ACTIVE" {
			continue
		}
		active = append(active, map[string]any{
			"ticker": sig.Ticker, "action": sig.Action, "source": sig.Source,
			"prob": sig.TrueProbYES, "price": sig.FairPriceYES, "rationale": sig.Rationale,
		})
	}
	if len(active) > n {
		active = active[:n]
	}
	fmt.Printf("verifying %d ACTIVE scanner signals with %s\n\n", len(active), "gemini-decision-1")

	gate := newQuotaGate()
	hc := defaultHTTPClient()

	verdicts := make([]verdict, 0, len(active))
	for _, a := range active {
		ticker := a["ticker"].(string)
		prob := a["prob"].(float64)
		src := a["source"].(string)
		rationale := fmt.Sprintf("%v", a["rationale"])

		rel := gate.Take("gemini-decision-1", estTokens(ticker+rationale))
		_ = rel
		question := fmt.Sprintf("Should the scanner trade YES on %s at scanner-probability %.3f?", ticker, prob)
		input := fmt.Sprintf("Market %s. Source=%s. Scanner true-probability=%.3f. Rationale: %s",
			ticker, src, prob, clip(rationale))
		res, err := scoreQuestion(ctx, hc, "gemini-decision-1", question, input,
			"Score the probability the scanner's YES view is correct. 0 = NO certain, 4 = YES certain.")
		v := verdict{Ticker: ticker, Action: "ACTIVE", Source: src, ThumbProb: prob, Question: question}
		if err != nil {
			v.Err = err.Error()
			fmt.Printf("  [verify][%s] ERROR %v\n", ticker, err)
		} else {
			v.Level = res.Score
			v.Confidence = res.Confidence
			v.Tokens = res.Tokens
			fmt.Printf("  [verify][%s] level=%.2f/4 conf=%.2f (scanner p=%.3f, src=%s)\n",
				clipShort(ticker, 34), res.Score, res.Confidence, prob, src)
		}
		verdicts = append(verdicts, v)
	}

	if err := writeJSON(outPath, map[string]any{
		"generated": time.Now().UTC().Format(time.RFC3339),
		"count":     len(verdicts),
		"verdicts":  verdicts,
	}); err != nil {
		return err
	}
	fmt.Printf("\nsaved %d verdicts -> %s\n", len(verdicts), outPath)
	fmt.Print("\nquota usage:\n")
	fmt.Print(gate.usageString())
	return nil
}

// defaultDataFile resolves a file inside the harness's data dir
// (~/.kalshi/data). Falls back to ~/.kalshi/data.
func defaultDataFile(name string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return name
	}
	return home + "/.kalshi/data/" + name
}

// writeJSON atomically writes dst.
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// clipShort truncates a string to n runes with an ellipsis.
func clipShort(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
