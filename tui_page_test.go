package main

import (
	"strings"
	"testing"
)

func TestKeyToPage(t *testing.T) {
	cases := []struct {
		ascii, mod int
		csi        bool
		want       int
	}{
		{'1', 5, true, 1}, // Ctrl+Shift+1
		{'2', 5, true, 2},
		{'9', 4, true, 9},   // Ctrl+9
		{'0', 5, true, 0},   // Ctrl+Shift+0 -> dashboard
		{'4', 6, true, 4},   // Ctrl+Alt+4
		{'7', 7, true, 7},   // Ctrl+Alt+Shift+7
		{'5', -1, true, -1}, // CSI without modifier is not a page key
		{'1', -1, false, 1}, // plain digit
		{'5', -1, false, 5},
		{'0', -1, false, 0},
		{'!', -1, false, 1}, // Shift+1 fallback
		{'@', -1, false, 2},
		{'(', -1, false, 9},
		{'q', -1, false, -1},
		{13, 5, true, -1}, // Enter-like keycode
	}
	for _, c := range cases {
		if got := keyToPage(c.ascii, c.mod, c.csi); got != c.want {
			t.Errorf("keyToPage(%d,%d,%v) = %d, want %d", c.ascii, c.mod, c.csi, got, c.want)
		}
	}
}

func TestStripAnsi(t *testing.T) {
	in := "\x1b[31mred\x1b[0m\x1b[2Kline\r"
	got := stripAnsi(in)
	if got != "redline" {
		t.Errorf("stripAnsi = %q, want %q", got, "redline")
	}
}

func TestAgentLogRing(t *testing.T) {
	log := &agentRing{max: 3}
	log.push("[EXECUTOR] heartbeat: active=1")
	log.push("[GEMINI][KXT] p=0.9 action=ACTIVE")
	log.push("[UNDERWRITER] approve=true n=1")
	log.push("[EXECUTOR] live order success") // oldest drops out

	snap := log.snapshot(10)
	if len(snap) != 3 {
		t.Fatalf("ring: got %d lines, want 3", len(snap))
	}
	if snap[0].Tag != "GEMINI" {
		t.Errorf("first line tag = %q, want GEMINI", snap[0].Tag)
	}
	tags := log.tags()
	if len(tags) != 3 || tags[0] != "EXECUTOR" {
		t.Errorf("tags recency = %v, want EXECUTOR first", tags)
	}
}

func TestAgentOutputPageRenders(t *testing.T) {
	log := &agentRing{max: 20}
	log.push("[EXECUTOR] heartbeat: active=3")
	log.push("[GEMINI][KXT-1] p=0.88 action=ACTIVE verifier=3.4")
	log.push("[GEMINI-RAW] {\"probability\": 0.88}")
	log.push("[UNDERWRITER] KXT-1 approve=true n=1 maxprice=0.78")
	log.push("[SETTLE-ALARM] KXT-OV resolved yes amt=100")

	// Feed out of canonical order: EXECUTOR last so bucketing must still put it
	// in its fixed slot, not wherever it appeared.
	log.push("[EXECUTOR] edge found KXT-2 -> placing")
	out := renderAgentOutputPage(120, 40, log.snapshot(400))
	for _, want := range []string{"LIVE AGENT OUTPUT", "[EXECUTOR]", "[GEMINI]", "[UNDERWRITER]", "[SETTLE-ALARM]", "PAGE 2"} {
		if !strings.Contains(out, want) {
			t.Errorf("agent page missing %q", want)
		}
	}
	// Fixed 5-row order (top to bottom).
	ei := strings.Index(stripAnsi(out), "[EXECUTOR]")
	gi := strings.Index(stripAnsi(out), "[GEMINI]")
	ui := strings.Index(stripAnsi(out), "[UNDERWRITER]")
	si := strings.Index(stripAnsi(out), "[SETTLE-ALARM]")
	if !(ei >= 0 && gi > ei && ui > gi && si > ui) {
		t.Errorf("rows not in fixed order: EXECUTOR=%d GEMINI=%d UNDERWRITER=%d SETTLE=%d", ei, gi, ui, si)
	}
	// GEMINI-RAW merged into the GEMINI row body.
	if !strings.Contains(stripAnsi(out), "[GEMINI-RAW]") {
		t.Errorf("GEMINI-RAW verdict should appear inside the GEMINI row")
	}
	// MISC row placeholder exists (5 rows always render, even quiet agents).
	if !strings.Contains(stripAnsi(out), "[MISC]") {
		t.Errorf("MISC row should always render")
	}
}

func TestAgentColumnFor(t *testing.T) {
	cases := map[string]string{
		"GEMINI":        "GEMINI",
		"GEMINI-RAW":    "GEMINI",
		"GEMINI-VERIFY": "GEMINI",
		"EXECUTOR":      "EXECUTOR",
		"RISK":          "EXECUTOR",
		"FEES":          "EXECUTOR",
		"UNDERWRITER":   "UNDERWRITER",
		"SETTLE-ALARM":  "SETTLE-ALARM",
		"WS-BOOKS":      "WS-BOOKS",
		"SCHEMA-RELOAD": "SCHEMA",
		"XYZ":           "OTHER",
		"OUT":           "OTHER",
	}
	for tag, want := range cases {
		if got := agentColumnFor(tag); got != want {
			t.Errorf("agentColumnFor(%q) = %q, want %q", tag, got, want)
		}
	}
}

// TestAgentMiscRowMerge: WS-BOOKS and SCHEMA-RELOAD lines land in the MISC row
// on the 5-row layout, so the MISC band streams both.
func TestAgentMiscRowMerge(t *testing.T) {
	log := &agentRing{max: 20}
	log.push("[WS-BOOKS] stream set -> 5000 markets")
	log.push("[SCHEMA-RELOAD] +12 new targets")
	log.push("[WS-BOOKS] stream +5 -> 5005 markets")
	out := renderAgentOutputPage(120, 40, log.snapshot(400))
	clean := stripAnsi(out)
	if !strings.Contains(clean, "[MISC]") {
		t.Fatalf("MISC row missing:\n%s", clean)
	}
	// The newest WS-BOOKS line must appear before the SCHEMA line inside the
	// MISC band (both streamed newest-first).
	wi := strings.Index(clean, "stream +5")
	si := strings.Index(clean, "+12 new")
	if !(wi >= 0 && si > wi) {
		t.Errorf("MISC row should stream newest-first: WS(+5)@%d before SCHEMA@%d", wi, si)
	}
}
