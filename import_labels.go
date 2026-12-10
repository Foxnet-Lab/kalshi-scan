package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"time"
)

// importLabel is one compact row from collect_prod.py --mode historical.
type importLabel struct {
	Ticker           string `json:"ticker"`
	EventTicker      string `json:"event_ticker"`
	Result           string `json:"result"`
	Status           string `json:"status"`
	IsProvisional    bool   `json:"is_provisional"`
	CloseTime        string `json:"close_time"`
	OpenTime         string `json:"open_time"`
	CreatedTime      string `json:"created_time"`
	LastPriceDollars string `json:"last_price_dollars"`
	YesAskDollars    string `json:"yes_ask_dollars"`
	YesBidDollars    string `json:"yes_bid_dollars"`
	NoAskDollars     string `json:"no_ask_dollars"`
	NoBidDollars     string `json:"no_bid_dollars"`
}

func parseDollar(s string) float64 {
	var f float64
	if _, err := fmt.Sscanf(s, "%f", &f); err != nil {
		return 0
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return f
}

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// prodCategory maps a production ticker to the embedding's category bucket.
func prodCategory(ticker string) string {
	u := strings.ToUpper(ticker)
	switch {
	case strings.Contains(u, "BTC") || strings.Contains(u, "ETH") || strings.Contains(u, "SOL") || strings.Contains(u, "CRYPTO"):
		return "crypto"
	case strings.Contains(u, "TEMP") || strings.Contains(u, "WX") || strings.Contains(u, "RAIN") || strings.Contains(u, "SNOW") || strings.Contains(u, "WEATH"):
		return "weather"
	case strings.Contains(u, "FED") || strings.Contains(u, "CPI") || strings.Contains(u, "GDP") || strings.Contains(u, "UNEMP") || strings.Contains(u, "INFL"):
		return "econ"
	case strings.Contains(u, "KXQUICKSETTLE"):
		return "deterministic"
	default:
		return "other"
	}
}

// runImportLabels converts real production settled markets into labeled vector
// records. It loads an existing store (if any) and writes a NEW store file;
// the caller decides which file the dual-agent later reads.
//
// CAVEAT: production historical records expose prices at/near settlement, not
// a pre-close snapshot. Price features therefore correlate strongly with the
// outcome. These are genuine labels, but they teach a price->result mapping,
// not predictive alpha. Live pre-close snapshots labeled on settlement are the
// honest walk-forward set and are collected separately.
func runImportLabels(labelsPath, storePath string) {
	f, err := os.Open(labelsPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "import labels:", err)
		os.Exit(1)
	}
	defer f.Close()

	store := NewMemoryVectorStore()
	if _, err := os.Stat(storePath); err == nil {
		if err := store.Load(storePath); err != nil {
			fmt.Fprintln(os.Stderr, "import labels: load existing store:", err)
			os.Exit(1)
		}
		fmt.Printf("Import: loaded %d existing vectors from %s\n", store.Count(), storePath)
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 8*1024*1024)
	added, skipped := 0, 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row importLabel
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			skipped++
			continue
		}
		if row.Result != "yes" && row.Result != "no" {
			skipped++
			continue
		}
		if row.IsProvisional {
			skipped++
			continue
		}
		yesBid, yesAsk := parseDollar(row.YesBidDollars), parseDollar(row.YesAskDollars)
		noBid, noAsk := parseDollar(row.NoBidDollars), parseDollar(row.NoAskDollars)
		last := parseDollar(row.LastPriceDollars)
		closeT := parseTime(row.CloseTime)
		openT := parseTime(row.OpenTime)
		hours := 0.0
		if !closeT.IsZero() && !openT.IsZero() {
			hours = closeT.Sub(openT).Hours()
			if hours < 0 || hours > 24*30 {
				hours = 0
			}
		}
		prob := last
		if yesBid > 0 && yesAsk > 0 {
			prob = (yesBid + yesAsk) / 2
		}
		outcome := 0.0
		winnerYES := false
		if row.Result == "yes" {
			outcome, winnerYES = 1.0, true
		}

		v := EmbedMarket(EmbedInput{
			Ticker:        row.Ticker,
			Series:        strings.Split(row.Ticker, "-")[0],
			Category:      prodCategory(row.Ticker),
			Source:        "prod_historical",
			YesBid:        yesBid,
			NoBid:         noBid,
			YesAsk:        yesAsk,
			NoAsk:         noAsk,
			HoursToClose:  hours,
			TrueProbYES:   prob,
			Confidence:    1.0,
			Price:         last,
			LastPrice1m:   last,
			LastPrice5m:   last,
			LastPrice15m:  last,
			Deterministic: strings.Contains(strings.ToUpper(row.Ticker), "KXQUICKSETTLE"),
			WinnerYES:     winnerYES,
			Text:          row.Ticker + " " + row.EventTicker,
		})
		rec := VectorRecord{
			Ticker:    row.Ticker,
			Series:    strings.Split(row.Ticker, "-")[0],
			Category:  prodCategory(row.Ticker),
			Vector:    v,
			AskAtSnap: yesAsk,
			Outcome:   &outcome,
			Created:   closeT,
		}
		if rec.Created.IsZero() {
			rec.Created = time.Now().UTC()
		}
		if err := store.Insert(rec); err != nil {
			fmt.Fprintln(os.Stderr, "import labels: insert:", err)
			os.Exit(1)
		}
		added++
	}
	if err := sc.Err(); err != nil {
		fmt.Fprintln(os.Stderr, "import labels: scan:", err)
		os.Exit(1)
	}
	if err := store.Save(storePath); err != nil {
		fmt.Fprintln(os.Stderr, "import labels: save:", err)
		os.Exit(1)
	}
	brier, n := BrierScore(store)
	fmt.Printf("Import: +%d labeled vectors (%d skipped), store=%s count=%d\n", added, skipped, storePath, store.Count())
	fmt.Printf("Import: walk-forward Brier %.4f over %d held-out labeled samples\n", brier, n)
	fmt.Println("Import: CAVEAT - historical prices are near settlement, so this is a price->result mapping, not predictive alpha.")
}
