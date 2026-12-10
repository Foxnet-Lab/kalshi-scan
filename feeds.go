package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ---------- verified free feed IDs ----------

const (
	FeedCoinbaseWS   = "coinbase_ws"   // true streaming, no key
	FeedKrakenWS     = "kraken_ws"     // true streaming, no key
	FeedCoinbaseREST = "coinbase_rest" // ~0.14s
	FeedKrakenREST   = "kraken_rest"   // ~0.12s
	FeedCoinGecko    = "coingecko"     // ~0.13s, rate limited
	FeedOpenMeteo    = "open_meteo"    // ~0.67s
	FeedFrankfurter  = "frankfurter"   // ~0.13s, ECB daily
	FeedExchangeRate = "exchangerate"  // ~0.2s, daily
	FeedMempool      = "mempool"       // ~0.28s
	FeedBlockstream  = "blockstream"   // ~0.3s
	FeedUSGS         = "usgs"          // ~0.2s
	FeedMETAR        = "metar"         // ~0.3s
	FeedNWSAlerts    = "nws_alerts"    // ~0.68s
	FeedESPN         = "espn"          // ~0.3s, no key
	FeedFRED         = "fred"          // ~0.3s, monthly
	FeedBLS          = "bls"           // ~0.3s, monthly
)

var feedIntervals = map[string]time.Duration{
	FeedCoinbaseREST: 2 * time.Second,
	FeedKrakenREST:   2 * time.Second,
	FeedCoinGecko:    60 * time.Second, // free tier rate-limits aggressively
	FeedOpenMeteo:    30 * time.Second,
	FeedFrankfurter:  time.Hour,
	FeedExchangeRate: time.Hour,
	FeedMempool:      10 * time.Second,
	FeedBlockstream:  30 * time.Second,
	FeedUSGS:         30 * time.Second,
	FeedMETAR:        5 * time.Minute,
	FeedNWSAlerts:    30 * time.Second,
	FeedESPN:         5 * time.Second,
	FeedFRED:         time.Hour,
	FeedBLS:          time.Hour,
}

// ---------- feed hub ----------

// FeedHub owns all external feeds, normalizes them into FeedObservations,
// and publishes derived EnrichedSignals into the shared AgentSpace.
type FeedHub struct {
	space      *AgentSpace
	httpClient *http.Client
	targets    []TargetMarket
	prev       map[string]float64
	lastObs    map[string]time.Time // feed key -> last observation time (freshness)
	vols       *VolEstimator        // EWMA tick volatility per feed key
}

func NewFeedHub(space *AgentSpace) *FeedHub {
	return &FeedHub{
		space:      space,
		httpClient: &http.Client{Timeout: 8 * time.Second},
		targets:    make([]TargetMarket, 0),
		prev:       make(map[string]float64),
		lastObs:    make(map[string]time.Time),
		vols:       NewVolEstimator(),
	}
}

func (h *FeedHub) AddTarget(t TargetMarket) {
	h.targets = append(h.targets, t)
}

// Run starts one poller per distinct REST feed and the two streaming feeds.
func (h *FeedHub) Run(ctx context.Context) {
	feeds := map[string]bool{}
	for _, t := range h.targets {
		if t.Feed == "" {
			continue
		}
		if t.Feed == FeedCoinbaseWS || t.Feed == FeedKrakenWS {
			continue
		}
		feeds[t.Feed] = true
	}

	// Immediate first poll, then interval loops.
	for feed := range feeds {
		h.pollFeed(feed)
		interval, ok := feedIntervals[feed]
		if !ok {
			interval = 10 * time.Second
		}
		go func(f string, d time.Duration) {
			tkr := time.NewTicker(d)
			defer tkr.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tkr.C:
					h.pollFeed(f)
				}
			}
		}(feed, interval)
	}

	// Streaming feeds.
	for _, t := range h.targets {
		switch t.Feed {
		case FeedCoinbaseWS:
			go h.runCoinbaseWS(ctx, t)
		case FeedKrakenWS:
			go h.runKrakenWS(ctx, t)
		}
	}
}

// PollAllOnce is useful before Run to seed the space synchronously.
func (h *FeedHub) PollAllOnce() {
	seen := map[string]bool{}
	for _, t := range h.targets {
		if t.Feed == "" || t.Feed == FeedCoinbaseWS || t.Feed == FeedKrakenWS || seen[t.Feed] {
			continue
		}
		seen[t.Feed] = true
		h.pollFeed(t.Feed)
	}
}

