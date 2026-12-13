package main

import (
	"math"
	"testing"
)

func TestParseProbability(t *testing.T) {
	cases := []struct {
		in   string
		want float64
		nan  bool
	}{
		{"text P=0.62 more", 0.62, false},
		{"P=0.62", 0.62, false},
		{"no number here", 0, true},
		{"P=45%", 0.45, false},
		{"P=1.05 invalid out of range", 0, true},
		{"", 0, true},
	}
	for _, c := range cases {
		got := parseProbability(c.in)
		if c.nan {
			if !math.IsNaN(got) {
				t.Errorf("%q: want NaN, got %v", c.in, got)
			}
			continue
		}
		if math.IsNaN(got) || math.Abs(got-c.want) > 0.001 {
			t.Errorf("%q: want %v, got %v", c.in, c.want, got)
		}
	}
}

func TestParseProbabilityNeverCanGarbage(t *testing.T) {
	// Any parseable-but-insane output must never pass through as a valid prob.
	bad := []string{"P=1e99", "P=9e9", "P=-3", "P=2"}
	for _, b := range bad {
		if got := parseProbability(b); !math.IsNaN(got) {
			t.Errorf("%q: expected NaN guard, got %v", b, got)
		}
	}
}
