package main

import (
	"fmt"
	"sort"
)

// runLabelAudit reports vector store label quality: settled outcomes vs proxy
// labels, outcome distribution, and honest walk-forward Brier on settled-only
// data alongside the mixed-label number.
func runLabelAudit(storePath string) {
	store := NewMemoryVectorStore()
	if err := store.Load(storePath); err != nil {
		fmt.Printf("audit: load %s: %v\n", storePath, err)
		return
	}

	all := store.All()
	var settled, proxy, unlabeled int
	var yes, no int
	var proxYes, proxNo int
	settledOnly := NewMemoryVectorStore()

	for _, r := range all {
		switch {
		case r.Outcome != nil:
			settled++
			cp := *r
			cp.Vector = append(Vector(nil), r.Vector...)
			_ = settledOnly.Insert(cp)
			if *r.Outcome > 0.5 {
				yes++
			} else {
				no++
			}
		case r.Proxy != nil:
			proxy++
			if *r.Proxy > 0.5 {
				proxYes++
			} else {
				proxNo++
			}
		default:
			unlabeled++
		}
	}

	mixedBrier, mixedN := BrierScore(store)
	settledBrier, settledN := BrierScore(settledOnly)

	fmt.Println("=== VECTOR STORE LABEL AUDIT ===")
	fmt.Printf("Path:            %s\n", storePath)
	fmt.Printf("Total records:   %d\n", len(all))
	fmt.Printf("Settled:         %d (YES=%d NO=%d)\n", settled, yes, no)
	fmt.Printf("Proxy labels:    %d (rise=%d fall=%d)\n", proxy, proxYes, proxNo)
	fmt.Printf("Unlabeled stubs: %d\n", unlabeled)
	fmt.Printf("Settled share:   %.1f%%\n", pct(settled, len(all)))
	fmt.Println()
	fmt.Printf("Mixed-label walk-forward Brier (capped 2000):  %.4f over %d held-out\n", mixedBrier, mixedN)
	fmt.Printf("Settled-only walk-forward Brier (capped 2000): %.4f over %d held-out\n", settledBrier, settledN)

	// Uncapped full-history evaluation: the honest number.
	fullBrier, fullN := brierUncapped(settledOnly)
	fmt.Printf("Settled-only walk-forward Brier (FULL HISTORY): %.4f over %d held-out\n", fullBrier, fullN)
	fmt.Println("Coin-flip baseline: 0.2500")
}

// brierUncapped mirrors BrierScore but evaluates over the entire labeled
// history with no record cap. Expensive (O(n^2)) — audit-only.
func brierUncapped(store VectorStore) (float64, int) {
	all := store.All()
	labeled := make([]*VectorRecord, 0, len(all))
	for _, r := range all {
		if r.Outcome != nil || r.Proxy != nil {
			labeled = append(labeled, r)
		}
	}
	if len(labeled) < 4 {
		return 0, 0
	}
	sortRecordsByTime(labeled)
	cut := len(labeled) * 4 / 5
	train, test := labeled[:cut], labeled[cut:]
	p := FitPlatt(train)
	sum := 0.0
	for _, r := range test {
		label := 0.0
		if r.Outcome != nil {
			label = *r.Outcome
		} else if r.Proxy != nil {
			label = *r.Proxy
		}
		var num, den float64
		for _, t := range train {
			w := 1.0 / (1.0 + Cosine(r.Vector, t.Vector))
			tv := 0.0
			if t.Outcome != nil {
				tv = *t.Outcome
			} else if t.Proxy != nil {
				tv = *t.Proxy
			}
			num += w * tv
			den += w
		}
		if den > 0 {
			err := p.Apply(num/den) - label
			sum += err * err
		}
	}
	return sum / float64(len(test)), len(test)
}

// newestSeries prints per-series label counts for the newest N series.
func newestSeries(recs []*VectorRecord, n int) []string {
	counts := map[string][3]int{}
	for _, r := range recs {
		c := counts[r.Series]
		if r.Outcome != nil {
			c[0]++
		} else if r.Proxy != nil {
			c[1]++
		} else {
			c[2]++
		}
		counts[r.Series] = c
	}
	type se struct {
		name string
		c    [3]int
	}
	var list []se
	for k, v := range counts {
		list = append(list, se{k, v})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].c[0] > list[j].c[0] })
	if len(list) > n {
		list = list[:n]
	}
	var out []string
	for _, s := range list {
		out = append(out, fmt.Sprintf("  %-30s settled=%d proxy=%d stub=%d", s.name, s.c[0], s.c[1], s.c[2]))
	}
	return out
}

func pct(part, total int) float64 {
	if total == 0 {
		return 0
	}
	return 100 * float64(part) / float64(total)
}
