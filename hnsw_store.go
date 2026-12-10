package main

/*
#cgo CXXFLAGS: -std=c++11 -O3 -DNDEBUG -I${SRCDIR}/cgo
#cgo LDFLAGS: -lstdc++
#include "hnsw_shim.h"
#include <stdlib.h>
*/
import "C"

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"unsafe"
)

// HnswVectorStore is an in-process HNSW index (hnswlib, Apache-2.0).
// No server, no network hop, no serialization on the query path.
// Vectors are L2-normalized so inner product == cosine similarity.
type HnswVectorStore struct {
	mu             sync.RWMutex
	idx            unsafe.Pointer
	records        []*VectorRecord
	maxElements    int
	m              int
	efConstruction int
	efSearch       int
	path           string
}

// NewHnswVectorStore builds the index. capacity should exceed expected vector count.
func NewHnswVectorStore(capacity, m, efConstruction, efSearch int) (*HnswVectorStore, error) {
	if capacity < 1024 {
		capacity = 1024
	}
	if m <= 0 {
		m = 16
	}
	if efConstruction <= 0 {
		efConstruction = 200
	}
	if efSearch <= 0 {
		efSearch = 64
	}
	p := C.hh_hnsw_new(C.int(VectorDim), C.size_t(capacity), C.int(m), C.int(efConstruction))
	if p == nil {
		return nil, fmt.Errorf("hnsw index init failed")
	}
	return &HnswVectorStore{
		idx:            p,
		maxElements:    capacity,
		m:              m,
		efConstruction: efConstruction,
		efSearch:       efSearch,
		records:        make([]*VectorRecord, 0, capacity),
	}, nil
}

func toFloat32(v Vector) []C.float {
	out := make([]C.float, len(v))
	for i, x := range v {
		out[i] = C.float(x)
	}
	return out
}

func (s *HnswVectorStore) Insert(rec VectorRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.records) >= s.maxElements {
		if s.maxElements >= 50000 {
			// Do not grow forever. Drop the oldest 10% and rebuild from live history.
			keep := s.records[len(s.records)-45000:]
			s.records = append([]*VectorRecord(nil), keep...)
			s.rebuildLocked(50000)
		} else {
			s.rebuildLocked(s.maxElements * 2)
		}
	}
	cp := rec
	cp.Vector = append(Vector(nil), rec.Vector...)
	s.records = append(s.records, &cp)

	buf := toFloat32(cp.Vector)
	label := C.size_t(len(s.records) - 1)
	rc := C.hh_hnsw_add(s.idx, &buf[0], label)
	if rc != 0 {
		return fmt.Errorf("hnsw add failed for %s", rec.Ticker)
	}
	return nil
}

func (s *HnswVectorStore) rebuildLocked(newCap int) {
	C.hh_hnsw_free(s.idx)
	p := C.hh_hnsw_new(C.int(VectorDim), C.size_t(newCap), C.int(s.m), C.int(s.efConstruction))
	s.idx = p
	s.maxElements = newCap
	for i, r := range s.records {
		buf := toFloat32(r.Vector)
		_ = C.hh_hnsw_add(s.idx, &buf[0], C.size_t(i))
	}
}

func (s *HnswVectorStore) Search(q Vector, k int, f SearchFilter) []SearchHit {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.records) == 0 || k <= 0 {
		return nil
	}

	// Overfetch because the graph has no knowledge of our metadata filters.
	fetch := k * 8
	if fetch > len(s.records) {
		fetch = len(s.records)
	}
	buf := toFloat32(q)
	labels := make([]C.ulonglong, fetch)
	scores := make([]C.float, fetch)

	n := int(C.hh_hnsw_search(s.idx, &buf[0], C.int(fetch), C.int(s.efSearch), &labels[0], &scores[0]))
	hits := make([]SearchHit, 0, n)
	for i := 0; i < n; i++ {
		li := int(labels[i])
		if li < 0 || li >= len(s.records) {
			continue
		}
		rec := s.records[li]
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
		// hnswlib InnerProductSpace returns 1-dot as its (minimized) distance.
		hits = append(hits, SearchHit{Record: rec, Distance: float64(scores[i])})
	}
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits
}

func (s *HnswVectorStore) Label(ticker string, outcome float64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.records {
		if r.Ticker == ticker {
			v := outcome
			r.Outcome = &v
			n++
		}
	}
	return n
}

func (s *HnswVectorStore) LabelProxy(ticker string, proxy float64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.records {
		if r.Ticker == ticker && r.Proxy == nil {
			v := proxy
			r.Proxy = &v
			n++
		}
	}
	return n
}

func (s *HnswVectorStore) All() []*VectorRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*VectorRecord, len(s.records))
	copy(out, s.records)
	return out
}

func (s *HnswVectorStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.records)
}

func (s *HnswVectorStore) Save(path string) error {
	s.mu.RLock()
	data, err := json.MarshalIndent(s.records, "", " ")
	s.mu.RUnlock()
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

func (s *HnswVectorStore) Load(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var recs []*VectorRecord
	if err := json.Unmarshal(data, &recs); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = nil
	need := len(recs) * 2
	if need < 1024 {
		need = 1024
	}
	s.rebuildLocked(need)
	for _, r := range recs {
		cp := *r
		cp.Vector = append(Vector(nil), r.Vector...)
		s.records = append(s.records, &cp)
	}
	for i, r := range s.records {
		buf := toFloat32(r.Vector)
		_ = C.hh_hnsw_add(s.idx, &buf[0], C.size_t(i))
	}
	return nil
}

func (s *HnswVectorStore) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.idx != nil {
		C.hh_hnsw_free(s.idx)
		s.idx = nil
	}
}

// SetEf adjusts the query-time search breadth at runtime. Higher ef = better
// recall, higher latency. Safe to call while the store is in use.
func (s *HnswVectorStore) SetEf(ef int) {
	if ef <= 0 {
		return
	}
	s.mu.Lock()
	s.efSearch = ef
	s.mu.Unlock()
}