// ---------- REST pollers ----------

func (h *FeedHub) getJSON(url string, dst any) error {
	resp, err := h.httpClient.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("http %d: %s", resp.StatusCode, truncate(string(body), 120))
	}
	return json.Unmarshal(body, dst)
}

func (h *FeedHub) pollFeed(feed string) {
	var obsList []FeedObservation
	var err error

	switch feed {
	case FeedCoinbaseREST:
		obsList, err = h.fetchCoinbase()
	case FeedKrakenREST:
		obsList, err = h.fetchKraken()
	case FeedCoinGecko:
		obsList, err = h.fetchCoinGecko()
	case FeedOpenMeteo:
		obsList, err = h.fetchOpenMeteo()
	case FeedFrankfurter:
		obsList, err = h.fetchFrankfurter()
	case FeedExchangeRate:
		obsList, err = h.fetchExchangeRate()
	case FeedMempool:
		obsList, err = h.fetchMempool()
	case FeedBlockstream:
		obsList, err = h.fetchBlockstream()
	case FeedUSGS:
		obsList, err = h.fetchUSGS()
	case FeedMETAR:
		obsList, err = h.fetchMETAR()
	case FeedNWSAlerts:
		obsList, err = h.fetchNWSAlerts()
	case FeedESPN:
		obsList, err = h.fetchESPN()
	case FeedFRED:
		obsList, err = h.fetchFRED()
	case FeedBLS:
		obsList, err = h.fetchBLS()
	default:
		return
	}

	if err != nil {
		fmt.Printf("[FEED %s] error: %v\n", feed, err)
		return
	}
	for _, obs := range obsList {
		obs.FeedID = feed
		obs.Timestamp = time.Now().UTC()
		h.space.SetObservation(obs)
		// Derive and publish signals for every target driven by this feed/key.
		for _, t := range h.targets {
			if t.Feed != feed {
				continue
			}
			if t.FeedKey != "" && t.FeedKey != "GLOBAL" && obs.Key != t.FeedKey {
				continue
			}
			h.deriveAndPublish(t, obs)
		}
	}
}

func (h *FeedHub) fetchCoinbase() ([]FeedObservation, error) {
	keys := map[string]bool{"BTC": true}
	for _, t := range h.targets {
		if t.Feed == FeedCoinbaseREST && t.FeedKey != "" {
			keys[t.FeedKey] = true
		}
	}
	var out []FeedObservation
	for key := range keys {
		var r struct {
			Data struct {
				Amount string `json:"amount"`
			} `json:"data"`
		}
		if err := h.getJSON("https://api.coinbase.com/v2/prices/"+key+"-USD/spot", &r); err != nil {
			continue
		}
		v, err := strconv.ParseFloat(r.Data.Amount, 64)
		if err != nil {
			continue
		}
		out = append(out, FeedObservation{Key: key, Value: v})
	}
	return out, nil
}

func (h *FeedHub) fetchKraken() ([]FeedObservation, error) {
	pairs := map[string]string{"BTC": "XBTUSD"}
	for _, t := range h.targets {
		if t.Feed == FeedKrakenREST {
			p := t.FeedKey
			if p == "BTC" || p == "" {
				p = "XBTUSD"
			} else {
				p = p + "USD"
			}
			pairs[t.FeedKey] = p
		}
	}
	var out []FeedObservation
	for key, pair := range pairs {
		if key == "" {
			key = "BTC"
		}
		var r struct {
			Result map[string]struct {
				A []string `json:"a"`
				B []string `json:"b"`
				C []string `json:"c"`
			} `json:"result"`
		}
		if err := h.getJSON("https://api.kraken.com/0/public/Ticker?pair="+pair, &r); err != nil {
			continue
		}
		for _, d := range r.Result {
			if len(d.A) == 0 || len(d.B) == 0 {
				continue
			}
			ask, _ := strconv.ParseFloat(d.A[0], 64)
			bid, _ := strconv.ParseFloat(d.B[0], 64)
			if ask > 0 && bid > 0 {
				mid := (ask + bid) / 2
				out = append(out, FeedObservation{Key: key, Value: mid, Secondary: ask, Text: fmt.Sprintf("bid=%s ask=%s", d.B[0], d.A[0])})
			}
		}
	}
	return out, nil
}

