package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"sync"
	"time"
)

// VectorRecord is one point in the betting vector database.
type VectorRecord struct {
	ID        string    `json:"id"`
	Ticker    string    `json:"ticker"`
	Series    string    `json:"series"`
	Category  string    `json:"category"`
	Vector    Vector    `json:"vector"`
	AskAtSnap float64   `json:"ask_at_snap"`
	Outcome   *float64  `json:"outcome,omitempty"` // 1 = YES settled, 0 = NO settled
	Proxy     *float64  `json:"proxy,omitempty"`   // forward-return label, 1 = ask rose
	Created   time.Time `json:"created"`
}

type SearchFilter struct {
	Ticker   string
	Series   string
	Category string
	Labeled  bool
	Before   time.Time // walk-forward: exclude any snapshot at or after this time
}

type SearchHit struct {
	Record   *VectorRecord
	Distance float64
}

// VectorStore is the pluggable contract. A pgvector/HNSW implementation can
// replace MemoryVectorStore without changing the inference agent.
type VectorStore interface {
	Insert(rec VectorRecord) error
	Search(q Vector, k int, f SearchFilter) []SearchHit
	Label(ticker string, outcome float64) int
	LabelProxy(ticker string, proxy float64) int
	All() []*VectorRecord
	Count() int
	Save(path string) error
	Load(path string) error
}

// MemoryVectorStore is an exact-cosine store with JSON persistence.
// Exact beats approximate here: the live set is small and kNN must be honest.
type MemoryVectorStore struct {
	mu      sync.RWMutex
	records []*VectorRecord
	seq     uint64
}

func NewMemoryVectorStore() *MemoryVectorStore {
	return &MemoryVectorStore{records: make([]*VectorRecord, 0, 4096)}
}

func (s *MemoryVectorStore) Insert(rec VectorRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	if rec.ID == "" {
		rec.ID = fmt.Sprintf("vec_%d", s.seq)
	}
	if rec.Created.IsZero() {
		rec.Created = time.Now().UTC()
	}
	cp := rec
	cp.Vector = append(Vector(nil), rec.Vector...)
	s.records = append(s.records, &cp)
	return nil
}

func (s *MemoryVectorStore) Search(q Vector, k int, f SearchFilter) []SearchHit {
	s.mu.RLock()
	defer s.mu.RUnlock()

	hits := make([]SearchHit, 0, len(s.records))
	for _, rec := range s.records {
		if f.Ticker != "" && rec.Ticker != f.Ticker {
			continue
		}
		if f.Series != "" && rec.Series != f.Series {
			continue
		}
		if f.Category != "" && rec.Category != f.Category {
			continue
		}
		if f.Labeled && rec.Outcome == nil && rec.Proxy == nil {
			continue
		}
		if !f.Before.IsZero() && !rec.Created.Before(f.Before) {
			continue
		}
		sim := Cosine(q, rec.Vector)
		hits = append(hits, SearchHit{Record: rec, Distance: 1.0 - sim})
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Distance < hits[j].Distance })
	if k > 0 && len(hits) > k {
		hits = hits[:k]
	}
	return hits
}

func (s *MemoryVectorStore) Label(ticker string, outcome float64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, rec := range s.records {
		if rec.Ticker == ticker {
			v := outcome
			rec.Outcome = &v
			n++
		}
	}
	return n
}

func (s *MemoryVectorStore) LabelProxy(ticker string, proxy float64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, rec := range s.records {
		if rec.Ticker == ticker && rec.Proxy == nil {
			v := proxy
			rec.Proxy = &v
			n++
		}
	}
	return n
}

func (s *MemoryVectorStore) All() []*VectorRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*VectorRecord, len(s.records))
	copy(out, s.records)
	return out
}

func (s *MemoryVectorStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.records)
}

func (s *MemoryVectorStore) Save(path string) error {
	s.mu.RLock()
	data, err := json.MarshalIndent(s.records, "", " ")
	s.mu.RUnlock()
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

func (s *MemoryVectorStore) Load(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var recs []*VectorRecord
	if err := json.Unmarshal(data, &recs); err != nil {
		return err
	}
	s.mu.Lock()
	s.records = recs
	s.seq = uint64(len(recs))
	s.mu.Unlock()
	return nil
}

// Platt scaling: fit p = sigmoid(a * knn + b) on labeled history.
type Platt struct {
	A float64 `json:"a"`
	B float64 `json:"b"`
}

func FitPlatt(records []*VectorRecord) Platt {
	// Work from at most the newest 2,000 labeled records. FitPlatt is intrinsically
	// pairwise, and older records add no useful live value beyond bounded history.
	labeled := make([]*VectorRecord, 0, len(records))
	for _, r := range records {
		if r.Outcome != nil || r.Proxy != nil {
			labeled = append(labeled, r)
		}
	}
	if len(labeled) > 2000 {
		labeled = labeled[len(labeled)-2000:]
	}
	var xs, ys []float64
	for _, r := range labeled {
		label := 0.0
		if r.Outcome != nil {
			label = *r.Outcome
		} else if r.Proxy != nil {
			label = *r.Proxy
		} else {
			continue
		}
		// Nearest-neighbour estimate from earlier labeled records only (walk-forward).
		var num, den float64
		for _, o := range labeled {
			if o == r || o.Outcome == nil && o.Proxy == nil || !o.Created.Before(r.Created) {
				continue
			}
			w := 1.0 / (1.0 + Cosine(r.Vector, o.Vector))
			ov := 0.0
			if o.Outcome != nil {
				ov = *o.Outcome
			} else if o.Proxy != nil {
				ov = *o.Proxy
			}
			num += w * ov
			den += w
		}
		if den <= 0 {
			continue
		}
		xs = append(xs, clamp(num/den, 0.001, 0.999))
		ys = append(ys, label)
	}
	if len(xs) < 8 {
		return Platt{A: 1, B: 0}
	}

	a, b := 1.0, 0.0
	for iter := 0; iter < 500; iter++ {
		ga, gb := 0.0, 0.0
		for i, x := range xs {
			z := a*logit(x) + b
			p := 1.0 / (1.0 + expNeg(z))
			e := p - ys[i]
			ga += e * logit(x)
			gb += e
		}
		a -= 0.01 * ga / float64(len(xs))
		b -= 0.01 * gb / float64(len(xs))
	}
	return Platt{A: a, B: b}
}

func (p Platt) Apply(x float64) float64 {
	z := p.A*logit(clamp(x, 0.001, 0.999)) + p.B
	return 1.0 / (1.0 + expNeg(z))
}

func logit(p float64) float64 {
	p = clamp(p, 1e-6, 1-1e-6)
	return math.Log(p / (1 - p))
}

func expNeg(z float64) float64 { return math.Exp(-z) }
