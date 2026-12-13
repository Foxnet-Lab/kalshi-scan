package main

import (
	"hash/fnv"
	"math"
	"strings"
	"time"
)

// VectorDim is the fixed embedding width. 32 numeric features + 16 text-hash projections.
const VectorDim = 48

type Vector []float64

// EmbedInput carries everything needed to build one market-state vector.
type EmbedInput struct {
	Ticker        string
	Series        string
	Category      string
	Source        string
	YesBid        float64
	NoBid         float64
	YesAsk        float64
	NoAsk         float64
	YesDepth      float64
	NoDepth       float64
	HoursToClose  float64
	TrueProbYES   float64
	Confidence    float64
	ObservedValue float64
	Strike        float64
	Price         float64
	LastPrice1m   float64
	LastPrice5m   float64
	LastPrice15m  float64
	Deterministic bool
	WinnerYES     bool
	Text          string
}

// EmbedMarket produces a normalized fixed-length vector.
func EmbedMarket(in EmbedInput) Vector {
	v := make(Vector, VectorDim)

	// ---- numeric block [0..31] ----
	v[0] = clamp(in.YesBid, 0, 1)
	v[1] = clamp(in.NoBid, 0, 1)
	v[2] = clamp(in.YesAsk, 0, 1)
	v[3] = clamp(in.NoAsk, 0, 1)
	v[4] = normLog1p(in.YesDepth)
	v[5] = normLog1p(in.NoDepth)

	spread := in.YesAsk - in.YesBid
	v[6] = clamp(spread, 0, 1)
	sum := in.YesBid + in.NoBid
	v[7] = clamp(sum, 0, 2) / 2
	v[8] = clamp(liquidityScore(in.YesDepth, in.NoDepth, spread), 0, 100) / 100

	depth := in.YesDepth + in.NoDepth
	if depth > 0 {
		v[9] = clamp((in.YesDepth-in.NoDepth)/depth, -1, 1)
	} else {
		v[9] = 0
	}
	v[10] = clamp((in.YesBid+in.YesAsk)/2, 0, 1)
	v[11] = clamp(sum-1, -1, 1)

	h := math.Max(0.0, in.HoursToClose)
	v[12] = clamp(math.Sqrt(h)/20.0, 0, 1)
	v[13] = clamp(math.Log1p(h)/8.0, 0, 1)
	hour := float64(time.Now().UTC().Hour())
	v[14] = math.Sin(hour*math.Pi/12.0) * 0.5 // -0.5..0.5
	v[15] = math.Cos(hour*math.Pi/12.0) * 0.5

	v[16] = clamp(in.TrueProbYES, 0, 1)
	v[17] = clamp(in.Confidence, 0, 1)
	if in.Strike != 0 {
		v[18] = clamp((in.ObservedValue-in.Strike)/math.Abs(in.Strike), -10, 10) / 10
	}
	v[19] = hashUnit(in.Source + "|" + in.Series)

	switch strings.ToLower(in.Category) {
	case "crypto":
		v[20] = 1
	case "weather":
		v[21] = 1
	case "econ":
		v[22] = 1
	case "deterministic":
		v[23] = 1
	}

	v[24] = momentum(in.Price, in.LastPrice1m)
	v[25] = momentum(in.Price, in.LastPrice5m)
	v[26] = momentum(in.Price, in.LastPrice15m)
	v[27] = 0 // volume z-score; feed when volume history accumulates

	if in.Deterministic {
		v[28] = 1
		if in.WinnerYES {
			v[29] = 1
		} else {
			v[29] = -1
		}
		v[30] = 1
	}
	v[31] = clamp(in.YesAsk, 0, 1)

	// ---- text-hash projection [32..47] ----
	for _, tok := range strings.FieldsFunc(strings.ToLower(in.Text), func(r rune) bool {
		return r == ' ' || r == '-' || r == '_' || r == ',' || r == ':' || r == '/'
	}) {
		if len(tok) < 2 {
			continue
		}
		h32 := fnv.New32a()
		_, _ = h32.Write([]byte(tok))
		idx := 32 + int(h32.Sum32()%16)
		v[idx] += 0.25
	}

	return normalize(v)
}

// cappedVectorConf turns the neighbor-agreement ratio (neighbors/k, which can
// be a perfect 1.00) into an honest confidence. Agreement on labels is not the
// same as certainty of outcome: extreme values stay below ~0.85 so we never
// pretend a 1.00-certain clairvoyant read. Called on the published signal so
// the TUI and executor see the honest number.
func cappedVectorConf(neighbors, k float64) float64 {
	if k <= 0 || neighbors <= 0 {
		return 0
	}
	agree := neighbors / k
	if agree > 1 {
		agree = 1
	}
	return 0.5 + 0.35*agree // 50% agreement -> 0.50, 100% -> 0.85 ceiling
}

// clamp bounds x into [lo, hi].
func clamp(x, lo, hi float64) float64 {
	if x < lo {
		return lo
	}
	if x > hi {
		return hi
	}
	return x
}

func normLog1p(x float64) float64 {
	return clamp(math.Log1p(math.Max(0, x))/math.Log1p(10000), 0, 1)
}

func liquidityScore(yesDepth, noDepth, spread float64) float64 {
	depth := yesDepth + noDepth
	if depth <= 0 {
		return 0
	}
	tightness := 1.0 / (1.0 + spread*20.0)
	return clamp(math.Log1p(depth)*8*tightness, 0, 100)
}

func momentum(price, prev float64) float64 {
	if prev <= 0 || price <= 0 {
		return 0
	}
	return clamp((price-prev)/prev*10, -5, 5) / 5 // -1..1
}

func hashUnit(s string) float64 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return float64(h.Sum32()) / float64(math.MaxUint32)
}

func normalize(v Vector) Vector {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum <= 0 {
		return v
	}
	inv := 1.0 / math.Sqrt(sum)
	for i := range v {
		v[i] *= inv
	}
	return v
}

// Cosine returns cosine similarity between two normalized vectors.
func Cosine(a, b Vector) float64 {
	if len(a) != len(b) {
		return 0
	}
	var dot float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
	}
	return dot
}
