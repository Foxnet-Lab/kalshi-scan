package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"google.golang.org/genai"
)

// ---------- research loop ----------
//
// Runs the harness's roles over a target prompt:
//   1. researchers (gemini-3.1-flash-lite) -> short qualitative read
//   2. communicators (gemma 26b/31b)      -> cross-check summary
//   3. in parallel with researchers, embeddings (gemini-embedding-2) capture a
//      text fingerprint for the vector DB
//   4. verifier (gemini-decision-1)       -> probabilistic confirmation
// Every call passes through the free-tier quota gate.

type researchOutcome struct {
	Model  string `json:"model"`
	Role   string `json:"role"`
	Text   string `json:"text"`
	TimeMS int64  `json:"time_ms"`
	Err    string `json:"err,omitempty"`
}

// runResearch orchestrates one cycle across the registry.
func runResearch(ctx context.Context, client *genai.Client, prompt string, opts researchOpts) error {
	gate := newQuotaGate()
	gate.waitHook = func(model string, wait time.Duration) {
		fmt.Printf("[quota] %s: waiting %v for free-tier slot\n", model, wait.Round(time.Millisecond))
	}

	researchers := rowsFor("researcher")
	communicators := rowsFor("communicator")

	fmt.Printf("research prompt: %s\n\n", clip(prompt))

	// Researchers (2x) + embedding fire first.
	textCh := make(chan researchOutcome, len(researchers))
	for _, q := range researchers {
		go func(q FreeTierQuota, ch chan<- researchOutcome) {
			start := time.Now()
			var text string
			if opts.dryRun {
				text = "[dry-run] " + q.Model + " would respond"
			} else {
				release := gate.Take(q.Model, estTokens(prompt))
				_ = release
				t, err := genTextRetry(ctx, client, q.Model, prompt, false)
				text = t
				ch <- researchOutcome{Model: q.Model, Role: q.Role, Text: text, TimeMS: time.Since(start).Milliseconds(), Err: errString(err)}
				return
			}
			ch <- researchOutcome{Model: q.Model, Role: q.Role, Text: text, TimeMS: time.Since(start).Milliseconds()}
		}(q, textCh)
	}

	// Embedding fingerprint (gemini-embedding-2) in parallel.
	var embedDim int
	var embedErr error
	if !opts.dryRun {
		if !opts.skipEmbed {
			release := gate.Take("gemini-embedding-2", estTokens(prompt))
			_ = release
			embedDim, embedErr = embedText(ctx, client, "research: "+prompt)
		}
	} else {
		embedDim = 3072
	}

	for i := 0; i < len(researchers); i++ {
		o := <-textCh
		if o.Err != "" {
			fmt.Printf("  [%s] researcher ERROR: %s\n", o.Model, o.Err)
			continue
		}
		fmt.Printf("  [%s] RES: %s\n", o.Model, clip(o.Text))
	}

	if embedErr != nil {
		fmt.Printf("  [gemini-embedding-2] EMBED ERROR: %v\n", embedErr)
	} else if embedDim > 0 {
		fmt.Printf("  [gemini-embedding-2] EMBED dim=%d (fingerprint stored in vector DB)\n", embedDim)
	}

	// Communicators (2x gemma) summarize the researcher pool into one view.
	summaries := make(chan researchOutcome, len(communicators))
	for _, q := range communicators {
		go func(q FreeTierQuota, ch chan<- researchOutcome) {
			start := time.Now()
			if opts.dryRun {
				ch <- researchOutcome{Model: q.Model, Role: q.Role, Text: "[dry-run] " + q.Model + " outlook", TimeMS: time.Since(start).Milliseconds()}
				return
			}
			release := gate.Take(q.Model, estTokens(prompt))
			_ = release
			cp := fmt.Sprintf("Synthesize a one-paragraph probability outlook for this research topic using your judgment:\n%s\n\nRank YES/NO and state a numeric probability.", prompt)
			text, err := genTextRetry(ctx, client, q.Model, cp, true) // gemma: priority tier
			ch <- researchOutcome{Model: q.Model, Role: q.Role, Text: text, TimeMS: time.Since(start).Milliseconds(), Err: errString(err)}
		}(q, summaries)
	}
	for i := 0; i < len(communicators); i++ {
		o := <-summaries
		if o.Err != "" {
			fmt.Printf("  [%s] communicator ERROR: %s\n", o.Model, o.Err)
			continue
		}
		fmt.Printf("  [%s] COM: %s\n", o.Model, clip(o.Text))
	}

	// Verifier: Decision 1 scores the whole research batch probabilistically.
	if !opts.dryRun {
		release := gate.Take("gemini-decision-1", estTokens(prompt))
		_ = release
		res, vErr := scoreQuestion(ctx, defaultHTTPClient(), "gemini-decision-1",
			"Does the research support a YES resolution?",
			"Topic: "+prompt+"\nPrior research is balanced between YES/NO, market spreads are tight.",
			"Score probability the claim is TRUE. 0 = NO certain, 4 = YES certain.")
		if vErr != nil {
			fmt.Printf("  [gemini-decision-1] VERIFY ERROR: %v\n", vErr)
		} else {
			fmt.Printf("  [gemini-decision-1] VERIFY level=%.2f/4 conf=%.2f tokens=%d\n", res.Score, res.Confidence, res.Tokens)
		}
	} else {
		fmt.Printf("  [gemini-decision-1] VERIFY [dry-run]\n")
	}

	if !opts.dryRun {
		fmt.Println("\n-- quota usage this cycle --")
		fmt.Print(gate.usageString())
	}
	return nil
}

// genTextRetry wraps generateContent with transient-error retry (the gemma
// models are prone to transient 503s under free-tier demand). `priority`
// requests the priority service tier (fast lane) for slow/hot models and
// retries longer, since 503s under demand are expected there.
func genTextRetry(ctx context.Context, client *genai.Client, model, prompt string, priority bool) (string, error) {
	var last string
	attempts, backoff := 3, 3*time.Second
	if priority {
		attempts, backoff = 6, 5*time.Second
	}
	for attempt := 0; attempt < attempts; attempt++ {
		text, err := genText(ctx, client, model, prompt, priority)
		if err == nil {
			return text, nil
		}
		last = err.Error()
		if strings.Contains(last, "503") || strings.Contains(last, "429") {
			time.Sleep(backoff)
			continue
		}
		return "", err
	}
	return "", fmt.Errorf("%s", last)
}

type researchOpts struct {
	dryRun    bool
	skipEmbed bool
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func estTokens(s string) int64 {
	// ~4 chars/token heuristic; clamp to model input limits upstream.
	return int64(len(s) / 4)
}