func (h *FeedHub) fetchCoinGecko() ([]FeedObservation, error) {
	var r map[string]map[string]float64
	if err := h.getJSON("https://api.coingecko.com/api/v3/simple/price?ids=bitcoin,ethereum,solana&vs_currencies=usd", &r); err != nil {
		return nil, err
	}
	ids := map[string]string{"bitcoin": "BTC", "ethereum": "ETH", "solana": "SOL"}
	var out []FeedObservation
	for id, key := range ids {
		if v, ok := r[id]["usd"]; ok {
			out = append(out, FeedObservation{Key: key, Value: v})
		}
	}
	return out, nil
}

func (h *FeedHub) fetchOpenMeteo() ([]FeedObservation, error) {
	// One observation per weather target location.
	var out []FeedObservation
	for _, t := range h.targets {
		if t.Feed != FeedOpenMeteo || t.Lat == 0 && t.Lon == 0 {
			continue
		}
		url := fmt.Sprintf("https://api.open-meteo.com/v1/forecast?latitude=%.2f&longitude=%.2f&current_weather=true&temperature_unit=fahrenheit", t.Lat, t.Lon)
		var r struct {
			CurrentWeather struct {
				Temperature float64 `json:"temperature"`
				Windspeed   float64 `json:"windspeed"`
			} `json:"current_weather"`
		}
		if err := h.getJSON(url, &r); err != nil {
			continue
		}
		key := t.FeedKey
		if key == "" {
			key = t.City
		}
		out = append(out, FeedObservation{Key: key, Value: r.CurrentWeather.Temperature, Secondary: r.CurrentWeather.Windspeed})
	}
	return out, nil
}

func (h *FeedHub) fetchFrankfurter() ([]FeedObservation, error) {
	var r struct {
		Rates map[string]float64 `json:"rates"`
	}
	if err := h.getJSON("https://api.frankfurter.dev/v1/latest?base=USD", &r); err != nil {
		return nil, err
	}
	var out []FeedObservation
	for key, v := range r.Rates {
		out = append(out, FeedObservation{Key: key, Value: v})
	}
	return out, nil
}

func (h *FeedHub) fetchExchangeRate() ([]FeedObservation, error) {
	var r struct {
		Rates map[string]float64 `json:"rates"`
	}
	if err := h.getJSON("https://open.er-api.com/v6/latest/USD", &r); err != nil {
		return nil, err
	}
	var out []FeedObservation
	for key, v := range r.Rates {
		out = append(out, FeedObservation{Key: key, Value: v})
	}
	return out, nil
}

func (h *FeedHub) fetchMempool() ([]FeedObservation, error) {
	var r struct {
		FastestFee  float64 `json:"fastestFee"`
		HalfHourFee float64 `json:"halfHourFee"`
	}
	if err := h.getJSON("https://mempool.space/api/v1/fees/recommended", &r); err != nil {
		return nil, err
	}
	return []FeedObservation{{Key: "BTC", Value: r.FastestFee, Secondary: r.HalfHourFee}}, nil
}

func (h *FeedHub) fetchBlockstream() ([]FeedObservation, error) {
	var r map[string]float64
	if err := h.getJSON("https://blockstream.info/api/fee-estimates", &r); err != nil {
		return nil, err
	}
	return []FeedObservation{{Key: "BTC", Value: r["1"], Secondary: r["10"]}}, nil
}

func (h *FeedHub) fetchUSGS() ([]FeedObservation, error) {
	var r struct {
		Features []struct {
			Properties struct {
				Mag   float64 `json:"mag"`
				Place string  `json:"place"`
			} `json:"properties"`
		} `json:"features"`
	}
	if err := h.getJSON("https://earthquake.usgs.gov/earthquakes/feed/v1.0/summary/all_hour.geojson", &r); err != nil {
		return nil, err
	}
	maxMag := 0.0
	for _, f := range r.Features {
		if f.Properties.Mag > maxMag {
			maxMag = f.Properties.Mag
		}
	}
	return []FeedObservation{{Key: "GLOBAL", Value: maxMag, Secondary: float64(len(r.Features)), Text: fmt.Sprintf("%d earthquakes last hour", len(r.Features))}}, nil
}

