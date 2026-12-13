package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// ---------- Gemini Decision 1 verifier (direct REST) ----------
//
// The GenAI SDK's Decisions service resolves to a wrong api_version path
// (404). The REST unary endpoint exists: POST /v1beta/decisions with
// {model, input, questions}. This file speaks it directly so the verifier
// works today, with zero extra dependency.

const defaultDecisionURL = "https://generativelanguage.googleapis.com/v1beta/decisions"

type decisionRequest struct {
	Model     string            `json:"model"`
	Input     string            `json:"input"`
	Questions map[string]scoreQ `json:"questions"`
}

type scoreQ struct {
	Type         string   `json:"type"`
	Criteria     []string `json:"criteria"`
	Instructions string   `json:"instructions"`
}

type decisionResponse struct {
	Answers map[string]decisionAnswer `json:"answers"`
	Usage   struct {
		TotalTokens int64 `json:"total_tokens"`
	} `json:"usage"`
}

type decisionAnswer struct {
	Confidence    float64            `json:"confidence"`
	Score         float64            `json:"score"`
	Probabilities map[string]float64 `json:"probabilities"`
	Legend        map[string]string  `json:"legend"`
	Type          string             `json:"type"`
}

// VerifyResult is what the verifier returns.
type VerifyResult struct {
	Question      string             `json:"question"`
	Score         float64            `json:"score"`
	Confidence    float64            `json:"confidence"`
	Legend        map[string]string  `json:"legend,omitempty"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
	Tokens        int64              `json:"tokens"`
}

// scoreQuestion asks Gemini Decision 1 for a 0..1 score via the Decisions API.
// When OPENROUTER_API_KEY is set, the call routes through OpenRouter's
// /api/alpha/decisions (BYOK, single robust connection); otherwise it uses the
// direct Gemini Decisions REST endpoint. On a hard OpenRouter failure the
// caller may retry against the direct endpoint.
func scoreQuestion(ctx context.Context, client *http.Client, model string, question string, input string, instructions string) (*VerifyResult, error) {
	if orEnabled() {
		if res, err := scoreQuestionOR(ctx, client, question, input, instructions); err == nil {
			return res, nil
		} else {
			fmt.Fprintf(os.Stderr, "openrouter decisions unavailable (%v); falling back to direct Gemini\n", err)
		}
	}
	req := decisionRequest{
		Model: "models/" + model,
		Input: input,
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

	httpReq, err := http.NewRequestWithContext(ctx, "POST", defaultDecisionURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", os.Getenv("GEMINI_API_KEY"))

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
		return nil, fmt.Errorf("decision api http %d: %s", resp.StatusCode, clip(string(raw)))
	}

	var dr decisionResponse
	if err := json.Unmarshal(raw, &dr); err != nil {
		return nil, fmt.Errorf("decision parse: %w", err)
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

// defaultHTTPClient is shared by the verifier and research loop.
func defaultHTTPClient() *http.Client { return &http.Client{Timeout: 60 * time.Second} }

// cmdVerify runs Gemini Decision 1 on a question with optional shared input.
func cmdVerify(ctx context.Context, question string, inputParts []string) error {
	model := envOr("GEMINI_DECISION_MODEL", "gemini-decision-1")
	if quotaFor(model) == nil {
		return fmt.Errorf("model %q is not in the free-tier registry", model)
	}
	input := ""
	for _, p := range inputParts {
		if input != "" {
			input += "\n"
		}
		input += p
	}
	res, err := scoreQuestion(ctx, &http.Client{Timeout: 60 * time.Second}, model, question, input,
		"Score the probability that the stated claim is TRUE. 0 = certainly false, 1 = certainly true.")
	if err != nil {
		return err
	}
	fmt.Printf("question:     %s\n", question)
	fmt.Printf("model:        %s\n", model)
	fmt.Printf("expected level: %.3f  (rubric 0..%d)\n", res.Score, len(res.Legend)-1)
	fmt.Printf("confidence:   %.3f  (calibrated P of the rounded level)\n", res.Confidence)
	fmt.Printf("tokens:       %d\n", res.Tokens)
	if len(res.Legend) > 0 {
		fmt.Println("legend:")
		for k, v := range res.Legend {
			fmt.Printf("  [%s] %s\n", k, v)
		}
	}
	return nil
}
