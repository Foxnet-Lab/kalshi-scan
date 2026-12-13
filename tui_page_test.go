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
	out := stripAnsi(renderAgentOutputPage(120, 40, log.snapshot(400)))
	for _, want := range []string{"LIVE AGENT OUTPUT", "[UNDERWRITER]", "[EXECUTOR]", "[RESEARCHER]", "[COMMUNICATOR]", "[EMBEDDER]", "[MISC]", "PAGE 2"} {
		if !strings.Contains(out, want) {
			t.Errorf("agent page missing %q", want)
		}
	}
	// Fixed 6-row order (top to bottom).
	ui := strings.Index(out, "[UNDERWRITER]")
	ei := strings.Index(out, "[EXECUTOR]")
	ri := strings.Index(out, "[RESEARCHER]")
	mi := strings.Index(out, "[MISC]")
	if !(ui >= 0 && ei > ui && ri > ei && mi > ri) {
		t.Errorf("rows not in fixed order: UNDERWRITER=%d EXECUTOR=%d RESEARCHER=%d MISC=%d", ui, ei, ri, mi)
	}
	// GEMINI-RAW merged into the RESEARCHER row body.
	if !strings.Contains(out, "[GEMINI-RAW]") {
		t.Errorf("GEMINI-RAW verdict should appear inside the RESEARCHER row")
	}
}

func TestAgentColumnFor(t *testing.T) {
	cases := map[string]string{
		"GEMINI":        "RESEARCHER",
		"GEMINI-RAW":    "RESEARCHER",
		"GEMINI-VERIFY": "RESEARCHER",
		"GEMINI-OUT":    "COMMUNICATOR",
		"COMMUNICATOR":  "COMMUNICATOR",
		"EMBED":         "EMBEDDER",
		"EMBEDDER":      "EMBEDDER",
		"VECTOR-INFER":  "EMBEDDER",
		"EXECUTOR":      "EXECUTOR",
		"RISK":          "EXECUTOR",
		"FEES":          "EXECUTOR",
		"UNDERWRITER":   "UNDERWRITER",
		"SETTLE-ALARM":  "MISC",
		"WS-BOOKS":      "MISC",
		"SCHEMA-RELOAD": "MISC",
		"XYZ":           "MISC",
		"OUT":           "MISC",
	}
	for tag, want := range cases {
		if got := agentColumnFor(tag); got != want {
			t.Errorf("agentColumnFor(%q) = %q, want %q", tag, got, want)
		}
	}
}

// TestAgentWrapAndTruncate: long lines wrap to the row width and each agent's
// block is truncated to the 5-row budget, newest line first.
func TestAgentWrapAndTruncate(t *testing.T) {
	log := &agentRing{max: 50}
	long := "KXTVERYLONGTICKER-26DEC13-T999999 [EXECUTOR] skip X: underwriter declined (the edge after fees is too thin at 0.030 and the account is small) plus some trailing context to force wrapping"
	for i := 0; i < 8; i++ {
		log.push("[EXECUTOR] line" + itoa(i) + " " + long)
	}
	out := stripAnsi(renderAgentOutputPage(100, 26, log.snapshot(400)))
	// The newest line (line7) must be present.
	if !strings.Contains(out, "line7") {
		t.Errorf("newest executor line missing from stream")
	}
	// 6 agents on a 26-row pane => ~3 rows each; a wrapped block must not
	// exceed that budget in visible rows. line0 (oldest) should have scrolled.
	if strings.Contains(out, "line0 ") {
		t.Errorf("oldest executor line should be truncated away")
	}
}

// TestAgentLogRingPerAgent: a high-volume source must not evict other agents
// from the per-agent snapshot (the pre-fix behavior when EMBEDDER flooded the
// shared ring and every other row read "no output yet").
func TestAgentLogRingPerAgent(t *testing.T) {
	log := &agentRing{max: 600}
	// Flood with embedder lines, then sprinkle one line from every other agent.
	for i := 0; i < 500; i++ {
		log.push("[EMBEDDER] infer KXT p=0.5 ask=0.5 edge=0 neighbors=5")
	}
	log.push("[UNDERWRITER] approve=true n=1")
	log.push("[EXECUTOR] skip KXT: no book")
	log.push("[COMMUNICATOR] {\"probability\":0.6}")
	log.push("[SETTLE-ALARM] KXT resolved yes")

	snap := log.snapshotPerAgent(4)
	got := map[string]int{}
	for _, l := range snap {
		got[l.Tag]++
	}
	for _, want := range []string{"EMBEDDER", "UNDERWRITER", "EXECUTOR", "COMMUNICATOR", "SETTLE-ALARM"} {
		if got[want] == 0 {
			t.Errorf("snapshotPerAgent dropped %q (flooding evicted it)", want)
		}
	}
	if got["EMBEDDER"] > 4 {
		t.Errorf("EMBEDDER exceeded per-agent cap: %d", got["EMBEDDER"])
	}
}

// TestAgentMiscRowMerge: WS-BOOKS and SCHEMA-RELOAD lines land in the MISC row
// on the 6-row layout, so the MISC band streams both.
func TestAgentMiscRowMerge(t *testing.T) {
	log := &agentRing{max: 20}
	log.push("[WS-BOOKS] stream set -> 5000 markets")
	log.push("[SCHEMA-RELOAD] +12 new targets")
	log.push("[WS-BOOKS] stream +5 -> 5005 markets")
	out := stripAnsi(renderAgentOutputPage(120, 40, log.snapshot(400)))
	if !strings.Contains(out, "[MISC]") {
		t.Fatalf("MISC row missing:\n%s", out)
	}
	// Chat-style flow: newest at the bottom of the MISC block, so the latest
	// WS-BOOKS line ("stream +5") must appear BELOW the earlier SCHEMA line.
	wi := strings.Index(out, "stream +5")
	si := strings.Index(out, "+12 new")
	if !(si >= 0 && wi > si) {
		t.Errorf("MISC row should stream newest-at-bottom: WS(+5)@%d after SCHEMA@%d", wi, si)
	}
}

func TestWrapRunes(t *testing.T) {
	got := wrapRunes("abcdef", 3)
	if len(got) != 2 || got[0] != "abc" || got[1] != "def" {
		t.Errorf("wrapRunes = %v, want [abc def]", got)
	}
	if g := wrapRunes("short", 10); len(g) != 1 || g[0] != "short" {
		t.Errorf("wrapRunes short = %v", g)
	}
	if g := wrapRunes("", 5); len(g) != 1 || g[0] != "" {
		t.Errorf("wrapRunes empty = %v", g)
	}
}