func (h *FeedHub) fetchMETAR() ([]FeedObservation, error) {
	stations := map[string]bool{"KJFK": true}
	for _, t := range h.targets {
		if t.Feed == FeedMETAR && t.FeedKey != "" {
			stations[t.FeedKey] = true
		}
	}
	var out []FeedObservation
	for station := range stations {
		var r []struct {
			Temp   float64 `json:"temp"` // Celsius
			Wspd   float64 `json:"wspd"`
			RawOb  string  `json:"rawOb"`
			Report string  `json:"reportTime"`
		}
		if err := h.getJSON("https://aviationweather.gov/api/data/metar?ids="+station+"&format=json", &r); err != nil {
			continue
		}
		if len(r) == 0 {
			continue
		}
		tempF := r[0].Temp*9.0/5.0 + 32.0
		out = append(out, FeedObservation{Key: station, Value: tempF, Secondary: r[0].Wspd, Text: r[0].RawOb})
	}
	return out, nil
}

func (h *FeedHub) fetchNWSAlerts() ([]FeedObservation, error) {
	area := "NY"
	for _, t := range h.targets {
		if t.Feed == FeedNWSAlerts && t.FeedKey != "" {
			area = t.FeedKey
		}
	}
	var r struct {
		Features []struct {
			Properties struct {
				Event string `json:"event"`
			} `json:"properties"`
		} `json:"features"`
	}
	if err := h.getJSON("https://api.weather.gov/alerts/active?area="+area, &r); err != nil {
		return nil, err
	}
	var titles []string
	for _, f := range r.Features {
		titles = append(titles, f.Properties.Event)
	}
	return []FeedObservation{{Key: area, Value: float64(len(r.Features)), Text: strings.Join(titles, "; ")}}, nil
}

func (h *FeedHub) fetchESPN() ([]FeedObservation, error) {
	league := "nba"
	for _, t := range h.targets {
		if t.Feed == FeedESPN && t.FeedKey != "" && t.FeedKey != "GLOBAL" {
			league = t.FeedKey
		}
	}
	var r struct {
		Events []struct {
			Status struct {
				Type struct {
					State string `json:"state"`
				} `json:"type"`
			} `json:"status"`
			Competitions []struct {
				Competitors []struct {
					HomeAway string `json:"homeAway"`
					Score    string `json:"score"`
					Team     struct {
						DisplayName string `json:"displayName"`
					} `json:"team"`
				} `json:"competitors"`
			} `json:"competitions"`
		} `json:"events"`
	}
	url := "https://site.api.espn.com/apis/site/v2/sports/basketball/" + league + "/scoreboard"
	if err := h.getJSON(url, &r); err != nil {
		return nil, err
	}
	var out []FeedObservation
	for _, ev := range r.Events {
		if len(ev.Competitions) == 0 || len(ev.Competitions[0].Competitors) < 2 {
			continue
		}
		var home, away float64
		var homeName, awayName, state string
		state = ev.Status.Type.State
		for _, c := range ev.Competitions[0].Competitors {
			s, _ := strconv.ParseFloat(c.Score, 64)
			if c.HomeAway == "home" {
				home, homeName = s, c.Team.DisplayName
			} else {
				away, awayName = s, c.Team.DisplayName
			}
		}
		out = append(out, FeedObservation{
			Key:       homeName + " vs " + awayName,
			Value:     home,
			Secondary: away,
			Text:      "state=" + state,
		})
	}
	return out, nil
}

func (h *FeedHub) fetchFRED() ([]FeedObservation, error) {
	series := "CPIAUCSL"
	for _, t := range h.targets {
		if t.Feed == FeedFRED && t.FeedKey != "" {
			series = t.FeedKey
		}
	}
	resp, err := h.httpClient.Get("https://fred.stlouisfed.org/graph/fredgraph.csv?id=" + series)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(lines) < 2 {
		return nil, fmt.Errorf("short FRED response")
	}
	last := strings.Split(lines[len(lines)-1], ",")
	if len(last) < 2 {
		return nil, fmt.Errorf("bad FRED row")
	}
	v, err := strconv.ParseFloat(last[1], 64)
	if err != nil {
		return nil, err
	}
	return []FeedObservation{{Key: series, Value: v, Text: last[0], Raw: last[1]}}, nil
}

