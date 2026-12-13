package main

import (
	"bufio"
	"os"
	"strings"
	"sync"
	"time"
)

// ---------- live agent output capture ----------
//
// The TUI pages render from real agent output, not just processed state. The
// engine's agents all write diagnostics to stderr (heartbeats, verdicts,
// skips, underwriter decisions, settle alarms). installAgentTee swaps
// os.Stderr for a pipe whose reader echoes every line to the real stderr
// (the log file) AND appends it to agentLog — a bounded, tagged ring the TUI
// page renders per agent. Page 1 ("live outputs") reads this ring.

// agentLine is one captured line with the agent tag extracted from its
// leading "[TAG]" prefix.
type agentLine struct {
	Tag  string
	Text string
	At   time.Time
}

// agentRing is a bounded capture of recent agent output.
type agentRing struct {
	mu    sync.Mutex
	lines []agentLine
	max   int
}

// agentLog is the process-wide agent output ring read by the TUI.
var agentLog = &agentRing{max: 600}

func (r *agentRing) push(line string) {
	line = stripAnsi(line)
	line = strings.TrimRight(line, "\r\n")
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	tag := "OUT"
	if i := strings.Index(line, "]"); i > 0 && strings.HasPrefix(line, "[") {
		tag = line[1:i]
	}
	r.mu.Lock()
	r.lines = append(r.lines, agentLine{Tag: tag, Text: line, At: time.Now()})
	if len(r.lines) > r.max {
		r.lines = r.lines[len(r.lines)-r.max:]
	}
	r.mu.Unlock()
}

// snapshot returns up to maxLines most recent lines, oldest-first.
func (r *agentRing) snapshot(maxLines int) []agentLine {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.lines) <= maxLines {
		return append([]agentLine(nil), r.lines...)
	}
	out := make([]agentLine, 0, maxLines)
	out = append(out, r.lines[len(r.lines)-maxLines:]...)
	return out
}

// tags returns distinct agent tags in recency order (most recent first).
func (r *agentRing) tags() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for i := len(r.lines) - 1; i >= 0; i-- {
		if !seen[r.lines[i].Tag] {
			seen[r.lines[i].Tag] = true
			out = append(out, r.lines[i].Tag)
		}
	}
	return out
}

// snapshotPerAgent returns the newest n lines per distinct agent tag (in
// recency order per tag). This protects the agent page from any single
// high-volume source (e.g. a flooding embedder) evicting every other row: each
// agent keeps its own recent lines regardless of total ring pressure. Returns
// a flat slice; callers can regroup by Tag.
func (r *agentRing) snapshotPerAgent(n int) []agentLine {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n < 1 {
		n = 1
	}
	// per-tag buckets, newest first (iterate ring backwards).
	byTag := map[string][]agentLine{}
	var order []string
	seen := map[string]bool{}
	for i := len(r.lines) - 1; i >= 0; i-- {
		l := r.lines[i]
		if !seen[l.Tag] {
			seen[l.Tag] = true
			order = append(order, l.Tag)
		}
		byTag[l.Tag] = append(byTag[l.Tag], l)
	}
	out := make([]agentLine, 0, len(order)*n)
	for _, tag := range order {
		cl := byTag[tag]
		k := len(cl)
		if k > n {
			k = n
		}
		out = append(out, cl[:k]...)
	}
	return out
}

// stripAnsi removes ANSI SGR/cursor escape sequences from a log line.
// Handles CSI (ESC [ params final), OSC (ESC ] ... BEL/ST), and single-char
// escapes (ESC (A, ESC M, ...). Intermediate CSI bytes (0x20–0x3F, which
// includes digits, ';', and '[') are consumed without being written.
func stripAnsi(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	n := len(s)
	for i < n {
		c := s[i]
		if c != 0x1b {
			if c != '\r' {
				b.WriteByte(c)
			}
			i++
			continue
		}
		// ESC: need one more byte.
		if i+1 >= n {
			break
		}
		nxt := s[i+1]
		switch {
		case nxt == '[': // CSI
			i += 2
			for i < n {
				c = s[i]
				if c >= 0x40 && c <= 0x7E { // final byte
					i++
					break
				}
				i++
			}
		case nxt == ']': // OSC: consume until BEL or ST (ESC \)
			i += 2
			for i < n {
				if s[i] == 0x07 {
					i++
					break
				}
				if s[i] == 0x1b && i+1 < n && s[i+1] == '\\' {
					i += 2
					break
				}
				i++
			}
		default:
			i += 2 // ESC X: drop the pair
		}
	}
	return b.String()
}

// installAgentTee redirects os.Stderr (and only stderr: stdout owns the TUI
// alternate screen, so teeing it would capture render frames) into a pipe
// whose reader mirrors everything to the real stderr/log and into agentLog.
// Returns a no-op safe to call when the TUI is disabled.
func installAgentTee() {
	real := os.Stderr // the shell's 2>> redirect target (log file)
	r, w, err := os.Pipe()
	if err != nil {
		return
	}
	os.Stderr = w
	go func() {
		br := bufio.NewReaderSize(r, 4096)
		for {
			line, err := br.ReadString('\n')
			if line != "" {
				_, _ = real.WriteString(line)
				agentLog.push(line)
			}
			if err != nil {
				if line != "" {
					_, _ = real.WriteString(line)
					agentLog.push(line)
				}
				_ = r.Close()
				return
			}
		}
	}()
}
