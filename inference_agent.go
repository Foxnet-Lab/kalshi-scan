package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"time"
)

// InferenceAgent turns the shared agent space into a vector database and runs
// weighted-kNN inference over past states. It publishes its own signals back
// into the same space as Source="vector_knn".
type InferenceAgent struct {
	space        *AgentSpace
	store        VectorStore
	k            int
	tau          float64
	minEdge      float64
	minNeighbors int
	// minLabeledNeighbors: tradeable signals require this many analogues with
	// real labels (settled outcomes or verified proxies). Unlabeled stubs don't count.
	minLabeledNeighbors int
	interval            time.Duration
	path                string
	lastPrice           map[string]float64
	lastSnap            map[string]time.Time
	platt               Platt
	steps               int
	// lastEmbedLog throttles the [EMBEDDER] agent-page feed (~1 line / 5s).
	lastEmbedLog time.Time
}

type InferenceOpts struct {
	K                   int
	Tau                 float64
	MinEdge             float64
	MinNeighbors        int
	MinLabeledNeighbors int
	Interval            time.Duration
	StorePath           string
}

func NewInferenceAgent(space *AgentSpace, store VectorStore, o InferenceOpts) *InferenceAgent {
	if o.K <= 0 {
		o.K = 50
	}
	if o.Tau <= 0 {
		o.Tau = 0.05
	}
	if o.MinNeighbors <= 0 {
		o.MinNeighbors = 3
	}
	if o.MinLabeledNeighbors <= 0 {
		o.MinLabeledNeighbors = 10 // conservative default: needs real settled history
	}
	if o.Interval <= 0 {
		o.Interval = 2 * time.Second
	}
	if o.MinEdge <= 0 {
		o.MinEdge = 0.04
	}
	a := &InferenceAgent{
		space:               space,
		store:               store,
		k:                   o.K,
		tau:                 o.Tau,
		minEdge:             o.MinEdge,
		minNeighbors:        o.MinNeighbors,
		minLabeledNeighbors: o.MinLabeledNeighbors,
		interval:            o.Interval,
		path:                o.StorePath,
		lastPrice:           make(map[string]float64),
		lastSnap:            make(map[string]time.Time),
		platt:               Platt{A: 1, B: 0},
	}
	if o.StorePath != "" {
		_ = store.Load(o.StorePath)
	}
	return a
}

func (a *InferenceAgent) Run(ctx context.Context) {
	tkr := time.NewTicker(a.interval)
	defer tkr.Stop()
	a.Step()
	for {
		select {
		case <-ctx.Done():
			if a.path != "" {
				_ = a.store.Save(a.path)
			}
			return
		case <-tkr.C:
			a.Step()
		}
	}
}