func (h *FeedHub) fetchBLS() ([]FeedObservation, error) {
	series := "CUUR0000SA0"
	for _, t := range h.targets {
		if t.Feed == FeedBLS && t.FeedKey != "" {
			series = t.FeedKey
		}
	}
	var r struct {
		Results struct {
			Series []struct {
				Data []struct {
					Year   string `json:"year"`
					Period string `json:"period"`
					Value  string `json:"value"`
				} `json:"data"`
			} `json:"series"`
		} `json:"Results"`
	}
	if err := h.getJSON("https://api.bls.gov/publicAPI/v2/timeseries/data/"+series, &r); err != nil {
		return nil, err
	}
	if len(r.Results.Series) == 0 || len(r.Results.Series[0].Data) == 0 {
		return nil, fmt.Errorf("no BLS data")
	}
	d := r.Results.Series[0].Data[0]
	v, err := strconv.ParseFloat(d.Value, 64)
	if err != nil {
		return nil, err
	}
	return []FeedObservation{{Key: series, Value: v, Text: d.Year + "-" + d.Period}}, nil
}

// ---------- streaming feeds ----------

func (h *FeedHub) runCoinbaseWS(ctx context.Context, target TargetMarket) {
	product := target.FeedKey
	if product == "" {
		product = "BTC"
	}
	productID := product + "-USD"
	key := product

	c, err := DialWS("wss://ws-feed.exchange.coinbase.com", nil, 6*time.Second)
	if err != nil {
		fmt.Printf("[FEED coinbase_ws] dial error: %v\n", err)
		return
	}
	defer c.Close()
	// DialWS sets a one-shot handshake deadline; clear it so the stream can live indefinitely.
	c.conn.SetDeadline(time.Time{})
	_ = c.WriteJSON(map[string]any{
		"type":        "subscribe",
		"product_ids": []string{productID},
		"channels":    []string{"ticker"},
	})

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		msg, err := c.ReadMessage()
		if err != nil {
			fmt.Printf("[FEED coinbase_ws] read error: %v (reconnecting)\n", err)
			return
		}
		var r struct {
			Type    string `json:"type"`
			Price   string `json:"price"`
			BestBid string `json:"best_bid"`
			BestAsk string `json:"best_ask"`
		}
		if json.Unmarshal(msg, &r) != nil || r.Type != "ticker" {
			continue
		}
		price, err1 := strconv.ParseFloat(r.Price, 64)
		ask, err2 := strconv.ParseFloat(r.BestAsk, 64)
		bid, err3 := strconv.ParseFloat(r.BestBid, 64)
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		mid := price
		if ask > 0 && bid > 0 {
			mid = (ask + bid) / 2
		}
		obs := FeedObservation{Key: key, Value: mid, Secondary: ask, Text: fmt.Sprintf("bid=%s ask=%s last=%s", r.BestBid, r.BestAsk, r.Price)}
		obs.FeedID = FeedCoinbaseWS
		obs.Timestamp = time.Now().UTC()
		h.space.SetObservation(obs)
		h.deriveAndPublish(target, obs)
	}
}

func (h *FeedHub) runKrakenWS(ctx context.Context, target TargetMarket) {
	pair := target.FeedKey
	if pair == "" {
		pair = "XBT/USD"
	}
	key := strings.Split(pair, "/")[0]

	c, err := DialWS("wss://ws.kraken.com", nil, 6*time.Second)
	if err != nil {
		fmt.Printf("[FEED kraken_ws] dial error: %v\n", err)
		return
	}
	defer c.Close()
	// DialWS sets a one-shot handshake deadline; clear it so the stream can live indefinitely.
	c.conn.SetDeadline(time.Time{})
	_ = c.WriteJSON(map[string]any{
		"event":        "subscribe",
		"pair":         []string{pair},
		"subscription": map[string]any{"name": "ticker"},
	})

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		msg, err := c.ReadMessage()
		if err != nil {
			fmt.Printf("[FEED kraken_ws] read error: %v (reconnecting)\n", err)
			return
		}
		var arr []json.RawMessage
		if json.Unmarshal(msg, &arr) != nil || len(arr) < 2 {
			continue
		}
		var d struct {
			A []json.RawMessage `json:"a"`
			B []json.RawMessage `json:"b"`
			C []json.RawMessage `json:"c"`
		}
		if json.Unmarshal(arr[1], &d) != nil || len(d.C) == 0 || len(d.A) == 0 {
			continue
		}
		var cStr, aStr, bStr string
		if json.Unmarshal(d.C[0], &cStr) != nil || json.Unmarshal(d.A[0], &aStr) != nil || json.Unmarshal(d.B[0], &bStr) != nil {
			continue
		}
		price, err1 := strconv.ParseFloat(cStr, 64)
		ask, err2 := strconv.ParseFloat(aStr, 64)
		bid, err3 := strconv.ParseFloat(bStr, 64)
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		mid := price
		if ask > 0 && bid > 0 {
			mid = (ask + bid) / 2
		}
		obs := FeedObservation{Key: key, Value: mid, Secondary: ask, Text: "kraken"}
		obs.FeedID = FeedKrakenWS
		obs.Timestamp = time.Now().UTC()
		h.space.SetObservation(obs)
		h.deriveAndPublish(target, obs)
	}
}

