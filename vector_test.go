package main

import (
	"math"
	"testing"
	"time"
)

func TestEmbedLengthAndNormalization(t *testing.T) {
	v := EmbedMarket(EmbedInput{
		Ticker: "KXBTC1M-TEST", Series: "KXBTC1M", Category: "crypto", Source: "coinbase_ws",
		YesBid: 0.5, NoBid: 0.4, YesAsk: 0.6, NoAsk: 0.5,
		YesDepth: 200, NoDepth: 100, HoursToClose: 0.5,
		TrueProbYES: 0.7, Confidence: 0.9, ObservedValue: 49000, Strike: 49000,
		Price: 0.6, Text: "BTC above strike at close",
	})
	if len(v) != VectorDim {
		t.Fatalf("expected dim %d, got %d", VectorDim, len(v))
	}
	sum := 0.0
	for _, x := range v {
		sum += x * x
	}
	if math.Abs(sum-1.0) > 1e-6 {
		t.Fatalf("vector not unit length: %.6f", sum)
	}
	if v[20] <= 0 || v[21] != 0 || v[22] != 0 || v[23] != 0 {
		t.Fatalf("crypto one-hot missing at index 20: %+v", v[20:24])
	}
}

func TestVectorStoreSearchAndLabel(t *testing.T) {
	s := NewMemoryVectorStore()

	base := EmbedMarket(EmbedInput{Ticker: "A", Series: "S", Category: "crypto", YesAsk: 0.5, Text: "alpha"})
	near := EmbedMarket(EmbedInput{Ticker: "B", Series: "S", Category: "crypto", YesAsk: 0.51, Text: "alpha"})
	far := EmbedMarket(EmbedInput{Ticker: "C", Series: "OTHER", Category: "weather", YesAsk: 0.95, Text: "storm"})

	_ = s.Insert(VectorRecord{Ticker: "A", Series: "S", Category: "crypto", Vector: base, Created: time.Now().Add(-3 * time.Minute)})
	_ = s.Insert(VectorRecord{Ticker: "B", Series: "S", Category: "crypto", Vector: near, Created: time.Now().Add(-2 * time.Minute)})
	_ = s.Insert(VectorRecord{Ticker: "C", Series: "OTHER", Category: "weather", Vector: far, Created: time.Now().Add(-time.Minute)})

	if s.Count() != 3 {
		t.Fatalf("expected 3 records, got %d", s.Count())
	}

	hits := s.Search(base, 2, SearchFilter{Series: "S", Before: time.Now()})
	if len(hits) != 2 {
		t.Fatalf("expected 2 same-series hits, got %d", len(hits))
	}
	if hits[0].Record.Ticker != "A" && hits[0].Record.Ticker != "B" {
		t.Fatalf("nearest neighbour outside series: %s", hits[0].Record.Ticker)
	}

	n := s.Label("B", 1.0)
	if n != 1 {
		t.Fatalf("expected 1 labeled record, got %d", n)
	}
	labeled := s.Search(base, 10, SearchFilter{Labeled: true, Before: time.Now()})
	if len(labeled) != 1 || labeled[0].Record.Ticker != "B" {
		t.Fatalf("label filter broken: %+v", labeled)
	}
}

func TestBrierScoreWalkForward(t *testing.T) {
	s := NewMemoryVectorStore()
	now := time.Now().UTC()
	for i := 0; i < 12; i++ {
		label := 0.0
		if i%2 == 0 {
			label = 1.0
		}
		v := EmbedMarket(EmbedInput{Ticker: "A", Series: "S", Category: "crypto", YesAsk: 0.4 + float64(i)*0.01, Text: "sample"})
		_ = s.Insert(VectorRecord{
			Ticker: "A", Series: "S", Category: "crypto", Vector: v,
			Outcome: &label, Created: now.Add(time.Duration(i) * time.Minute),
		})
	}
	score, n := BrierScore(s)
	if n <= 0 {
		t.Fatalf("expected held-out samples")
	}
	if score < 0 || score > 1 {
		t.Fatalf("Brier outside [0,1]: %.4f", score)
	}
}

