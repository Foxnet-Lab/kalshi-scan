package main

import (
	"testing"
	"time"
)

func TestParseDeterministic(t *testing.T) {
	cases := []struct {
		rules      string
		wantDet    bool
		wantWinner string
	}{
		{"If 1+1 equals 2 at the scheduled time, the market resolves to Yes.", true, "yes"},
		{"If 1+1 equals 3 at the scheduled time, the market resolves to Yes.", true, "no"},
		{"If 2+2 equals 4 at the scheduled time, the market resolves to Yes.", true, "yes"},
		{"If 1+1 equals 2 at the scheduled time, the market resolves to No.", true, "no"},
		{"Will Bitcoin close above 100k", false, ""},
		{"", false, ""},
		{"If the temperature equals 50 at the scheduled time", false, ""},
	}
	for _, c := range cases {
		det, w := parseDeterministic(c.rules)
		if det != c.wantDet || w != c.wantWinner {
			t.Errorf("parseDeterministic(%q) = (%v,%q), want (%v,%q)", c.rules, det, w, c.wantDet, c.wantWinner)
		}
	}
}

func TestParseDeterministicResolvesNo(t *testing.T) {
	det, w := parseDeterministic("If 1+1 equals 2 at the scheduled time, the market resolves to No.")
	if !det || w != "no" {
		t.Errorf("got (%v,%q), want (true,\"no\")", det, w)
	}
	det, w = parseDeterministic("If 1+1 equals 3 at the scheduled time, the market resolves to No.")
	if !det || w != "yes" {
		t.Errorf("got (%v,%q), want (true,\"yes\")", det, w)
	}
}

// ---------- model tests ----------

func TestProbMaxAbove(t *testing.T) {
	// Reflection principle: P(max >= B) = 2*N(-ln(S/B)/(sigma*sqrt(T))) for B > S
	cases := []struct {
		spot, strike, hours, vol float64
		wantLo, wantHi           float64
		note                     string
	}{
		{49000, 50000, 0.25, 0.012, 0.0001, 0.01, "15min, $1k gap (0.07 sigma): very low"},
		{49999, 50000, 0.25, 0.012, 0.90, 1.01, "hair from barrier (0.003 sigma): ~1.0"},
		{50000, 50000, 0.25, 0.012, 0.90, 1.01, "at barrier: high"},
		{51000, 50000, 0.25, 0.012, 0.90, 1.01, "above barrier: very high"},
		{49000, 50000, 0.02, 0.012, 0.0, 0.001, "2min left, $1k gap: ~0"},
		{49950, 50000, 0.5, 0.012, 0.30, 0.99, "half hour, $50 gap: mid-high"},
	}
	for _, c := range cases {
		p := ProbMaxAbove(c.spot, c.strike, c.hours, c.vol)
		if p < c.wantLo || p > c.wantHi {
			t.Errorf("ProbMaxAbove(S=%v,B=%v,h=%v,v=%v)=%v want [%v,%v] (%s)",
				c.spot, c.strike, c.hours, c.vol, p, c.wantLo, c.wantHi, c.note)
		}
	}
	// monotonic in hours
	pShort := ProbMaxAbove(49000, 50000, 0.1, 0.012)
	pLong := ProbMaxAbove(49000, 50000, 6, 0.012)
	if pLong <= pShort {
		t.Errorf("barrier prob must increase with horizon: short=%v long=%v", pShort, pLong)
	}
}

func TestProbWeatherHighAbove(t *testing.T) {
	// already above strike
	if p := ProbWeatherHighAbove(51, 50, 4, 0); p < 0.9 {
		t.Errorf("current>=strike should be >=0.9, got %v", p)
	}
	// 1F gap with 8h left vs 5min left: time matters now
	pLong := ProbWeatherHighAbove(49, 50, 8, 0)
	pShort := ProbWeatherHighAbove(49, 50, 0.08, 0)
	if pLong <= pShort {
		t.Errorf("time weighting broken: long=%v short=%v", pLong, pShort)
	}
	// forecast peak below strike: low
	if p := ProbWeatherHighAbove(45, 50, 4, 47); p > 0.35 {
		t.Errorf("forecast 47 vs strike 50 should be low, got %v", p)
	}
	// forecast peak above strike: high
	if p := ProbWeatherHighAbove(45, 50, 4, 55); p < 0.7 {
		t.Errorf("forecast 55 vs strike 50 should be high, got %v", p)
	}
}

func TestProbQuakeAtLeast(t *testing.T) {
	// already happened
	if p := ProbQuakeAtLeast(8, 4.6, 4.5, 1, 1); p < 0.9 {
		t.Errorf("maxObserved>=strike should be >=0.9, got %v", p)
	}
	// Gutenberg-Richter: bigger strike -> lower prob
	pLow := ProbQuakeAtLeast(8, 3.8, 4.0, 1, 1)
	pHigh := ProbQuakeAtLeast(8, 3.8, 5.5, 1, 1)
	if pLow <= pHigh {
		t.Errorf("G-R monotonicity broken: low=%v high=%v", pLow, pHigh)
	}
	if pLow <= 0 || pLow >= 1 {
		t.Errorf("prob should be in (0,1), got %v", pLow)
	}
}

func TestFreshnessAndConfidence(t *testing.T) {
	now := time.Now()
	if f := FreshnessScore(now, now, time.Minute); f != 1 {
		t.Errorf("fresh obs should be 1.0, got %v", f)
	}
	if f := FreshnessScore(now.Add(-2*time.Minute), now, time.Minute); f != 0.15 {
		t.Errorf("stale obs should hit floor 0.15, got %v", f)
	}
	c := ConfidenceModel(0.9, 0.5, 1.0)
	if c <= 0 || c >= 1 {
		t.Errorf("confidence out of range: %v", c)
	}
	if c2 := ConfidenceModel(0.9, 1.0, 1.0); c2 <= c {
		t.Errorf("fresher data should raise confidence: %v vs %v", c2, c)
	}
}

func TestVolEstimator(t *testing.T) {
	ve := NewVolEstimator()
	now := time.Now()
	// simulate 20 ticks with alternating moves of ~1%
	for i := 0; i < 20; i++ {
		price := 50000.0
		if i%2 == 1 {
			price *= 1.01
		}
		ve.Observe("BTC", price, now.Add(time.Duration(i)*2*time.Second))
	}
	vol, fresh := ve.Observe("BTC", 50000.0, now.Add(40*time.Second))
	if vol <= 0 || vol > 0.5 {
		t.Errorf("vol out of sane range: %v", vol)
	}
	if !fresh {
		t.Logf("vol fresh=false after 20 ticks (seed only) - acceptable")
	}
}
