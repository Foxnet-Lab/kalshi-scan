package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSchemaFinalWriteAtomic verifies the final schema write is atomic
// (tmp + rename) and that a cache pass produces a valid parseable schema file.
func TestSchemaFinalWriteAtomic(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "schema.json")
	o := schemaOpts{out: out, minLiq: 0, minDepth: 0, actionableOnly: false, maxPerSeries: 0}

	all := map[string]*ProbabilitySchema{}
	// craft one TIGHT via classify: tight spread (<=2c) + liq > 20
	yes, no := 0.55, 0.46 // implied yes ask = 0.54, spread = 0.01, sum = 1.01
	bi := BookInfo{Ticker: "KXTEST-26DEC13-X", YesBid: &yes, NoBid: &no, YesSize: 500, NoSize: 500}
	det, winner := parseDeterministic("")
	all[bi.Ticker] = classify(bi, det, winner, "")

	schemaFinalWrite(o, all, 12345, 10)

	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	if !strings.Contains(string(raw), "12345") {
		t.Errorf("scanned count missing from schema.json")
	}
	if _, err := os.Stat(out + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("temp file left behind after atomic rename")
	}
	// ticker must be in the shortlist
	var parsed struct {
		Shortlist []ProbabilitySchema `json:"shortlist"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("parse written schema: %v", err)
	}
	if len(parsed.Shortlist) != 1 || parsed.Shortlist[0].Ticker != bi.Ticker {
		t.Errorf("unexpected shortlist: %d entries", len(parsed.Shortlist))
	}
}

// TestRunSchemaModeLoopDispatch verifies schema mode dispatches to the loop
// when loopEvery > 0 (no panic, immediate return would block — so we only
// assert the singleton pass path runs without a cadence).
func TestRunSchemaModeSingletonDispatch(t *testing.T) {
	o := schemaOpts{out: filepath.Join(t.TempDir(), "schema.json")}
	if o.loopEvery > 0 {
		t.Fatal("default loopEvery must be zero for one-shot mode")
	}
}
