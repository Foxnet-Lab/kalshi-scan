package main

import (
	"strings"
	"testing"
	"time"
)

func TestDurClock(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{0, "00:00:00"},
		{time.Second * 5, "00:00:05"},
		{time.Minute*47 + time.Second*12, "00:47:12"},
		{time.Hour*3 + time.Minute*5 + time.Second*9, "03:05:09"},
		{-time.Second, "00:00:00"}, // negative clamps to zero
	}
	for _, c := range cases {
		if got := durClock(c.d); got != c.want {
			t.Errorf("durClock(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

// TestNextClosePanelRenders ensures the Next Close section appears with the
// countdown, bet info, and odds when a signal with a future expiry exists.
func TestNextClosePanelRenders(t *testing.T) {
	space := NewAgentSpace("")
	tk := "KXNEXCLOSE-26DEC20-X"
	exp := time.Now().UTC().Add(47*time.Minute + 12*time.Second)
	space.PublishSignal(EnrichedSignal{
		Ticker: tk, Series: "KXNEXCLOSE", Category: "book",
		TrueProbYES: 0.87, TrueProbNO: 0.13, Confidence: 0.72,
		TargetSide: "yes", FairPriceYES: 0.87, FairPriceNO: 0.13,
		MinEdge: 0.03, MaxBuyPrice: 0.87, Action: ActionActive,
		Source: "gemini-verified", VerifierLevel: 3.4, VerifierConf: 0.65,
		ExpiresAt: exp, Rationale: "strong read",
	})
	yb, nb := 0.55, 0.42
	ya := 1.0 - nb
	na := 1.0 - yb
	space.UpdateBook(BookSnapshot{
		Ticker: tk, YesBid: &yb, NoBid: &nb, YesAsk: &ya, NoAsk: &na,
		YesDepth: 300, NoDepth: 200,
	})

	sigs := space.GetAllSignals()
	var nc tick
	for _, s := range sigs {
		if !s.ExpiresAt.IsZero() && s.ExpiresAt.After(time.Now().UTC()) {
			if nc.ticker == "" || s.ExpiresAt.Before(nc.close) {
				nc = tick{ticker: s.Ticker, close: s.ExpiresAt, s: s}
			}
		}
	}
	if b, ok := space.GetBook(tk); ok {
		nc.book = b
	}
	if nc.ticker == "" {
		t.Fatal("expected next-close ticker to be found")
	}

	var topSigs, geminiSigs []struct {
		Ticker string
		S      EnrichedSignal
	}
	topSigs = append(topSigs, struct {
		Ticker string
		S      EnrichedSignal
	}{tk, sigs[0]})
	geminiSigs = append(geminiSigs, struct {
		Ticker string
		S      EnrichedSignal
	}{tk, sigs[0]})

	out := renderTokyoDashboard(100, "1m", 1, 1, 0, 0, 0, 0, 0, 0, 0, 0.5, 0, topSigs, geminiSigs, nil, Ledger{}, nc, 0)
	for _, want := range []string{"Next Close", "Closes in:", "00:47:1", "Bet:", "Odds YES:", "Odds NO:", "Mid / Spread / Depth:", "Edge / Max price:"} {
		if !strings.Contains(out, want) {
			t.Errorf("dashboard missing %q", want)
		}
	}
	// countdown should reflect ~47m12s left (allow a second of drift)
	if !strings.Contains(out, "00:47:1") && !strings.Contains(out, "00:47:0") {
		t.Errorf("expected countdown near 47 minutes, got panel:\n%s", out)
	}
}