// Step collects snapshots, stamps proxy labels, fits calibration, and infers.
func (a *InferenceAgent) Step() {
	a.steps++
	signals := a.space.GetAllSignals()
	now := time.Now().UTC()

	for _, sig := range signals {
		price := sig.FairPriceYES
		yesBid, noBid, yesAsk, noAsk, yesDepth, noDepth := 0.0, 0.0, price, 1.0-price, 0.0, 0.0
		if book, ok := a.space.GetBook(sig.Ticker); ok {
			if book.YesBid != nil {
				yesBid = *book.YesBid
			}
			if book.NoBid != nil {
				noBid = *book.NoBid
			}
			if book.YesAsk != nil {
				yesAsk = *book.YesAsk
				price = *book.YesAsk
			}
			if book.NoAsk != nil {
				noAsk = *book.NoAsk
			}
			yesDepth, noDepth = book.YesDepth, book.NoDepth
		}

		// Proxy label BEFORE writing the new snapshot: did the last snapshot's ask rise?
		// GATING RULE: a snapshot may only be proxy-labeled after its market's close
		// time has passed. Labeling a live snapshot against the next tick is
		// self-fulfilling garbage: static books never "rise", so every proxy
		// becomes 0 and the kNN collapses to a permanent NO prior that fights
		// authoritative signals. No close time = never proxy-label.
		if prev, ok := a.lastPrice[sig.Ticker]; ok && price > 0 && prev > 0 {
			if !sig.ExpiresAt.IsZero() && now.After(sig.ExpiresAt) {
				proxy := 0.0
				if price > prev {
					proxy = 1.0
				}
				a.store.LabelProxy(sig.Ticker, proxy)
			}
		}
		a.lastPrice[sig.Ticker] = price

		// Snapshot at most once per 15 seconds. This retains intraday history
		// while preventing unbounded 29k+ vector growth and HNSW rebuild pressure.
		if last, ok := a.lastSnap[sig.Ticker]; ok && now.Sub(last) < 15*time.Second {
			continue
		}
		a.lastSnap[sig.Ticker] = now

		// EMBEDDER row feed: one throttled line per 5s (agent page streams live
		// embedding activity without flooding on thousands of markets).
		if time.Since(a.lastEmbedLog) > 5*time.Second {
			a.lastEmbedLog = time.Now()
			fmt.Fprintf(os.Stderr, "[EMBEDDER] snapshot %s src=%s bid=%.3f ask=%.3f depth=%.0f\n",
				sig.Ticker, sig.Source, yesBid, yesAsk, yesDepth+noDepth)
		}

		hours := 1.0
		if !sig.ExpiresAt.IsZero() {
			hours = math.Max(0.02, sig.ExpiresAt.Sub(now).Hours())
		}

		vector := EmbedMarket(EmbedInput{
			Ticker:        sig.Ticker,
			Series:        sig.Series,
			Category:      sig.Category,
			Source:        sig.Source,
			YesBid:        yesBid,
			NoBid:         noBid,
			YesAsk:        yesAsk,
			NoAsk:         noAsk,
			YesDepth:      yesDepth,
			NoDepth:       noDepth,
			HoursToClose:  hours,
			TrueProbYES:   sig.TrueProbYES,
			Confidence:    sig.Confidence,
			ObservedValue: sig.ObservedValue,
			Strike:        sig.StrikeValue,
			Price:         price,
			LastPrice1m:   price, // replaced by history once momentum buffer exists
			Text:          sig.Ticker + " " + sig.Series + " " + sig.Rationale,
		})

		_ = a.store.Insert(VectorRecord{
			Ticker:    sig.Ticker,
			Series:    sig.Series,
			Category:  sig.Category,
			Vector:    vector,
			AskAtSnap: price,
			Created:   now,
		})
	}

	// Refit calibration slowly. FitPlatt is O(labeled²), so 2-second refits are
	// wasteful and can consume a full CPU core. Every 60s is ample for markets.
	if a.steps%30 == 0 {
		a.platt = FitPlatt(a.store.All())
	}

	for _, sig := range signals {
		p, neighbors := a.knnProbability(sig)
		if neighbors < a.minNeighbors {
			continue
		}
		calibrated := a.platt.Apply(p)
		price := sig.FairPriceYES
		if book, ok := a.space.GetBook(sig.Ticker); ok && book.YesAsk != nil {
			price = *book.YesAsk
		}
		edge := calibrated - price
		if edge < a.minEdge && (1.0-calibrated)-price < a.minEdge {
			continue
		}

		target := "yes"
		probTarget := calibrated
		if calibrated < 0.5 {
			target = "no"
			probTarget = 1.0 - calibrated
		}
		if probTarget-price < a.minEdge {
			continue
		}

		// Labeled-evidence gate: neighbors now counts ONLY labeled analogues.
		// With thin labeled history the calibrated probability is noise; the
		// agent refuses to publish tradeable ACTIVE signals until enough
		// genuinely labeled analogues exist. Snapshotting continues regardless.
		if neighbors < a.minLabeledNeighbors {
			// 			fmt.Printf("[VECTOR] %s: %d labeled neighbors < %d required; snapshot-only (no trade signal)\n",
			// 				sig.Ticker, neighbors, a.minLabeledNeighbors)
			continue
		}

		vector := EmbedMarket(EmbedInput{
			Ticker: sig.Ticker, Series: sig.Series, Category: sig.Category, Source: "vector_knn",
			YesAsk: price, NoAsk: 1.0 - price, HoursToClose: 1,
			TrueProbYES: calibrated, Confidence: cappedVectorConf(float64(neighbors), float64(a.k)),
			Price: price, Text: sig.Ticker + " " + sig.Series,
		})
		_ = vector // query vector already embedded during collection; keep shape consistent

		out := EnrichedSignal{
			Ticker:        sig.Ticker,
			Series:        sig.Series,
			Category:      sig.Category,
			TrueProbYES:   math.Round(calibrated*1000) / 1000,
			TrueProbNO:    math.Round((1.0-calibrated)*1000) / 1000,
			Confidence:    math.Round(cappedVectorConf(float64(neighbors), float64(a.k))*100) / 100,
			TargetSide:    target,
			FairPriceYES:  math.Round(calibrated*100) / 100,
			FairPriceNO:   math.Round((1.0-calibrated)*100) / 100,
			MinEdge:       a.minEdge,
			MaxBuyPrice:   math.Round((probTarget-a.minEdge)*100) / 100,
			Action:        ActionActive,
			Source:        "vector_knn",
			ObservedValue: price,
			StrikeValue:   sig.StrikeValue,
			Rationale:     fmt.Sprintf("kNN(%d neighbors, tau=%.3f) p=%.3f vs ask=%.3f edge=%+.3f", neighbors, a.tau, calibrated, price, edge),
			ExpiresAt:     sig.ExpiresAt,
		}
		a.space.PublishSignal(out)
		// Infer line shares the same 5s throttle as snapshots so EMBEDDER's high
		// vector activity cannot flood the agent-page ring and evict other rows.
		if time.Since(a.lastEmbedLog) > 5*time.Second {
			a.lastEmbedLog = time.Now()
			fmt.Fprintf(os.Stderr, "[EMBEDDER] infer %s p=%.3f ask=%.2f edge=%+.3f neighbors=%d\n",
				sig.Ticker, calibrated, price, edge, neighbors)
		}
	}

	if a.path != "" && a.steps%150 == 0 {
		_ = a.store.Save(a.path)
	}
}

