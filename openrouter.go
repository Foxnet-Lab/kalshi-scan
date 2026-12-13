package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ---------- OpenRouter BYOK research transport ----------
//
// All gemma research calls (researcher Genma 4 31B, communicator Gemma 4 26B)
// are routed through OpenRouter's OpenAI-compatible chat completions endpoint
// with the user's own API key (BYOK). When OpenRouter responds with a rate
// limit (402/429), a server error (5xx), a timeout, or a dropped connection,
// the caller retries with exponential backoff, ALTERNATING between the
// primary (paid BYOK) model and the free model router (":free" variant) so
// research keeps flowing under quota pressure instead of stalling.

const openRouterBase = "https://openrouter.ai/api/v1"

// Default OpenRouter model routing:
//
//	researcher   -> Gemma 4 31B (primary), Gemma 4 31B :free (backup)
//	communicator -> Gemma 4 26B (primary), Gemma 4 26B :free (backup)
const (
	orResearcherModelDefault   = "google/gemma-4-31b-it"
	orCommunicatorModelDefault = "google/gemma-4-26b-a4b-it"
	freeSuffix                 = ":free"
	orMaxAttempts              = 8
	orMaxBackoff               = 30 * time.Second
)

type openRouterClient struct {
	apiKey string
	base   string
	hc     *http.Client
}

func newOpenRouterClient(apiKey string) *openRouterClient {
	return &openRouterClient{
		apiKey: apiKey,
		base:   openRouterBase,
		hc:     &http.Client{Timeout: 75 * time.Second},
	}
}

// orMessage is one chat completion message.
type orMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type orRespFmt struct {
	Type string `json:"type"` // "json_object"
}

type orChatRequest struct {
	Model          string      `json:"model"`
	Messages       []orMessage `json:"messages"`
	MaxTokens      int         `json:"max_tokens,omitempty"`
	Temperature    *float64    `json:"temperature,omitempty"`
	ResponseFormat *orRespFmt  `json:"response_format,omitempty"`
}

type orChatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// orError carries the HTTP status so retry logic can separate hard failures
// (auth, unknown model) from transient ones (rate limit, server, network).
type orError struct {
	status int
	msg    string
}

func (e *orError) Error() string {
	return fmt.Sprintf("openrouter HTTP %d: %s", e.status, e.msg)
}

// chat performs one completion call. jsonMode requests the OpenAI
// response_format: json_object contract.
func (o *openRouterClient) chat(ctx context.Context, model, system, user string, maxTokens int, jsonMode bool) (string, error) {
	msgs := make([]orMessage, 0, 2)
	if strings.TrimSpace(system) != "" {
		msgs = append(msgs, orMessage{Role: "system", Content: system})
	}
	msgs = append(msgs, orMessage{Role: "user", Content: user})

	body, err := json.Marshal(orChatRequest{
		Model:          model,
		Messages:       msgs,
		MaxTokens:      maxTokens,
		ResponseFormat: boolOrRespFmt(jsonMode),
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", o.base+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+o.apiKey)
	req.Header.Set("HTTP-Referer", "https://github.com/Foxnet-Lab/kalshi-scan")
	req.Header.Set("X-Title", "kalshi-scan")

	resp, err := o.hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", &orError{status: resp.StatusCode, msg: clipFirst(string(raw), 300)}
	}
	var cr orChatResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		return "", err
	}
	if cr.Error != nil {
		return "", fmt.Errorf("openrouter api error: %s", cr.Error.Message)
	}
	if len(cr.Choices) == 0 || cr.Choices[0].Message.Content == "" {
		return "", fmt.Errorf("openrouter empty completion for %s", model)
	}
	return cr.Choices[0].Message.Content, nil
}

