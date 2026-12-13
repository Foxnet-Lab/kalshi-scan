package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestChatWithFallbackAlternatesOn429 verifies the alternating exponential
// backoff: primary paid model fails with a rate limit, the free router is
// tried next, and a later primary retry succeeds.
func TestChatWithFallbackAlternatesOn429(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req orChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		calls = append(calls, req.Model)
		switch {
		case req.Model == "google/gemma-4-31b-it" && len(calls) <= 2:
			// paid 31b rate limited on the first two attempts
			w.WriteHeader(http.StatusTooManyRequests)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "rate limited"}})
		case req.Model == "google/gemma-4-31b-it:free":
			// free router fails on first contact, succeeds on retry reach
			if len(calls) == 2 {
				w.WriteHeader(http.StatusTooManyRequests)
				json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "free variant busy"}})
				return
			}
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]any{"content": "free fallback text"}}}})
		default:
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]any{"content": "primary text"}}}})
		}
	}))
	defer server.Close()

	c := &openRouterClient{apiKey: "test-key", base: server.URL, hc: server.Client()}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	text, used, err := c.chatWithFallback(ctx, "google/gemma-4-31b-it", "google/gemma-4-31b-it:free", "", "hi", 50, false)
	if err != nil {
		t.Fatalf("chatWithFallback: %v", err)
	}
	if text != "primary text" {
		t.Fatalf("expected primary text, got %q", text)
	}
	if used != "google/gemma-4-31b-it" {
		t.Fatalf("expected alt back to primary model, got %q", used)
	}
	// paid 31b -> free -> paid 31b. Alternation proven by the call order.
	expect := []string{"google/gemma-4-31b-it", "google/gemma-4-31b-it:free", "google/gemma-4-31b-it"}
	if len(calls) != len(expect) {
		t.Fatalf("expected %d calls, got %d: %v", len(expect), len(calls), calls)
	}
	for i := range expect {
		if calls[i] != expect[i] {
			t.Fatalf("call %d: got %q want %q (sequence %v)", i, calls[i], expect[i], calls)
		}
	}
}

// TestChatWithFallbackHardErrorNoBackoff: a 401 must fail immediately, never
// detour to the free router.
func TestChatWithFallbackHardErrorNoBackoff(t *testing.T) {
	var paid, free atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req orChatRequest
		json.NewDecoder(r.Body).Decode(&req)
		if strings.Contains(req.Model, ":free") {
			free.Add(1)
		} else {
			paid.Add(1)
		}
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "bad key"}})
	}))
	defer server.Close()

	c := &openRouterClient{apiKey: "test-key", base: server.URL, hc: server.Client()}
	_, _, err := c.chatWithFallback(context.Background(), "m", "m"+freeSuffix, "", "hi", 50, false)
	if err == nil {
		t.Fatalf("expected auth error")
	}
	if paid.Load() != 1 || free.Load() != 0 {
		t.Fatalf("hard error must not retry or use free router: paid=%d free=%d", paid.Load(), free.Load())
	}
}

// TestChatWithFallbackJSONFallback: a 400 on response_format must retry the
// same model in plain mode (no free-router detour, no backoff loop).
func TestChatWithFallbackJSONFallback(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req orChatRequest
		json.NewDecoder(r.Body).Decode(&req)
		calls = append(calls, req.Model)
		if len(calls) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "response_format not supported"}})
			return
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]any{"content": `{"probability":0.6,"side":"yes","confidence":0.8}`}}}})
	}))
	defer server.Close()

	c := &openRouterClient{apiKey: "test-key", base: server.URL, hc: server.Client()}
	text, used, err := c.chatWithFallback(context.Background(), "g25", "g25"+freeSuffix, "", "hi", 50, true)
	if err != nil {
		t.Fatalf("json fallback: %v", err)
	}
	if used != "g25" || len(calls) != 2 || calls[0] != "g25" || calls[1] != "g25" {
		t.Fatalf("expected same-model retry: used=%q calls=%v", used, calls)
	}
	obj, err := extractJSONObject(text)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if !strings.Contains(obj, "0.6") {
		t.Fatalf("unexpected json: %s", obj)
	}
}

func TestExtractJSONObject(t *testing.T) {
	cases := []struct {
		in, want string
		fail     bool
	}{
		{`{"a":1}`, `{"a":1}`, false},
		{"here is json ```json\n{\"a\":1}\n```", `{"a":1}`, false},
		{"prefix {\"a\":{\"b\":2}} suffix", `{"a":{"b":2}}`, false},
		{"no json here", "", true},
	}
	for _, c := range cases {
		got, err := extractJSONObject(c.in)
		if c.fail {
			if err == nil {
				t.Errorf("extractJSONObject(%q): want error", c.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("extractJSONObject(%q): %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("extractJSONObject(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
