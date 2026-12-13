package main

import (
	"path/filepath"
	"testing"
	"time"
)

// TestAgentSpaceRestoresOrdersAndLedger: a restart must resume orders, signals,
// and the ledger baseline so the dashboard doesn't reset to zero.
func TestAgentSpaceRestoresOrdersAndLedger(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "space.json")

	s1 := NewAgentSpace(path)
	s1.TrackOrder(&ManagedOrder{
		OrderID: "real-1", Ticker: "KXT-1", Status: "FILLED", Count: 2, FillCount: 2, PlacedAt: time.Now().UTC(),
	})
	s1.TrackOrder(&ManagedOrder{
		OrderID: "real-2", Ticker: "KXT-2", Status: "RESTING", Count: 3, FillCount: 0, PlacedAt: time.Now().UTC(),
	})
	s1.PublishSignal(EnrichedSignal{Ticker: "KXT-1", TrueProbYES: 0.8, Confidence: 0.7, Action: ActionActive})
	s1.UpdateLedger(22.0, 3.0, 1)
	if err := s1.SaveToFile(); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Simulate restart: new space from the same file.
	s2 := NewAgentSpace(path)
	if n := len(s2.GetAllOrders()); n != 2 {
		t.Fatalf("expected 2 restored orders, got %d", n)
	}
	held := s2.GetHeldContracts("KXT-1")
	if held != 2 {
		t.Fatalf("expected 2 held contracts restored, got %v", held)
	}
	active := s2.GetActiveOrdersForTicker("KXT-2")
	if len(active) != 1 || active[0].Status != "RESTING" {
		t.Fatalf("expected restored RESTING order for KXT-2, got %v", len(active))
	}
	if _, ok := s2.GetSignal("KXT-1"); !ok {
		t.Fatal("expected restored signal")
	}
	led := s2.GetLedger()
	if led.StartBalance != 22.0 || led.Balance != 22.0 || led.SessionStart.IsZero() {
		t.Fatalf("expected restored ledger baseline, got %+v", led)
	}
}

// TestTUICountersResumeFromRestoredState: NewTUI must seed placed/filled from
// the restored order set instead of starting at zero.
func TestTUICountersResumeFromRestoredState(t *testing.T) {
	space := NewAgentSpace("")
	space.TrackOrder(&ManagedOrder{OrderID: "a", Ticker: "KXA", Status: "FILLED", Count: 1, FillCount: 1})
	space.TrackOrder(&ManagedOrder{OrderID: "b", Ticker: "KXB", Status: "RESTING", Count: 1, FillCount: 0})
	space.TrackOrder(&ManagedOrder{OrderID: "c", Ticker: "KXC", Status: "CANCELLED", Count: 1, FillCount: 0})

	tui := NewTUI(space, nil, false)
	if tui.placed != 2 { // a (filled) + b (resting); c is cancelled -> pulled
		t.Fatalf("expected placed=2 from restored orders, got %d", tui.placed)
	}
	if tui.filled != 1 {
		t.Fatalf("expected filled=1, got %d", tui.filled)
	}
	if tui.pulled != 1 {
		t.Fatalf("expected pulled=1 (cancelled), got %d", tui.pulled)
	}
}