// chatWithFallback sends the prompt through the OpenRouter BYOK connection,
// walking the whole free-model pool on failure: try primaryModel, then on rate
// limit / server error / timeout alternate to freeModel and the broader free
// chat pool (see freeChatPool), with exponential backoff, until success or the
// context ends. Hard errors (auth/bad model) return immediately. Returns the
// text plus the model that actually served it.
func (o *openRouterClient) chatWithFallback(ctx context.Context, primaryModel, freeModel, system, user string, maxTokens int, jsonMode bool) (string, string, error) {
	return o.chatWithRouter(ctx, primaryModel, freeModel, nil, system, user, maxTokens, jsonMode)
}

// chatWithRouter is chatWithFallback backed by a freeModelRouter: when given,
// transient failures cause a hop to the next healthy free-pool model (with
// cooldown marking), so the free model router actually routes across the whole
// catalog instead of just alternating one fallback.
func (o *openRouterClient) chatWithRouter(ctx context.Context, primaryModel, freeModel string, router *freeModelRouter, system, user string, maxTokens int, jsonMode bool) (string, string, error) {
	model := primaryModel
	delay := time.Second
	jsonEnabled := jsonMode
	var lastErr error

	for attempt := 0; attempt < orMaxAttempts; attempt++ {
		text, err := o.chat(ctx, model, system, user, maxTokens, jsonEnabled)
		if err == nil {
			return text, model, nil
		}
		lastErr = err

		// A 400 claiming response_format isn't supported: retry the same model
		// in plain mode (JSON instruction lives in the prompt as a fallback).
		var oe *orError
		if errors.As(err, &oe) && oe.status == http.StatusBadRequest && jsonEnabled {
			jsonEnabled = false
			continue
		}

		// Hard failures (auth, unknown model, malformed request) get no
		// backoff and no free-router detour: report and move on.
		if !isTransientORError(err) {
			return "", model, err
		}

		// Cooldown the failing model so the router skips it on future calls.
		if router != nil {
			router.cooldown(model, 3*time.Minute)
		}

		// Transient: exponential backoff, hop to the next free model.
		select {
		case <-ctx.Done():
			return "", model, ctx.Err()
		case <-time.After(delay):
		}
		delay *= 2
		if delay > orMaxBackoff {
			delay = orMaxBackoff
		}

		// Prefer the configured single fallback first, then the router pool.
		if freeModel != "" {
			if model == primaryModel {
				model = freeModel
			} else {
				model = primaryModel
			}
			continue
		}
		if router != nil {
			pool := router.researchPool()
			// pick the next healthy model different from current
			next := model
			for _, cand := range pool {
				if cand == model || !router.healthy(cand) {
					continue
				}
				next = cand
				break
			}
			if next == model {
				// everything cooled or only this left: retry same model
				next = pool[0]
			}
			model = next
		}
	}
	return "", primaryModel, fmt.Errorf("openrouter retries exhausted: %w", lastErr)
}

