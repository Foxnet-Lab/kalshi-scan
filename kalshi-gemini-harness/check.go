package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"google.golang.org/genai"
)

// ---------- smoke test / check ----------

// cmdCheck exercises every model in the registry against the live API.
func cmdCheck(ctx context.Context, client *genai.Client) error {
	fmt.Println("=== model smoke test ===\n")

	// 1. Text generation (researchers/communicators).
	for _, q := range rowsFor("researcher") {
		start := time.Now()
		text, err := genText(ctx, client, q.Model, "Reply with exactly: PONG", false)
		if err != nil {
			fmt.Printf("  [%-28s] ERROR: %v\n", q.Model, err)
			continue
		}
		fmt.Printf("  [%-28s] OK %q (%s)\n", q.Model, clip(text), time.Since(start).Round(time.Millisecond))
	}
	for _, q := range rowsFor("communicator") {
		start := time.Now()
		text, err := genTextRetry(ctx, client, q.Model, "Reply with exactly: PONG", false)
		if err != nil {
			fmt.Printf("  [%-28s] ERROR: %v\n", q.Model, err)
			continue
		}
		fmt.Printf("  [%-28s] OK %q (%s)\n", q.Model, clip(text), time.Since(start).Round(time.Millisecond))
	}

	// 2. Embedding.
	if q := quotaFor("gemini-embedding-2"); q != nil {
		start := time.Now()
		dim, err := embedText(ctx, client, "KXHIGHNY-26DEC10-T49 weather HIGH temperature NY")
		if err != nil {
			fmt.Printf("  [%-28s] ERROR: %v\n", q.Model, err)
		} else {
			fmt.Printf("  [%-28s] OK dim=%d (%s)\n", q.Model, dim, time.Since(start).Round(time.Millisecond))
		}
	}

	// 3. Decision verifier.
	if q := quotaFor("gemini-decision-1"); q != nil {
		start := time.Now()
		hc := &http.Client{Timeout: 60 * time.Second}
		res, err := scoreQuestion(ctx, hc, q.Model,
			"Will this market resolve YES?",
			"Market KXHIGHNY-26DEC10-T49: bid 0.30 ask 0.32, forecast says 47F strike 49F.",
			"Score the probability that YES resolves. 0 = NO certain, 1 = YES certain.")
		if err != nil {
			fmt.Printf("  [%-28s] ERROR: %v\n", q.Model, err)
		} else {
			fmt.Printf("  [%-28s] OK level=%.3f conf=%.3f (%s)\n", q.Model, res.Score, res.Confidence, time.Since(start).Round(time.Millisecond))
		}
	}

	fmt.Println("\n=== done ===")
	return nil
}

// genText runs generateContent on any generative model. `priority` requests
// the priority service tier (fast lane); gemma calls use it by default.
func genText(ctx context.Context, client *genai.Client, model, prompt string, priority bool) (string, error) {
	cfg := &genai.GenerateContentConfig{MaxOutputTokens: 96}
	if priority {
		cfg.ServiceTier = genai.ServiceTierPriority
	}
	resp, err := client.Models.GenerateContent(ctx, model, genai.Text(prompt), cfg)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if resp != nil {
		for _, c := range resp.Candidates {
			for _, p := range c.Content.Parts {
				if p.Text != "" {
					b.WriteString(p.Text)
				}
			}
		}
	}
	return b.String(), nil
}

// embedText embeds a string and returns the vector dimension. When
// OPENROUTER_API_KEY is set, the embedding routes through OpenRouter
// /api/v1/embeddings (google/gemini-embedding-2); otherwise it uses the genai
// SDK directly against Gemini.
func embedText(ctx context.Context, client *genai.Client, input string) (int, error) {
	if orEnabled() {
		return embedTextOR(ctx, orHTTPClient(), input)
	}
	dim := int32(3072)
	cfg := &genai.EmbedContentConfig{OutputDimensionality: &dim}
	resp, err := client.Models.EmbedContent(ctx, "gemini-embedding-2", genai.Text(input), cfg)
	if err != nil {
		return 0, err
	}
	if resp == nil || len(resp.Embeddings) == 0 || resp.Embeddings[0] == nil {
		return 0, fmt.Errorf("empty embedding response")
	}
	return len(resp.Embeddings[0].Values), nil
}

func clip(s string) string {
	if len(s) > 40 {
		return s[:40] + "..."
	}
	return s
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// openCodeServiceURL returns the opencode service endpoint the harness drives.
func openCodeServiceURL() string { return envOr("OPENCODE_SERVICE_URL", "http://127.0.0.1:49374") }

var _ = http.StatusOK // ensure net/http import stays if unused path removed
