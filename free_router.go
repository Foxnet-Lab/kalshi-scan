package main

import (
	"strings"
	"sync"
	"time"
)

// ---------- Free Model Router ----------
//
// A single router over OpenRouter's free model catalog (all :free variants +
// free special-endpoint models), used as the backup/primary pool for the
// research stack. Every model below was verified live on the account:
//
//   chat (researcher/communicator pool):
//     google/gemma-4-31b-it:free              (researcher, 1M ctx, ~30 t/s)
//     google/gemma-4-26b-a4b-it:free          (communicator, 262K, fastest)
//     meta/muse-ember-1.1:free                (1M ctx, 251 t/s)
//     nvidia/nemotron-3.5-lightning:free      (1M ctx, 527ms, 111 t/s)
//     nvidia/nemotron-3.5-super-vl:free       (1M ctx, vision)
//     nvidia/nemotron-3-ultra-550b-a55b:free  (1M ctx, 37 t/s)
//     nvidia/nemotron-3-nano-omni-30b-a3b-reasoning:free (256K, 94 t/s)
//     liquid/lfm-3-1.7b:free                  (245 t/s)
//     recursive/flint-v1.1:free  / ~recursive/flint-latest:free
//     scaledown/toolcall:free                 (tool-calling)
//
//   decision (verifier pool, /api/alpha/decisions):
//     perplexity/pplx-decider-v1.3:free
//     perplexity/pplx-decider-flash-v1.3:free
//     antdigital/lingdt-decision-fast-1.0:free
//
//   embedding (free):
//     nvidia/nemotron-3.5-embed-1b:free
//     nvidia/nemotron-3.5-embed-8b:free
//
//   rerank (free):
//     nvidia/nemotron-3.5-rerank-8b
//
// The router tracks per-model cooldowns after 429/5xx and picks the healthiest
// model for the role each call. It replaces the single hardcoded backup with
// a real "free model router".

const (
	freeResearcherPrimary = "google/gemma-4-31b-it:free"
	freeCommunicatorApr   = "google/gemma-4-26b-a4b-it:free"
	freeEmbed1B           = "nvidia/nemotron-3.5-embed-1b:free"
	freeEmbed8B           = "nvidia/nemotron-3.5-embed-8b:free"
	freeRerank8B          = "nvidia/nemotron-3.5-rerank-8b"
)

// freeChatPool is the ordered fallback pool for chat roles (researcher and
// communicator). Fast/cheap first, big-context as the capable tail.
var freeChatPool = []string{
	"google/gemma-4-26b-a4b-it:free",
	"google/gemma-4-31b-it:free",
	"meta/muse-ember-1.1:free",
	"nvidia/nemotron-3.5-lightning:free",
	"nvidia/nemotron-3.5-super-vl:free",
	"nvidia/nemotron-3-nano-omni-30b-a3b-reasoning:free",
	"liquid/lfm-3-1.7b:free",
	"nvidia/nemotron-3-ultra-550b-a55b:free",
	"recursive/flint-v1.1:free",
	"scaledown/toolcall:free",
}

// freeDecisionPool is the verifier pool served by /api/alpha/decisions.
var freeDecisionPool = []string{
	"perplexity/pplx-decider-flash-v1.3:free",
	"perplexity/pplx-decider-v1.3:free",
	"antdigital/lingdt-decision-fast-1.0:free",
}

// freeEmbedPool is the free embedding pool.
var freeEmbedPool = []string{
	freeEmbed1B,
	freeEmbed8B,
}

// freeModelRouter routes role calls across the free pools with per-model
// cooldowns (skip models that were recently rate-limited).
type freeModelRouter struct {
	mu   sync.Mutex
	cool map[string]time.Time // model -> back off until
}

// NewFreeModelRouter builds the free model router.
func NewFreeModelRouter() *freeModelRouter {
	return &freeModelRouter{cool: map[string]time.Time{}}
}

// pick returns the healthiest model for the role (ordering + cooldown aware).
// Falls back to the first model if everything is on cooldown.
func (r *freeModelRouter) pick(pool []string, want string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	// Try a candidate already chosen for this role first.
	if want != "" {
		for _, m := range pool {
			if m == want {
				if cd, ok := r.cool[m]; !ok || now.After(cd) {
					return m
				}
			}
		}
	}
	for _, m := range pool {
		if cd, ok := r.cool[m]; !ok || now.After(cd) {
			return m
		}
	}
	// Everything cooled: prefer a deterministic fallback (first valid).
	for _, m := range pool {
		if strings.Contains(m, "gemma") || strings.Contains(m, "decider") {
			return m
		}
	}
	return pool[0]
}

// cooldown marks a model unavailable for d.
func (r *freeModelRouter) cooldown(model string, d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cool[model] = time.Now().Add(d)
}

// healthy reports whether wanted is not under cooldown (used by chatWithFallback
// callers that want to skip a currently-cooled primary).
func (r *freeModelRouter) healthy(wanted string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	cd, ok := r.cool[wanted]
	return !ok || time.Now().After(cd)
}

// researchPool returns the chat pool for the researcher/communicator roles.
func (r *freeModelRouter) researchPool() []string { return freeChatPool }

// decisionPool returns the verifier pool.
func (r *freeModelRouter) decisionPool() []string { return freeDecisionPool }

// embedPool returns the free embedding pool.
func (r *freeModelRouter) embedPool() []string { return freeEmbedPool }
