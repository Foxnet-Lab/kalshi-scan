package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// ---------- OpenRouter BYOK transport (harness) ----------
//
// When OPENROUTER_API_KEY is set, the harness routes its API calls through
// OpenRouter so there is a single robust connection for generation, the
// Decision-1 verifier, and embeddings:
//
//   - Decision-1: POST /api/alpha/decisions (model google/gemini-decision-1,
//     state field, BYOK). There is no :free variant, so the verifier falls
//     back to the direct Gemini Decisions REST endpoint on hard failure.
//   - Embeddings: POST /api/v1/embeddings (model google/gemini-embedding-2).
//
// Without OPENROUTER_API_KEY the harness keeps its direct Gemini paths.

const openRouterAPI = "https://openrouter.ai/api/v1"

func orKey() string { return os.Getenv("OPENROUTER_API_KEY") }

func orEnabled() bool { return orKey() != "" }

// orDecisionRequest mirrors the OpenRouter decisions endpoint shape: "state"
// (not "input") carries the market context.
type orDecisionRequest struct {
	Model     string            `json:"model"`
	State     string            `json:"state"`
	Questions map[string]scoreQ `json:"questions"`
}

type orDecisionResponse struct {
	Answers map[string]decisionAnswer `json:"answers"`
	Usage   struct {
		TotalTokens int64 `json:"total_tokens"`
	} `json:"usage"`
}

// scoreQuestionOR runs Gemini Decision-1 through OpenRouter's /api/alpha/decisions.
func scoreQuestionOR(ctx context.Context, client *http.Client, question, input, instructions string) (*VerifyResult, error) {
	req := orDecisionRequest{
		Model: "google/gemini-decision-1",
		State: input,
		Questions: map[string]scoreQ{
			"q1": {
				Type:         "score",
				Criteria:     []string{"Strong NO", "Weak NO", "Neutral", "Weak YES", "Strong YES"},
				Instructions: instructions,
			},
		},
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	// Decisions endpoint lives at /api/alpha/decisions (NOT /api/v1/...).
	httpReq, err := http.NewRequestWithContext(ctx, "POST", strings.TrimSuffix(openRouterAPI, "/v1")+"/alpha/decisions", strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+orKey())

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("openrouter decisions http %d: %s", resp.StatusCode, clip(string(raw)))
	}
	var dr orDecisionResponse
	if err := json.Unmarshal(raw, &dr); err != nil {
		return nil, fmt.Errorf("openrouter decisions parse: %w", err)
	}
	out := &VerifyResult{Question: question, Tokens: dr.Usage.TotalTokens}
	if an, ok := dr.Answers["q1"]; ok {
		out.Score = an.Score
		out.Confidence = an.Confidence
		out.Legend = an.Legend
		out.Probabilities = an.Probabilities
	}
	return out, nil
}

// orEmbedRequest is the OpenAI-compatible embeddings request shape.
type orEmbedRequest struct {
	Model string `json:"model"`
	Input string `json:"input"`
}

type orEmbedResponse struct {
	Data []struct {
		Embedding []float64 `json:"embedding"`
	} `json:"data"`
}

// embedTextOR embeds a string via OpenRouter /api/v1/embeddings and returns
// the vector dimension, mirroring embedText's contract.
func embedTextOR(ctx context.Context, client *http.Client, input string) (int, error) {
	body, err := json.Marshal(orEmbedRequest{Model: "google/gemini-embedding-2", Input: input})
	if err != nil {
		return 0, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, "POST", openRouterAPI+"/embeddings", strings.NewReader(string(body)))
	if err != nil {
		return 0, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+orKey())

	resp, err := client.Do(httpReq)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("openrouter embeddings http %d: %s", resp.StatusCode, clip(string(raw)))
	}
	var er orEmbedResponse
	if err := json.Unmarshal(raw, &er); err != nil {
		return 0, fmt.Errorf("openrouter embeddings parse: %w", err)
	}
	if len(er.Data) == 0 || len(er.Data[0].Embedding) == 0 {
		return 0, fmt.Errorf("empty embedding response")
	}
	return len(er.Data[0].Embedding), nil
}

// orHTTPClient is a dedicated client for OpenRouter calls (generous timeout).
func orHTTPClient() *http.Client { return &http.Client{Timeout: 90 * time.Second} }