// knnProbability retrieves historical analogues, preferring same series then
// same category, falling back to the whole store. Returns (p, neighborCount).
func (a *InferenceAgent) knnProbability(sig EnrichedSignal) (float64, int) {
	query := EmbedMarket(EmbedInput{
		Ticker: sig.Ticker, Series: sig.Series, Category: sig.Category, Source: sig.Source,
		YesAsk: sig.FairPriceYES, NoAsk: 1.0 - sig.FairPriceYES,
		TrueProbYES: sig.TrueProbYES, Confidence: sig.Confidence,
		ObservedValue: sig.ObservedValue, Strike: sig.StrikeValue,
		Text: sig.Ticker + " " + sig.Series,
	})

	filters := []SearchFilter{
		{Series: sig.Series, Labeled: true, Before: time.Now().UTC()},
		{Category: sig.Category, Labeled: true, Before: time.Now().UTC()},
		{Labeled: true, Before: time.Now().UTC()},
	}
	var hits []SearchHit
	for _, f := range filters {
		hits = a.store.Search(query, a.k, f)
		if len(hits) >= a.minNeighbors {
			break
		}
	}
	if len(hits) == 0 {
		return 0.5, 0
	}

	var num, den float64
	used := 0
	labeled := 0
	for _, h := range hits {
		label := 0.0
		if h.Record.Outcome != nil {
			label = *h.Record.Outcome
		} else if h.Record.Proxy != nil {
			label = *h.Record.Proxy
		} else {
			// Unlabeled analogue: no settled outcome, no trustworthy proxy.
			// Gating rule: never let a stub record vote.
			continue
		}
		labeled++
		w := math.Exp(-(h.Distance * h.Distance) / a.tau)
		num += w * label
		den += w
		used++
	}
	if den <= 0 {
		return 0.5, 0
	}
	// used counts neighbors that actually voted; `labeled` equals it here.
	_ = labeled
	return clamp(num/den, 0.01, 0.99), used
}

// BrierScore evaluates walk-forward on the most recent 20% of labeled records.
func BrierScore(store VectorStore) (float64, int) {
	all := store.All()
	labeled := make([]*VectorRecord, 0, len(all))
	for _, r := range all {
		if r.Outcome != nil || r.Proxy != nil {
			labeled = append(labeled, r)
		}
	}
	// Bound the cost of this diagnostic. 2,000 newest labels keeps the metric
	// representative without recrawling the entire growing vector store.
	if len(labeled) > 2000 {
		labeled = labeled[len(labeled)-2000:]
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
		// Raw kNN estimate from training set only.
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

func sortRecordsByTime(recs []*VectorRecord) {
	for i := 1; i < len(recs); i++ {
		for j := i; j > 0 && recs[j].Created.Before(recs[j-1].Created); j-- {
			recs[j], recs[j-1] = recs[j-1], recs[j]
		}
	}
}