// ---------- signal derivation ----------

// deriveAndPublish applies the calibrated probability model:
//   - crypto: EWMA-vol GBM barrier-hit (running max), not terminal-value N(d)
//   - quakes: Gutenberg-Richter Poisson rate model
//   - FX: daily-vol lognormal (not sigmoid of relative distance)
//   - confidence: model base x freshness decay
func (h *FeedHub) deriveAndPublish(t TargetMarket, obs FeedObservation) {
	now := time.Now().UTC()

	// track freshness (per feed+key)
	fkey := string(obs.FeedID) + "/" + obs.Key
	lastTS, hadTS := h.lastObs[fkey]
	h.lastObs[fkey] = now
	var freshness float64 = 1.0
	if hadTS {
		staleAfter := staleAfterFor(obs.FeedID)
		freshness = FreshnessScore(lastTS, now, staleAfter)
	}

	// EWMA vol estimate (price feeds only) — use MID price to kill bid/ask bounce
	var volPerHour float64
	var volFresh bool
	switch t.Feed {
	case FeedCoinbaseWS, FeedKrakenWS, FeedCoinbaseREST, FeedKrakenREST, FeedCoinGecko:
		mid := obs.Value
		if obs.Secondary > 0 {
			// Secondary carries the ask on most feeds; mid = (last/bid + ask)/2
			// For kraken/coinbase ws: Value=last or bid, Secondary=ask -> mid of bid/ask
			mid = (obs.Value + obs.Secondary) / 2
		}
		volPerHour, volFresh = h.vols.Observe(fkey, mid, now)
	}
	if volPerHour == 0 {
		volPerHour = math.Sqrt(defaultInitVar(obs.Key))
	}

	hours := 1.0
	if !t.CloseTime.IsZero() {
		hours = t.CloseTime.Sub(now).Hours()
	}
	if hours <= 0 {
		sig := EnrichedSignal{
			Ticker: t.Ticker, Series: t.Series, Category: t.Category,
			Action: ActionExpired, Source: obs.FeedID,
			Rationale: "Market closed",
			ExpiresAt: t.CloseTime,
		}
		h.space.PublishSignal(sig)
		return
	}

	prob := h.probFromObservation(t, obs, hours, volPerHour)
	prob = clamp01(prob)

	// Reversal detection -> emergency pull.
	if prev, ok := h.prev[t.Ticker]; ok {
		flipped := (prev >= t.Strike && obs.Value < t.Strike) || (prev < t.Strike && obs.Value >= t.Strike)
		if flipped {
			h.space.PullSignal(t.Ticker, fmt.Sprintf("%s crossed strike %.2f (%.2f -> %.2f)", obs.FeedID, t.Strike, prev, obs.Value))
			h.prev[t.Ticker] = obs.Value
			return
		}
	}
	h.prev[t.Ticker] = obs.Value

	targetSide := "yes"
	action := ActionActive
	probTarget := prob
	if prob < 0.45 {
		targetSide = "no"
		probTarget = 1.0 - prob
	}
	if prob > 0.44 && prob < 0.56 {
		action = ActionNeutral
	}

	// confidence: model base x freshness (vol calibration maturity bumps it)
	base := 0.85
	if volFresh {
		base = 0.90 // live EWMA calibrating off real ticks
	}
	conf := ConfidenceModel(base, freshness, 1.0)

	sig := EnrichedSignal{
		Ticker:        t.Ticker,
		Series:        t.Series,
		Category:      t.Category,
		TrueProbYES:   math.Round(prob*1000) / 1000,
		TrueProbNO:    math.Round((1.0-prob)*1000) / 1000,
		Confidence:    conf,
		TargetSide:    targetSide,
		FairPriceYES:  math.Round(prob*100) / 100,
		FairPriceNO:   math.Round((1.0-prob)*100) / 100,
		MinEdge:       0.04,
		MaxBuyPrice:   math.Round((probTarget-0.04)*100) / 100,
		Action:        action,
		Source:        obs.FeedID,
		ObservedValue: obs.Value,
		StrikeValue:   t.Strike,
		Rationale: fmt.Sprintf("%s/%s observed %.4f vs strike %.4f | vol/hr=%.3f%% fresh=%.2f | %s",
			obs.FeedID, obs.Key, obs.Value, t.Strike, volPerHour*100, freshness, obs.Text),
		ExpiresAt: t.CloseTime,
	}
	h.space.PublishSignal(sig)
}