// isTransientORError reports OpenRouter errors worth retrying across the
// free-router alternation: rate limits, quota, server errors, and network
// drops/timeouts. Auth and unknown-model errors are permanent.
func isTransientORError(err error) bool {
	if err == nil {
		return false
	}
	var oe *orError
	if errors.As(err, &oe) {
		switch oe.status {
		case http.StatusTooManyRequests, http.StatusPaymentRequired, // 429, 402
			http.StatusInternalServerError, http.StatusBadGateway,
			http.StatusServiceUnavailable, http.StatusGatewayTimeout: // 5xx
			return true
		default:
			return false
		}
	}
	s := strings.ToLower(err.Error())
	for _, sub := range []string{"timeout", "connection", "reset", "eof", "dial", "unavailable", "refused"} {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func boolOrRespFmt(jsonMode bool) *orRespFmt {
	if !jsonMode {
		return nil
	}
	return &orRespFmt{Type: "json_object"}
}

// extractJSONObject pulls the first balanced {...} block out of a model
// response, tolerating surrounding prose or markdown fences.
func extractJSONObject(s string) (string, error) {
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start < 0 || end <= start {
		return "", fmt.Errorf("no JSON object in response")
	}
	return s[start : end+1], nil
}

// ---------- Gemini Decision-1 via OpenRouter (/api/alpha/decisions) ----------
//
// OpenRouter serves google/gemini-decision-1 through its decisions endpoint
// (BYOK: the request hits the provider with credits from the caller's key).
// The request shape mirrors the Gemini Decisions API but uses "state" (string
// | record | array) instead of "input", and returns answers.q1.{score,
// confidence} in the same 0..4 rubric the agent gates on. There is no :free
// variant (404), so retries re-hit the same paid endpoint with exponential
// backoff; callers fall back to the gemma verifier if this hard-fails.

type orDecisionQuestion struct {
	Type         string   `json:"type"`
	Criteria     []string `json:"criteria,omitempty"`
	Instructions string   `json:"instructions"`
}

type orDecisionRequest struct {
	Model     string                        `json:"model"`
	State     string                        `json:"state"`
	Questions map[string]orDecisionQuestion `json:"questions"`
}

type orDecisionResponse struct {
	Answers map[string]struct {
		Score      float64 `json:"score"`
		Confidence float64 `json:"confidence"`
	} `json:"answers"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// decide scores one question against a market-state string using
// google/gemini-decision-1 via OpenRouter. Transient failures (429/5xx/
// network) retry with exponential backoff; hard failures (auth, model
// unavailable, malformed request) return immediately so callers can switch to
// the gemma verifier fallback.
// decide scores against google/gemini-decision-1 (BYOK).
func (o *openRouterClient) decide(ctx context.Context, state string, questions map[string]orDecisionQuestion) (float64, float64, error) {
	return o.decideModel(ctx, "google/gemini-decision-1", state, questions)
}

// decideModel scores one question with any decisions-endpoint model (Gemini
// Decision-1 or a free decider like perplexity/pplx-decider-v1.3:free).
func (o *openRouterClient) decideModel(ctx context.Context, model, state string, questions map[string]orDecisionQuestion) (float64, float64, error) {
	body, err := json.Marshal(orDecisionRequest{
		Model:     model,
		State:     state,
		Questions: questions,
	})
	if err != nil {
		return 0, 0, err
	}
	delay := time.Second
	var lastErr error
	for attempt := 0; attempt < orMaxAttempts; attempt++ {
		// Decisions endpoint lives at /api/alpha/decisions (NOT /api/v1/...).
		endpoint := strings.TrimSuffix(o.base, "/v1") + "/alpha/decisions"
		req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
		if err != nil {
			return 0, 0, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+o.apiKey)
		req.Header.Set("HTTP-Referer", "https://github.com/Foxnet-Lab/kalshi-scan")
		req.Header.Set("X-Title", "kalshi-scan")

		resp, err := o.hc.Do(req)
		if err != nil {
			return 0, 0, err
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if rerr != nil {
			return 0, 0, rerr
		}
		if resp.StatusCode != http.StatusOK {
			oe := &orError{status: resp.StatusCode, msg: clipFirst(string(raw), 300)}
			if !isTransientORError(oe) {
				return 0, 0, oe
			}
			lastErr = oe
			if slep := contextSleep(ctx, delay); slep != nil {
				return 0, 0, slep
			}
			delay *= 2
			if delay > orMaxBackoff {
				delay = orMaxBackoff
			}
			continue
		}
		var dr orDecisionResponse
		if err := json.Unmarshal(raw, &dr); err != nil {
			return 0, 0, err
		}
		if dr.Error != nil {
			return 0, 0, fmt.Errorf("openrouter decisions api: %s", dr.Error.Message)
		}
		a, ok := dr.Answers["q1"]
		if !ok {
			return 0, 0, fmt.Errorf("openrouter decisions: no q1 answer")
		}
		return a.Score, a.Confidence, nil
	}
	return 0, 0, fmt.Errorf("openrouter decisions retries exhausted: %w", lastErr)
}

// contextSleep sleeps for d unless the context ends first, returning ctx.Err().
func contextSleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
