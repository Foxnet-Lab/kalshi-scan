package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestNormalizedFeedObservationRoundTrip(t *testing.T) {
	space := NewAgentSpace("")
	obs := FeedObservation{
		FeedID:    FeedCoinbaseWS,
		Key:       "BTC",
		Value:     49000.71,
		Secondary: 49000.99,
		Text:      "bid=49000.70",
		Timestamp: time.Now().UTC(),
	}
	space.SetObservation(obs)

	got, ok := space.GetObservation(FeedCoinbaseWS, "BTC")
	if !ok {
		t.Fatalf("expected observation in shared agent space")
	}
	if got.Value != 49000.71 || got.Secondary != 49000.99 {
		t.Fatalf("bad observation values: %+v", got)
	}
	if len(space.GetAllObservations()) != 1 {
		t.Fatalf("expected 1 observation")
	}

	snap := space.Snapshot()
	if _, ok := snap["observations"]; !ok {
		t.Fatalf("snapshot missing observations")
	}
}

func TestKrakenWSMixedTypeFrameParsing(t *testing.T) {
	// Kraken sends [channelID, {a:[price, count, vol], ...}, pair] where
	// count is a JSON number, not a string. Must parse first element as string.
	frame := []byte(`[119930888,{"a":["48978.40000",0,"0.00987288"],"b":["48978.30000",0,"0.27666819"],"c":["48978.30000","0.00001353"],"v":["847.52","8969.47"],"p":["49317.84","49724.39"],"t":[19116,178572],"l":["48733.60","46998.30"],"h":["50428.10","51077.80"],"o":["50428.10","47009.20"]},"XBT/USD"]`)

	var arr []json.RawMessage
	if err := json.Unmarshal(frame, &arr); err != nil || len(arr) < 2 {
		t.Fatalf("frame unmarshal: %v", err)
	}
	var d struct {
		A []json.RawMessage `json:"a"`
		C []json.RawMessage `json:"c"`
	}
	if err := json.Unmarshal(arr[1], &d); err != nil {
		t.Fatalf("ticker unmarshal: %v", err)
	}
	var cStr, aStr string
	if json.Unmarshal(d.C[0], &cStr) != nil || json.Unmarshal(d.A[0], &aStr) != nil {
		t.Fatalf("mixed-type element parse failed: c=%s a=%s", d.C[0], d.A[0])
	}
	if cStr != "48978.30000" || aStr != "48978.40000" {
		t.Fatalf("bad prices: c=%s a=%s", cStr, aStr)
	}
}

func TestFeedSignalDerivationAndPull(t *testing.T) {
	space := NewAgentSpace("")
	hub := NewFeedHub(space)

	target := TargetMarket{
		Ticker:    "KXFEES-MEMPOOL",
		Series:    "KXFEES",
		Category:  "fees",
		Feed:      FeedMempool,
		FeedKey:   "BTC",
		Strike:    3,
		CloseTime: time.Now().UTC().Add(time.Hour),
	}
	hub.AddTarget(target)

	// Fee below strike -> NO favored.
	obs := FeedObservation{FeedID: FeedMempool, Key: "BTC", Value: 1, Secondary: 1, Text: "recommended"}
	hub.deriveAndPublish(target, obs)

	sig, ok := space.GetSignal(target.Ticker)
	if !ok {
		t.Fatalf("expected derived signal")
	}
	if sig.Source != FeedMempool || sig.Action != ActionActive {
		t.Fatalf("bad signal: %+v", sig)
	}
	if sig.TargetSide != "no" {
		t.Fatalf("expected target side no, got %s", sig.TargetSide)
	}

	// Fee spikes above strike -> reversal -> PULL.
	hub.deriveAndPublish(target, FeedObservation{FeedID: FeedMempool, Key: "BTC", Value: 9, Text: "spike"})
	got, _ := space.GetSignal(target.Ticker)
	if got.Action != ActionPull {
		t.Fatalf("expected PULL after strike crossing, got %s", got.Action)
	}
	if !strings.Contains(got.Rationale, "crossed strike") {
		t.Fatalf("expected crossing rationale, got %s", got.Rationale)
	}
}

func TestSigmoidOrdering(t *testing.T) {
	if !(sigmoid(-10) < sigmoid(0) && sigmoid(0) < sigmoid(10)) {
		t.Fatalf("sigmoid not monotonic")
	}
	if sigmoid(100) != 1.0 || sigmoid(-100) != 0.0 {
		t.Fatalf("sigmoid clamp broken")
	}
}
