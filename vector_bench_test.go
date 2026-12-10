package main

import (
	"fmt"
	"math/rand"
	"testing"
	"time"
)

// BenchmarkVectorSearch measures real local kNN latency at increasing corpus size.
func BenchmarkVectorSearch(b *testing.B) {
	for _, n := range []int{1000, 10000, 100000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			s := NewMemoryVectorStore()
			rng := rand.New(rand.NewSource(42))
			now := time.Now().UTC()
			for i := 0; i < n; i++ {
				v := make(Vector, VectorDim)
				var sum float64
				for j := range v {
					v[j] = rng.Float64()*2 - 1
					sum += v[j] * v[j]
				}
				inv := 1.0 / sqrtLocal(sum)
				for j := range v {
					v[j] *= inv
				}
				_ = s.Insert(VectorRecord{
					Ticker: fmt.Sprintf("KX-%d", i%50), Series: fmt.Sprintf("S%d", i%7),
					Category: "crypto", Vector: v, Created: now.Add(-time.Duration(i) * time.Second),
				})
			}
			q := s.All()[0].Vector
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				hits := s.Search(q, 50, SearchFilter{Before: now.Add(time.Second)})
				if len(hits) == 0 {
					b.Fatal("no hits")
				}
			}
		})
	}
}

func sqrtLocal(x float64) float64 {
	if x <= 0 {
		return 1
	}
	z := x
	for i := 0; i < 12; i++ {
		z = 0.5 * (z + x/z)
	}
	return z
}

// BenchmarkHnswSearch measures the in-process HNSW index on the same corpus.
func BenchmarkHnswSearch(b *testing.B) {
	for _, n := range []int{1000, 10000, 100000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			s, err := NewHnswVectorStore(n*2, 16, 200, 64)
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			rng := rand.New(rand.NewSource(42))
			now := time.Now().UTC()
			for i := 0; i < n; i++ {
				v := make(Vector, VectorDim)
				var sum float64
				for j := range v {
					v[j] = rng.Float64()*2 - 1
					sum += v[j] * v[j]
				}
				inv := 1.0 / sqrtLocal(sum)
				for j := range v {
					v[j] *= inv
				}
				_ = s.Insert(VectorRecord{
					Ticker: fmt.Sprintf("KX-%d", i%50), Series: fmt.Sprintf("S%d", i%7),
					Category: "crypto", Vector: v, Created: now.Add(-time.Duration(i) * time.Second),
				})
			}
			q := s.All()[0].Vector
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				hits := s.Search(q, 50, SearchFilter{Before: now.Add(time.Second)})
				if len(hits) == 0 {
					b.Fatal("no hits")
				}
			}
		})
	}
}

// BenchmarkHnswEfSearch measures the recall/latency cost of efSearch on one 100k index.
func BenchmarkHnswEfSearch(b *testing.B) {
	s, err := NewHnswVectorStore(200000, 16, 200, 64)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	rng := rand.New(rand.NewSource(7))
	now := time.Now().UTC()
	for i := 0; i < 100000; i++ {
		v := make(Vector, VectorDim)
		var sum float64
		for j := range v {
			v[j] = rng.Float64()*2 - 1
			sum += v[j] * v[j]
		}
		inv := 1.0 / sqrtLocal(sum)
		for j := range v {
			v[j] *= inv
		}
		_ = s.Insert(VectorRecord{Ticker: fmt.Sprintf("KX-%d", i), Vector: v, Created: now.Add(-time.Duration(i) * time.Second)})
	}
	q := s.All()[0].Vector
	for _, ef := range []int{64, 128, 256, 512} {
		b.Run(fmt.Sprintf("ef=%d", ef), func(b *testing.B) {
			s.SetEf(ef)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				hits := s.Search(q, 50, SearchFilter{})
				if len(hits) == 0 {
					b.Fatal("no hits")
				}
			}
		})
	}
}