func TestInferenceAgentPublishesVectorSignal(t *testing.T) {
	space := NewAgentSpace("")
	store := NewMemoryVectorStore()

	now := time.Now().UTC()
	// Seed labeled analogues with YES outcomes.
	for i := 0; i < 10; i++ {
		label := 1.0
		v := EmbedMarket(EmbedInput{Ticker: "KXTEST-1", Series: "KXTEST", Category: "crypto", Source: "coinbase_ws", YesAsk: 0.5, TrueProbYES: 0.8, Text: "analogue"})
		_ = store.Insert(VectorRecord{
			Ticker: "KXTEST-1", Series: "KXTEST", Category: "crypto", Vector: v,
			Outcome: &label, Created: now.Add(time.Duration(i-20) * time.Minute),
		})
	}

	sig := EnrichedSignal{
		Ticker: "KXTEST-1", Series: "KXTEST", Category: "crypto", Source: "coinbase_ws",
		TrueProbYES: 0.8, Confidence: 0.9, FairPriceYES: 0.5,
		ObservedValue: 100, StrikeValue: 100, Action: ActionActive,
		ExpiresAt: now.Add(time.Hour),
	}
	space.PublishSignal(sig)

	agent := NewInferenceAgent(space, store, InferenceOpts{K: 10, MinEdge: 0.02, MinNeighbors: 2, Interval: time.Second})
	agent.Step()

	got, ok := space.GetSignal("KXTEST-1")
	if !ok {
		t.Fatalf("expected signal after inference step")
	}
	if got.Source != "vector_knn" {
		t.Fatalf("expected vector_knn source, got %s", got.Source)
	}
	if store.Count() < 11 {
		t.Fatalf("expected snapshot inserted, got %d vectors", store.Count())
	}
}

func TestHnswStoreBasic(t *testing.T) {
	s, err := NewHnswVectorStore(1024, 16, 100, 32)
	if err != nil {
		t.Fatalf("hnsw init: %v", err)
	}
	defer s.Close()

	v1 := EmbedMarket(EmbedInput{Ticker: "A", Series: "S", Category: "crypto", YesAsk: 0.5, Text: "alpha"})
	v2 := EmbedMarket(EmbedInput{Ticker: "B", Series: "S", Category: "crypto", YesAsk: 0.95, Text: "storm"})
	_ = s.Insert(VectorRecord{Ticker: "A", Series: "S", Category: "crypto", Vector: v1, Created: time.Now().Add(-2 * time.Minute)})
	_ = s.Insert(VectorRecord{Ticker: "B", Series: "S", Category: "crypto", Vector: v2, Created: time.Now().Add(-time.Minute)})

	hits := s.Search(v1, 2, SearchFilter{Before: time.Now()})
	if len(hits) < 1 {
		t.Fatalf("expected hits")
	}
	if hits[0].Distance > 0.15 {
		t.Fatalf("expected near-identical top hit, got distance %.3f", hits[0].Distance)
	}
	if n := s.Label("A", 1); n != 1 {
		t.Fatalf("expected 1 labeled record, got %d", n)
	}
	labeled := s.Search(v1, 10, SearchFilter{Labeled: true, Before: time.Now()})
	if len(labeled) == 0 || labeled[0].Record.Ticker != "A" {
		t.Fatalf("label filter broken: %+v", labeled)
	}
}

func TestHnswPersistence(t *testing.T) {
	path := t.TempDir() + "/hnsw.json"
	s, _ := NewHnswVectorStore(1024, 16, 100, 32)
	v := EmbedMarket(EmbedInput{Ticker: "A", Series: "S", Category: "crypto", YesAsk: 0.5, Text: "alpha"})
	_ = s.Insert(VectorRecord{Ticker: "A", Series: "S", Category: "crypto", Vector: v, Created: time.Now()})
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, _ := NewHnswVectorStore(1024, 16, 100, 32)
	defer s2.Close()
	if err := s2.Load(path); err != nil {
		t.Fatal(err)
	}
	if s2.Count() != 1 {
		t.Fatalf("expected 1 restored record, got %d", s2.Count())
	}
	hits := s2.Search(v, 1, SearchFilter{})
	if len(hits) == 0 || hits[0].Distance > 0.05 {
		t.Fatalf("restored index search broken: %+v", hits)
	}
}