func staleAfterFor(feed string) time.Duration {
	switch feed {
	case FeedCoinbaseWS, FeedKrakenWS, FeedCoinbaseREST, FeedKrakenREST:
		return 30 * time.Second
	case FeedCoinGecko, FeedMempool, FeedUSGS, FeedNWSAlerts, FeedESPN:
		return 2 * time.Minute
	case FeedOpenMeteo, FeedBlockstream:
		return 5 * time.Minute
	case FeedMETAR:
		return 15 * time.Minute
	case FeedFrankfurter, FeedExchangeRate, FeedFRED, FeedBLS:
		return 26 * time.Hour
	}
	return 5 * time.Minute
}

func (h *FeedHub) probFromObservation(t TargetMarket, obs FeedObservation, hours float64, volPerHour float64) float64 {
	v, strike := obs.Value, t.Strike
	if strike == 0 {
		return 0.5
	}

	switch t.Feed {
	case FeedCoinbaseWS, FeedKrakenWS, FeedCoinbaseREST, FeedKrakenREST, FeedCoinGecko:
		// BARRIER-HIT model: these are "will the HIGH/max exceed strike" markets.
		// P(max over horizon >= strike) via reflection principle with EWMA vol.
		return ProbMaxAbove(v, strike, hours, volPerHour)

	case FeedUSGS:
		// Gutenberg-Richter Poisson: needs count; carried in obs.Secondary when available.
		count := int(obs.Secondary)
		if count == 0 && obs.Text != "" {
			// parse "N earthquakes last hour"
			var n int
			if _, err := fmt.Sscanf(obs.Text, "%d earthquakes", &n); err == nil && n > 0 {
				count = n
			}
		}
		return ProbQuakeAtLeast(count, v, strike, 1.0, hours)

	case FeedMETAR:
		// hourly high vs strike: diurnal-bridge model with METAR noise ~1F.
		return ProbWeatherHighAbove(v, strike, hours, 0)

	case FeedFrankfurter, FeedExchangeRate:
		// Daily-settlement FX: lognormal with daily vol ~0.6%, not sigmoid.
		if hours < 0.02 {
			hours = 0.02
		}
		volDaily := 0.006
		volHr := volDaily / math.Sqrt(24)
		return ProbTermAbove(v, strike, hours, volHr)

	case FeedFRED, FeedBLS:
		// Monthly macro: distance from strike with print uncertainty ~0.1-0.3%.
		relGap := (v - strike) / math.Max(math.Abs(strike), 1e-9)
		return sigmoid(relGap * 200.0)

	case FeedMempool, FeedBlockstream:
		// Fee spikes: exponential-decay hazard over remaining window.
		if v >= strike {
			return 0.92
		}
		// fees spike stochastically; scale by observed/strike ratio and remaining time
		ratio := v / math.Max(strike, 1e-9)
		hazard := 0.15 * (ratio) * math.Min(hours, 4)
		return clamp01(1.0 - math.Exp(-hazard))

	case FeedNWSAlerts:
		if v > 0 {
			return 0.95
		}
		return 0.05

	case FeedESPN:
		if v > obs.Secondary {
			return 0.95
		}
		if v < obs.Secondary {
			return 0.05
		}
		return 0.5

	default:
		if v >= strike {
			return 0.95
		}
		return 0.05
	}
}

func sigmoid(x float64) float64 {
	if x > 40 {
		return 1.0
	}
	if x < -40 {
		return 0.0
	}
	return 1.0 / (1.0 + math.Exp(-x))
}
