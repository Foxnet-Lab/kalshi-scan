package main

import (
	"testing"
	"time"
)

// TestAuditSlidingWindow: the shared-space context trail must stay capped at
// auditLogWindow entries (sliding window), so a long-running engine + autosaved
// agent_space.json never grow without bound.
func TestAuditSlidingWindow(t *testing.T) {
	space := NewAgentSpace("")
	// Pump far more signal events than the window allows.
	for i := 0; i < auditLogWindow+5000; i++ {
		space.PublishSignal(EnrichedSignal{
			Ticker:      "KXT" + itoa(i%97),
			Action:      ActionActive,
			TrueProbYES: 0.5,
			Confidence:  0.5,
			UpdatedAt:   time.Now().UTC(),
		})
	}
	n := len(space.Snapshot()["audit_log"].([]AgentAuditEntry))
	if n != auditLogWindow {
		t.Fatalf("audit log = %d entries, want cap %d", n, auditLogWindow)
	}
	// The window must slide (keep the newest), not just truncate the tail.
	// The last published ticker should still be present among the newest.
	last := "KXT" + itoa((auditLogWindow+5000-1)%97)
	found := false
	for _, e := range space.Snapshot()["audit_log"].([]AgentAuditEntry) {
		if e.Ticker == last {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("newest entry %s dropped by the sliding window", last)
	}
}

// TestAuditClampOnReload: restoring a file with more audit entries than the
// window must clamp to the cap (keep the newest slice).
func TestAuditClampOnReload(t *testing.T) {
	path := t.TempDir() + "/space.json"
	// Simulate a stale file with a huge audit log via a direct SaveToFile.
	bloated := NewAgentSpace("")
	bloated.auditLog = make([]AgentAuditEntry, auditLogWindow+100)
	for i := range bloated.auditLog {
		bloated.auditLog[i] = AgentAuditEntry{Action: "X", Ticker: "KXT", Timestamp: time.Now().UTC()}
	}
	bloated.filePath = path
	if err := bloated.SaveToFile(); err != nil {
		t.Fatalf("save: %v", err)
	}

	restored := NewAgentSpace(path) // loadFromBytes clamps
	n := len(restored.Snapshot()["audit_log"].([]AgentAuditEntry))
	if n != auditLogWindow {
		t.Fatalf("restored audit log = %d entries, want cap %d", n, auditLogWindow)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [16]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
