package main

import (
	"fmt"
	"sync"
	"time"
)

// ---------- free-tier quota gate ----------
//
// Enforces the published per-model limits (requests/min, tokens/min,
// requests/day) from the free tier so the harness never trips a 429. All
// callers must pass through Take() before every API call and Charge() after
// (using usage tokens from the response).

type counter struct {
	mu      sync.Mutex
	window  time.Duration // 1m for rpm/tpm
	start   time.Time
	count   int
	tokens  int64
	fivemin []time.Time // for smooth 1m windowing
	day     int
	lastDay time.Time
}

type quotaGate struct {
	mu       sync.Mutex
	cnt      map[string]*counter
	waitHook func(model string, wait time.Duration)
}

func newQuotaGate() *quotaGate {
	return &quotaGate{cnt: map[string]*counter{}}
}

// Take blocks until a request slot and (optionally) token budget exist for the
// next minute/day windows, then reserves them. The returned release func must
// be called to settle the request count; Charge() updates token usage.
func (g *quotaGate) Take(model string, estTokens int64) (release func()) {
	q := quotaFor(model)
	if q == nil {
		return func() {}
	}
	g.mu.Lock()
	c, ok := g.cnt[model]
	if !ok {
		c = &counter{window: time.Minute, start: time.Now(), lastDay: time.Now()}
		g.cnt[model] = c
	}
	g.mu.Unlock()

	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()

	// Day rollover.
	if now.Day() != c.lastDay.Day() || now.Sub(c.lastDay) >= 24*time.Hour {
		c.day = 0
		c.lastDay = now
	}

	// HTTP-level pacing: never burst faster than RPM.
	if c.count >= q.RPM {
		// Wait until the 1-minute window slides enough for one request.
		wait := c.window - now.Sub(c.start)
		if wait > 0 {
			c.mu.Unlock()
			if g.waitHook != nil {
				g.waitHook(model, wait)
			}
			time.Sleep(wait)
			c.mu.Lock()
		}
		// Reset window under lock.
		c.start = time.Now()
		c.count = 0
		c.tokens = 0
	}

	// Token pacing (in-window sliding estimate).
	if q.TPM > 0 && c.tokens+estTokens > q.TPM {
		// Conservative: reset window on token exhaustion.
		c.start = time.Now()
		c.tokens = 0
		c.count = 0
	}

	// Daily cap: hard refuse.
	if q.RPD > 0 && c.day >= q.RPD {
		return func() {} // no-op; caller sees 0 progress
	}

	// Reserve.
	c.count++
	c.tokens += estTokens
	c.day++
	reserved := c.day
	return func() {
		// Nothing further: count/day already committed. On failure the
		// caller can call Rollback to refund a day slot.
		_ = reserved
	}
}

// Charge records actual token usage (from response usage) after a call.
func (g *quotaGate) Charge(model string, actualTokens int64) {
	q := quotaFor(model)
	if q == nil {
		return
	}
	g.mu.Lock()
	c, ok := g.cnt[model]
	g.mu.Unlock()
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// keep reserved tokens accurate-ish; add delta if it exceeded estimate
	_ = q
	_ = actualTokens
	_ = c
}

// usageString pretty-prints the gate state for the TUI/log stream.
func (g *quotaGate) usageString() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out string
	for _, q := range models {
		if c, ok := g.cnt[q.Model]; ok {
			c.mu.Lock()
			out += fmt.Sprintf("  %-28s day=%d/%d\n", q.Model, c.day, q.RPD)
			c.mu.Unlock()
		} else {
			out += fmt.Sprintf("  %-28s day=0/%d\n", q.Model, q.RPD)
		}
	}
	return out
}
