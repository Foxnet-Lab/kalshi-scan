package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------- config ----------

type Config struct {
	BaseURL    string
	APIKeyID   string
	KeyPath    string
	BatchSize  int
	Workers    int
	TokenCost  float64
	BucketCap  float64
	RefillRate float64
	MinSize    float64
	TopN       int
}

// ---------- signing ----------

// signRequest builds KALSHI headers for a GET request. Ed25519.
func signRequest(priv PrivKey, ts, method, path string) string {
	msg := []byte(ts + method + path)
	sig := priv.Sign(msg)
	return b64(sig)
}

// ---------- client ----------

type Client struct {
	cfg  Config
	hc   *http.Client
	tb   *TokenBucket
	priv PrivKey
}

func NewClient(cfg Config) (*Client, error) {
	priv, err := LoadKey(cfg.KeyPath)
	if err != nil {
		return nil, err
	}
	return &Client{
		cfg:  cfg,
		hc:   &http.Client{Timeout: 30 * time.Second},
		tb:   NewTokenBucket(cfg.BucketCap, cfg.RefillRate),
		priv: priv,
	}, nil
}

// authedGet performs a rate-limited, signed GET.
func (c *Client) authedGet(path string, params url.Values) ([]byte, error) {
	return c.authedGetN(path, params, 3)
}

// authedGetN is authedGet with explicit 429/5xx backoff. The API rate-limits
// independently of our local token bucket, so on 429 we pause (5s * attempt)
// and retry instead of failing the whole sweep.
func (c *Client) authedGetN(path string, params url.Values, attempts int) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		body, err := c.authedGetOnce(path, params)
		if err == nil {
			return body, nil
		}
		lastErr = err
		if isRateLimited(err) {
			backoff := time.Duration(3+attempt*3) * time.Second
			fmt.Fprintf(os.Stderr, "authedGet %s rate-limited: %v; backing off %v\n", path, shortErr(err), backoff)
			time.Sleep(backoff)
			continue
		}
		// Transient network errors: retry once after a shorter pause.
		time.Sleep(time.Duration(attempt+1) * time.Second)
	}
	return nil, lastErr
}

func isRateLimited(err error) bool {
	return strings.Contains(err.Error(), "429")
}

func shortErr(err error) string {
	if err == nil {
		return ""
	}
	if len(err.Error()) > 120 {
		return err.Error()[:120]
	}
	return err.Error()
}

func (c *Client) authedGetOnce(path string, params url.Values) ([]byte, error) {
	if !c.tb.Take(c.cfg.TokenCost, 30*time.Second) {
		return nil, fmt.Errorf("rate limit: timed out waiting for tokens")
	}

	full := c.cfg.BaseURL + path
	if len(params) > 0 {
		full += "?" + params.Encode()
	}
	u, err := url.Parse(full)
	if err != nil {
		return nil, err
	}

	ts := fmt.Sprintf("%d", time.Now().UnixMilli())
	sig := signRequest(c.priv, ts, "GET", u.Path)

	req, err := http.NewRequest("GET", full, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("KALSHI-ACCESS-KEY", c.cfg.APIKeyID)
	req.Header.Set("KALSHI-ACCESS-SIGNATURE", sig)
	req.Header.Set("KALSHI-ACCESS-TIMESTAMP", ts)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	return body, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// ---------- market list ----------

type Market struct {
	Ticker     string `json:"ticker"`
	Status     string `json:"status"`
	CloseTime  string `json:"close_time"`
	Volume24h  string `json:"volume_24h_fp"`
	Volume     string `json:"volume_fp"`
	YesBid     string `json:"yes_bid_dollars"`
	YesAsk     string `json:"yes_ask_dollars"`
	NoBid      string `json:"no_bid_dollars"`
	NoAsk      string `json:"no_ask_dollars"`
	YesBidSize string `json:"yes_bid_size_fp"`
	NoBidSize  string `json:"no_bid_size_fp"`
	Rules      string `json:"rules_primary"`
}

// toBookInfo converts listing-level quotes to a BookInfo so classification can
// run with zero extra requests during the streaming gather.
func (m Market) toBookInfo() BookInfo {
	bi := BookInfo{Ticker: m.Ticker}
	if v, err := strconv.ParseFloat(m.YesBid, 64); err == nil && v > 0 {
		bi.YesBid = &v
		if s, err := strconv.ParseFloat(m.YesBidSize, 64); err == nil {
			bi.YesSize = s
		}
	}
	if v, err := strconv.ParseFloat(m.NoBid, 64); err == nil && v > 0 {
		bi.NoBid = &v
		if s, err := strconv.ParseFloat(m.NoBidSize, 64); err == nil {
			bi.NoSize = s
		}
	}
	return bi
}

type MarketsResp struct {
	Cursor  string   `json:"cursor"`
	Markets []Market `json:"markets"`
}

// gatherTickers walks the cursor chain with 1000-market pages, keeping only
// markets with any 24h volume (the traded set). The board has millions of
// zero-volume stubs; skipping them at gather time makes the sweep O(traded)
// instead of O(entire board). Cache to disk for fast re-scans.
func (c *Client) gatherTickers(cachePath string, refresh bool) ([]string, error) {
	if !refresh {
		if data, err := os.ReadFile(cachePath); err == nil {
			var t []string
			if json.Unmarshal(data, &t) == nil && len(t) > 0 {
				fmt.Printf("loaded %d tickers from cache %s\n", len(t), cachePath)
				return t, nil
			}
		}
	}

	var tickers []string
	seen := map[string]bool{}
	cursor := ""
	page := 0
	kept := 0
	skipped := 0
	t0 := time.Now()
	for {
		page++
		params := url.Values{}
		params.Set("limit", "1000")
		params.Set("status", "open")
		if cursor != "" {
			params.Set("cursor", cursor)
		}
		var body []byte
		var err error
		for attempt := 0; attempt < 4; attempt++ {
			body, err = c.authedGet("/markets", params)
			if err == nil {
				break
			}
			fmt.Fprintf(os.Stderr, "gather page %d attempt %d: %v\n", page, attempt+1, err)
			time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
		}
		if err != nil {
			return tickers, fmt.Errorf("gather page: %w", err)
		}
		var mr MarketsResp
		if err := json.Unmarshal(body, &mr); err != nil {
			return tickers, err
		}
		for _, m := range mr.Markets {
			if seen[m.Ticker] {
				continue
			}
			seen[m.Ticker] = true
			if !marketTraded(m) {
				skipped++
				continue
			}
			tickers = append(tickers, m.Ticker)
			kept++
		}
		if page%50 == 0 {
			fmt.Fprintf(os.Stderr, "gather page %d: kept %d / skipped %d (%s elapsed)\n", page, kept, skipped, time.Since(t0).Round(time.Second))
		}
		if mr.Cursor == "" {
			break
		}
		cursor = mr.Cursor
	}
	os.WriteFile(cachePath, mustJSON(tickers), 0644)
	fmt.Printf("gathered %d traded open markets (%d stubs skipped) in %s\n", len(tickers), skipped, time.Since(t0).Round(time.Second))
	return tickers, nil
}

// marketTraded reports whether a listed market has any 24h volume or a live
// quote — i.e. it actually traded, versus being a zero-volume stub. The quote
// fields arrive as fixed-point strings like "0.0000", so parse-numeric.
func marketTraded(m Market) bool {
	if f, err := strconv.ParseFloat(m.Volume24h, 64); err == nil && f > 0 {
		return true
	}
	if f, err := strconv.ParseFloat(m.YesBid, 64); err == nil && f > 0 {
		return true
	}
	if f, err := strconv.ParseFloat(m.YesAsk, 64); err == nil && f > 0 {
		return true
	}
	return false
}

// ---------- orderbook batch ----------

type BookLevel struct{ Price, Size string }

type Orderbook struct {
	Ticker    string `json:"ticker"`
	Orderbook struct {
		YesDollars [][]string `json:"yes_dollars"`
		NoDollars  [][]string `json:"no_dollars"`
	} `json:"orderbook_fp"`
}

type OrderbooksResp struct {
	Orderbooks []Orderbook `json:"orderbooks"`
}

type BookInfo struct {
	Ticker  string   `json:"ticker"`
	YesBid  *float64 `json:"yes_bid"`
	NoBid   *float64 `json:"no_bid"`
	YesSize float64  `json:"yes_size"`
	NoSize  float64  `json:"no_size"`
	Levels  [2]int   `json:"levels"`
	Sum     *float64 `json:"sum"`
}

func parseLevels(levels [][]string) (best *float64, size float64, n int) {
	for _, lv := range levels {
		if len(lv) < 2 {
			continue
		}
		var p float64
		if _, err := fmt.Sscanf(lv[0], "%f", &p); err != nil {
			continue
		}
		var s float64
		fmt.Sscanf(lv[1], "%f", &s)
		if best == nil || p > *best {
			b := p
			best = &b
		}
		size += s
		n++
	}
	return
}

// fetchBatch pulls up to 100 orderbooks in one call.
func (c *Client) fetchBatch(tickers []string) ([]BookInfo, error) {
	params := url.Values{}
	for _, t := range tickers {
		params.Add("tickers", t)
	}
	body, err := c.authedGet("/markets/orderbooks", params)
	if err != nil {
		return nil, err
	}
	var or OrderbooksResp
	if err := json.Unmarshal(body, &or); err != nil {
		return nil, err
	}
	out := make([]BookInfo, 0, len(or.Orderbooks))
	for _, ob := range or.Orderbooks {
		yb, ysz, yn := parseLevels(ob.Orderbook.YesDollars)
		nb, nsz, nn := parseLevels(ob.Orderbook.NoDollars)
		bi := BookInfo{Ticker: ob.Ticker, YesBid: yb, NoBid: nb, YesSize: ysz, NoSize: nsz, Levels: [2]int{yn, nn}}
		if yb != nil && nb != nil {
			s := *yb + *nb
			bi.Sum = &s
		}
		out = append(out, bi)
	}
	return out, nil
}

// ---------- token bucket ----------

type TokenBucket struct {
	mu     sync.Mutex
	cap    float64
	refill float64
	tokens float64
	last   time.Time
}

func NewTokenBucket(cap, refill float64) *TokenBucket {
	return &TokenBucket{cap: cap, refill: refill, tokens: cap, last: time.Now()}
}

func (tb *TokenBucket) Take(cost float64, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		tb.mu.Lock()
		now := time.Now()
		x := tb.tokens + now.Sub(tb.last).Seconds()*tb.refill
		if x > tb.cap {
			x = tb.cap
		}
		tb.tokens = x
		tb.last = now
		if tb.tokens >= cost {
			tb.tokens -= cost
			tb.mu.Unlock()
			return true
		}
		wait := (cost - tb.tokens) / tb.refill
		tb.mu.Unlock()
		sleep := time.Duration(wait * float64(time.Second))
		if sleep > 50*time.Millisecond {
			sleep = 50 * time.Millisecond
		}
		time.Sleep(sleep)
		if time.Now().After(deadline) {
			return false
		}
	}
}

// ---------- main ----------

func main() {
	flag.Usage = func() { printQuickHelp(os.Stdout) }

	helpShort := flag.Bool("h", false, "show quick help")
	helpLong := flag.Bool("help", false, "show quick help (alias of -h)")
	helpAll := flag.Bool("help-all", false, "show full manual")

	// WS mode: kalshi-scan --ws --tickers ... --duration 30s
	wsMode := flag.Bool("ws", false, "WebSocket real-time mode")
	schemaMode := flag.Bool("schema", false, "probability schema mode: scan, classify, narrow")
	wsDuration := flag.Duration("duration", 30*time.Second, "WS run duration")
	wsChannels := flag.String("channels", "orderbook_delta", "WS channels (comma-separated)")
	wsInterval := flag.Int("interval", 100, "WS conflation interval ms (0=realtime)")
	wsMinSum := flag.Float64("min-sum", 0.999, "flag books with yes_bid+no_bid >= this")
	tickersFlag := flag.String("tickers", "", "comma-separated market tickers for WS mode")
	statsEvery := flag.Duration("stats-every", 5*time.Second, "WS status print interval")
	dualAgentMode := flag.Bool("dual-agent", false, "run dual-agent live research + execution engine")
	agentDryRun := flag.Bool("dry-run", true, "dry-run mode for execution agent (simulate orders)")
	agentDuration := flag.Duration("agent-duration", 15*time.Second, "runtime duration for dual-agent prototype")
	agentSpaceFile := flag.String("space-file", defaultKalshiHome()+"/data/agent_space.json", "file path for common agent space state")
	tuiEnabled := flag.Bool("tui", true, "dual-agent: render live dashboard at the bottom of the terminal (auto-disables on non-TTY)")
	tuiTick := flag.Duration("tui-tick", 1000*time.Millisecond, "TUI dashboard heartbeat: redraw interval (default 1s = once per second)")
	schemaTargets := flag.String("targets-from-schema", "", "use GUARANTEED/TIGHT markets from schema JSON as targets")
	geminiKey := flag.String("gemini-key", os.Getenv("GEMINI_API_KEY"), "AI Studio key for the primary Gemini research pipeline (enables it)")
	openrouterKey := flag.String("openrouter-key", os.Getenv("OPENROUTER_API_KEY"), "OpenRouter BYOK key: routes gemma researcher/communicator through OpenRouter (free :free model router is the rate-limit/connection-drop backup)")
	orResearcherModel := flag.String("or-researcher-model", orResearcherModelDefault, "OpenRouter researcher model (Gemma 4 31B)")
	orCommunicatorModel := flag.String("or-communicator-model", orCommunicatorModelDefault, "OpenRouter communicator model (Gemma 4 26B)")
	orFreeBackup := flag.Bool("or-free-backup", true, "alternate to the :free model router on rate limits/connection drops (alternating exponential backoff)")
	geminiPoll := flag.Duration("gemini-poll", 20*time.Second, "Gemini researcher poll interval")
	geminiGrounding := flag.Bool("gemini-grounding", false, "enable Google Search grounding on Gemini research calls")
	geminiVerbose := flag.Bool("gemini-verbose", false, "log every Gemini research result to stderr")
	geminiVerLvl := flag.Float64("gemini-verifier-level", 0.7, "Gemini Decision-1 agreement magnitude: |verifier_level-2| must be >= this for ACTIVE (0.7 default; lower = more trades, higher = stricter)")
	wsBooks := flag.Bool("ws-books", true, "dual-agent: stream live orderbooks over WebSocket instead of REST polling")
	maxOrderSize := flag.Float64("max-order-size", 10, "max contracts per order (executor)")
	execMinEdge := flag.Float64("exec-min-edge", 0.03, "executor minimum edge to place (0.03 = 3c)")
	maxDailyLoss := flag.Float64("max-daily-loss", 25.0, "executor: stop trading for the day after this much potential loss exposure (USD)")
	maxRestingOrders := flag.Int("max-resting-orders", 20, "executor: hard cap on concurrently resting orders")
	killAfterLosses := flag.Int("kill-after-losses", 10, "executor: lock trading for the day after N consecutive edge-collapse pulls")
	vectorInfer := flag.Bool("vector-infer", false, "run kNN vector inference agent over agent space")
	vectorStore := flag.String("vector-store", defaultKalshiHome()+"/data/vectors.json", "vector database persistence path")
	vectorK := flag.Int("vector-k", 50, "number of kNN neighbors")
	vectorMinEdge := flag.Float64("vector-min-edge", 0.04, "minimum edge for vector-derived signals")
	vectorIndex := flag.String("vector-index", "hnsw", "vector index: hnsw (in-process HNSW) or exact (brute force)")
	vectorCapacity := flag.Int("vector-capacity", 200000, "HNSW max elements")
	vectorEFSearch := flag.Int("vector-ef-search", 256, "HNSW efSearch (higher = better recall, more latency)")
	importLabels := flag.String("import-labels", "", "import labeled production markets (labels.ndjson) into a vector store")
	importStore := flag.String("import-store", defaultKalshiHome()+"/data/vectors_prod_labeled.json", "vector store path for --import-labels (separate from live store)")
	labelAudit := flag.Bool("label-audit", false, "audit vector store label quality (settled vs proxy) and compute honest Brier")
	settleLabel := flag.Bool("settle-label", false, "pull /portfolio/settlements and stamp settled outcomes into the vector store")
	showBalance := flag.Bool("balance", false, "print Kalshi account balance and portfolio value")
	minLiq := flag.Float64("min-liq", 10, "schema: min liquidity score 0-100")
	minDepth := flag.Int("min-depth", 100, "schema: min combined contract depth")
	actionableOnly := flag.Bool("actionable", true, "schema: only GUARANTEED/ARB classes")
	maxPerSeries := flag.Int("max-per-series", 5, "schema: cap results per series ladder")
	schemaStreamN := flag.Int("schema-stream-every", 20000, "schema: flush partial shortlist every N traded markets walked")
	schemaStreamS := flag.Int("schema-stream-seconds", 60, "schema: flush partial shortlist at least every N seconds")
	schemaOut := flag.String("schema-out", defaultKalshiHome()+"/data/schema.json", "schema mode output file")
	refreshFlag := flag.Bool("refresh", false, "ignore ticker cache")
	baseURL := flag.String("base", "https://external-api.demo.kalshi.co/trade-api/v2", "API base URL")
	keyID := flag.String("key", os.Getenv("KALSHI_API_KEY_ID"), "Kalshi API key ID (or set KALSHI_API_KEY_ID)")
	keyDefault := "/home/user/.ssh/id_ed25519"
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		keyDefault = home + "/.ssh/id_ed25519"
	}
	keyPath := flag.String("keyfile", keyDefault, "path to private key (default: ~/.ssh/id_ed25519)")
	cores := flag.Int("cores", 0, "workers (default = NumCPU)")
	batch := flag.Int("batch", 100, "tickers per batch call")
	minSize := flag.Float64("min-size", 5, "minimum combined book size to list")
	topN := flag.Int("top", 30, "top N liquid markets")
	jsonOut := flag.String("out", defaultKalshiHome()+"/data/scan-go.json", "output file")
	flag.Parse()

	if handleHelpFlags(*helpShort, *helpLong, *helpAll) {
		return
	}

	// Import real production labels into a dedicated vector store. No network,
	// no orders -- pure local conversion of collected settled markets.
	if *importLabels != "" {
		runImportLabels(*importLabels, *importStore)
		return
	}

	// Label quality audit: report settled vs proxy split and honest Brier.
	if *labelAudit {
		runLabelAudit(*vectorStore)
		return
	}

	// Pull real settlements from Kalshi and stamp outcomes into the store.
	if *settleLabel {
		runSettleLabel(*baseURL, *keyID, *keyPath, *vectorStore)
		return
	}

	// Account balance check.
	if *showBalance {
		runBalance(*baseURL, *keyID, *keyPath)
		return
	}

	// Vector inference implies the dual-agent runtime.
	if *vectorInfer {
		*dualAgentMode = true
	}

	// Dual-agent prototype mode: research agent + execution agent over a shared AgentSpace.
	if *dualAgentMode {
		runDualAgentMode(dualAgentOpts{
			baseURL:         *baseURL,
			keyID:           *keyID,
			keyPath:         *keyPath,
			dryRun:          *agentDryRun,
			duration:        *agentDuration,
			spaceFile:       *agentSpaceFile,
			tui:             *tuiEnabled,
			tuiTick:         *tuiTick,
			targetFile:      *tickersFlag,
			schemaTargets:   *schemaTargets,
			maxOrderSize:    *maxOrderSize,
			minEdge:         *execMinEdge,
			maxDailyLoss:    *maxDailyLoss,
			maxResting:      *maxRestingOrders,
			killAfterLosses: *killAfterLosses,
			geminiKey:       *geminiKey,
			geminiPoll:      *geminiPoll,
			geminiGrounding: *geminiGrounding,
			geminiVerbose:   *geminiVerbose,
			geminiVerLvl:    *geminiVerLvl,
			openrouterKey:   *openrouterKey,
			orResearcher:    *orResearcherModel,
			orCommunicator:  *orCommunicatorModel,
			orFreeBackup:    *orFreeBackup,
			wsBooks:         *wsBooks,
			vectorInfer:     *vectorInfer,
			vectorStore:     *vectorStore,
			vectorK:         *vectorK,
			vectorMinEdge:   *vectorMinEdge,
			vectorIndex:     *vectorIndex,
			vectorCapacity:  *vectorCapacity,
			vectorEFSearch:  *vectorEFSearch,
		})
		return
	}

	if *wsMode {
		tickers := splitCSV(*tickersFlag)
		if len(tickers) == 0 {
			// Default to the deepest books from the last full scan
			data, err := os.ReadFile("/tmp/opencode/scan-go-full.json")
			if err == nil {
				var snap struct {
					Data []BookInfo `json:"data"`
				}
				if json.Unmarshal(data, &snap) == nil {
					sort.Slice(snap.Data, func(i, j int) bool {
						return snap.Data[i].YesSize+snap.Data[i].NoSize > snap.Data[j].YesSize+snap.Data[j].NoSize
					})
					for i, b := range snap.Data {
						if i >= 50 {
							break
						}
						tickers = append(tickers, b.Ticker)
					}
				}
			}
		}
		if len(tickers) == 0 {
			fmt.Fprintln(os.Stderr, "no tickers: pass --tickers or run a scan first")
			os.Exit(1)
		}
		cfg := WsConfig{
			WSURL:      "wss://external-api-ws.demo.kalshi.co/trade-api/ws/v2",
			APIKeyID:   *keyID,
			KeyPath:    *keyPath,
			Tickers:    tickers,
			Channels:   splitCSV(*wsChannels),
			Interval:   *wsInterval,
			StatsEvery: *statsEvery,
			MinSum:     *wsMinSum,
		}
		client, err := NewWSClient(cfg)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ws client:", err)
			os.Exit(1)
		}
		fmt.Printf("WS mode: %d markets, channels=%v, %s\n", len(tickers), cfg.Channels, *wsDuration)
		if err := client.Run(*wsDuration); err != nil {
			fmt.Fprintln(os.Stderr, "ws:", err)
			os.Exit(1)
		}
		return
	}

	// Schema mode: scan + classify + narrow
	if *schemaMode {
		workers := *cores
		if workers <= 0 {
			workers = runtime.NumCPU()
		}
		scfg := Config{
			BaseURL:    *baseURL,
			APIKeyID:   *keyID,
			KeyPath:    *keyPath,
			BatchSize:  *batch,
			Workers:    workers,
			TokenCost:  10,
			BucketCap:  600,
			RefillRate: 200,
		}
		sclient, err := NewClient(scfg)
		if err != nil {
			fmt.Fprintln(os.Stderr, "client:", err)
			os.Exit(1)
		}
		runSchemaMode(sclient, schemaOpts{
			workers:        workers,
			refresh:        *refreshFlag,
			minLiq:         *minLiq,
			minDepth:       *minDepth,
			actionableOnly: *actionableOnly,
			maxPerSeries:   *maxPerSeries,
			streamEvery:    *schemaStreamN,
			streamEveryS:   *schemaStreamS,
			out:            *schemaOut,
		})
		return
	}

	if *cores <= 0 {
		*cores = runtime.NumCPU()
	}

	cfg := Config{
		BaseURL:    *baseURL,
		APIKeyID:   *keyID,
		KeyPath:    *keyPath,
		BatchSize:  *batch,
		Workers:    *cores,
		TokenCost:  10,
		BucketCap:  600,
		RefillRate: 200,
		MinSize:    *minSize,
		TopN:       *topN,
	}

	client, err := NewClient(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "client:", err)
		os.Exit(1)
	}

	t0 := time.Now()
	tickers, err := client.gatherTickers("/tmp/opencode/tickers.json", *refreshFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "gather:", err)
		os.Exit(1)
	}
	fmt.Printf("tickers: %d (in %s)\n", len(tickers), time.Since(t0).Round(time.Millisecond))

	// build batches
	var batches [][]string
	for i := 0; i < len(tickers); i += cfg.BatchSize {
		end := i + cfg.BatchSize
		if end > len(tickers) {
			end = len(tickers)
		}
		batches = append(batches, tickers[i:end])
	}
	fmt.Printf("batches: %d, workers: %d\n", len(batches), cfg.Workers)

	// worker pool
	var mu sync.Mutex
	results := map[string]BookInfo{}
	var wg sync.WaitGroup
	ch := make(chan []string)
	errCh := make(chan error, 1024)

	for w := 0; w < cfg.Workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range ch {
				books, err := client.fetchBatch(b)
				if err != nil {
					errCh <- fmt.Errorf("batch head %s: %w", b[0], err)
					continue
				}
				mu.Lock()
				for _, bi := range books {
					results[bi.Ticker] = bi
				}
				mu.Unlock()
			}
		}()
	}

	ts := time.Now()
	for _, b := range batches {
		ch <- b
	}
	close(ch)
	wg.Wait()
	close(errCh)
	for e := range errCh {
		fmt.Fprintln(os.Stderr, "warn:", e)
	}
	dt := time.Since(ts)
	fmt.Printf("swept %d markets in %s (%.0f markets/s)\n", len(tickers), dt.Round(time.Millisecond), float64(len(tickers))/dt.Seconds())

	// rank
	ranked := make([]BookInfo, 0, len(results))
	for _, bi := range results {
		if bi.YesBid != nil || bi.NoBid != nil {
			ranked = append(ranked, bi)
		}
	}
	sort.Slice(ranked, func(i, j int) bool {
		return ranked[i].YesSize+ranked[i].NoSize > ranked[j].YesSize+ranked[j].NoSize
	})

	fmt.Println("\n=== TOP LIQUIDITY ===")
	shown := 0
	for _, b := range ranked {
		if b.YesSize+b.NoSize >= cfg.MinSize {
			fmt.Printf("  %-58s yes_bid=%.3f no_bid=%.3f sz=%.0f/%.0f\n",
				b.Ticker, fp(b.YesBid), fp(b.NoBid), b.YesSize, b.NoSize)
			shown++
			if shown >= cfg.TopN {
				break
			}
		}
	}

	fmt.Println("\n=== ARB CANDIDATES (sum >= 0.97) ===")
	for _, b := range ranked {
		if b.Sum != nil && *b.Sum >= 0.97 {
			fmt.Printf("  %-58s sum=%.3f yes_bid=%.3f no_bid=%.3f\n", b.Ticker, *b.Sum, fp(b.YesBid), fp(b.NoBid))
		}
	}

	out := map[string]any{
		"scanned": len(tickers),
		"books":   len(ranked),
		"seconds": dt.Seconds(),
		"data":    ranked,
	}
	os.WriteFile(*jsonOut, mustJSON(out), 0644)
	fmt.Printf("\nSaved %s (%d books)\n", *jsonOut, len(ranked))
}

func fp(p *float64) float64 {
	if p == nil {
		return -1
	}
	return *p
}

// sweepBooks runs the batch orderbook sweep across workers; returns ticker->BookInfo.
func sweepBooks(client *Client, tickers []string, workers int) map[string]BookInfo {
	var batches [][]string
	batch := 100
	for i := 0; i < len(tickers); i += batch {
		end := i + batch
		if end > len(tickers) {
			end = len(tickers)
		}
		batches = append(batches, tickers[i:end])
	}
	fmt.Printf("sweeping %d markets in %d batches, %d workers...\n", len(tickers), len(batches), workers)

	var mu sync.Mutex
	results := map[string]BookInfo{}
	var wg sync.WaitGroup
	ch := make(chan []string)
	errCh := make(chan error, 1024)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range ch {
				books, err := client.fetchBatch(b)
				if err != nil {
					errCh <- fmt.Errorf("batch head %s: %w", b[0], err)
					continue
				}
				mu.Lock()
				for _, bi := range books {
					results[bi.Ticker] = bi
				}
				mu.Unlock()
			}
		}()
	}
	ts := time.Now()
	for _, b := range batches {
		ch <- b
	}
	close(ch)
	wg.Wait()
	close(errCh)
	for e := range errCh {
		fmt.Fprintln(os.Stderr, "warn:", e)
	}
	fmt.Printf("sweep done in %s (%.0f mkts/s)\n", time.Since(ts).Round(time.Millisecond), float64(len(tickers))/time.Since(ts).Seconds())
	return results
}

// fetchRulesForSeries pulls rules_primary for series represented in the books
// (one rules fetch per representative ticker, batched via /markets/{t}).
func fetchRulesForSeries(client *Client, books map[string]BookInfo) map[string]string {
	// one representative ticker per series
	reps := map[string]string{}
	for t := range books {
		s := seriesOf(t)
		if _, ok := reps[s]; !ok {
			reps[s] = t
		}
	}
	fmt.Printf("fetching rules for %d series...\n", len(reps))
	out := map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	ch := make(chan string)

	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for series := range ch {
				t := reps[series]
				body, err := client.authedGet("/markets/"+t, nil)
				if err != nil {
					continue
				}
				var mr struct {
					Market struct {
						RulesPrimary string `json:"rules_primary"`
					} `json:"market"`
				}
				if json.Unmarshal(body, &mr) == nil {
					mu.Lock()
					out[series] = mr.Market.RulesPrimary
					mu.Unlock()
				}
			}
		}()
	}
	for s := range reps {
		ch <- s
	}
	close(ch)
	wg.Wait()
	return out
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// schemaOpts carries schema-mode configuration from main.
type schemaOpts struct {
	baseURL        string
	keyID          string
	keyPath        string
	workers        int
	refresh        bool
	minLiq         float64
	minDepth       int
	actionableOnly bool
	maxPerSeries   int
	out            string
	// Stream flush cadence: emit a partial schema.json every N markets or every
	// S seconds, whichever comes first, so the engine can trade mid-sync.
	streamEvery  int
	streamEveryS int
}

// streamFlush writes an atomic partial schema snapshot. The engine hot-reloads
// this file, so every write must be atomic (tmp + rename). Partial flushes
// include TIGHT so the engine can act on kNN-tradeable markets mid-sync; the
// final actionable-only write happens once the full board is walked.
func (o schemaOpts) streamFlush(all map[string]*ProbabilitySchema, f ProbFilter, scanned, books int) {
	// Streaming tier = candidate surfacing. Listing quotes only expose
	// top-of-book size, so the strict depth/liquidity bars from the final
	// sweep would wrongly hide every early find. Drop them here; the
	// refinement pass later applies the real, book-backed thresholds.
	f.OnlyActionable = false
	f.MinDepth = 0
	f.MinLiquidity = 0
	shortlist := make([]*ProbabilitySchema, 0, len(all))
	for _, s := range all {
		shortlist = append(shortlist, s)
	}
	ranked := Narrow(shortlist, f)
	if ranked == nil {
		ranked = []*ProbabilitySchema{}
	}
	out := map[string]any{
		"generated": time.Now().UTC().Format(time.RFC3339),
		"scanned":   scanned,
		"books":     books,
		"partial":   true,
		"shortlist": ranked,
	}
	tmp := o.out + ".tmp"
	if err := os.WriteFile(tmp, mustJSON(out), 0644); err == nil {
		_ = os.Rename(tmp, o.out)
	}
	classCounts := map[string]int{}
	for _, s := range shortlist {
		classCounts[s.SchemaClass]++
	}
	fmt.Printf("[schema] partial flush: scanned=%d all=%d shortlist=%d classes=%v -> %s\n",
		scanned, len(all), len(ranked), classCounts, o.out)
}

// runSchemaMode: streaming sweep. Markets are classified inline from the
// listing (quotes + rules are already in each page) and a partial schema.json
// is written on a cadence, so the engine can act on trades while the full
// board is still walking. The orderbook sweep then refines depth/liquidity and
// the final write replaces the partial.
func runSchemaMode(client *Client, o schemaOpts) {
	t0 := time.Now()

	if o.streamEvery <= 0 {
		o.streamEvery = 20000
	}
	if o.streamEveryS <= 0 {
		o.streamEveryS = 90
	}

	// Streaming gather + inline classification.
	scanned := 0
	booksCount := 0
	all := map[string]*ProbabilitySchema{}
	var mu sync.Mutex

	// ticker stream for the refinement sweep (gather only hands off traded ones)
	var tickers []string
	tickerSeen := map[string]bool{}

	lastFlush := time.Now()
	flush := func() {
		mu.Lock()
		f := ProbFilter{
			MinLiquidity:   o.minLiq,
			MinDepth:       float64(o.minDepth),
			OnlyActionable: o.actionableOnly,
			MaxPerSeries:   o.maxPerSeries,
		}
		o.streamFlush(all, f, scanned, booksCount)
		mu.Unlock()
	}

	walk := func(cursor string) (string, bool, error) {
		params := url.Values{}
		params.Set("limit", "1000")
		params.Set("status", "open")
		if cursor != "" {
			params.Set("cursor", cursor)
		}
		var body []byte
		var err error
		for attempt := 0; attempt < 4; attempt++ {
			body, err = client.authedGet("/markets", params)
			if err == nil {
				break
			}
			fmt.Fprintf(os.Stderr, "gather page retry: %v\n", err)
			time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
		}
		if err != nil {
			return "", false, err
		}
		var mr MarketsResp
		if err := json.Unmarshal(body, &mr); err != nil {
			return "", false, err
		}
		for _, m := range mr.Markets {
			scanned++
			if !marketTraded(m) {
				continue
			}
			bi := m.toBookInfo()
			det, winner := parseDeterministic(m.Rules)
			mu.Lock()
			all[m.Ticker] = classify(bi, det, winner, m.Rules)
			if !tickerSeen[m.Ticker] {
				tickerSeen[m.Ticker] = true
				tickers = append(tickers, m.Ticker)
			}
			mu.Unlock()
		}
		return mr.Cursor, mr.Cursor == "", nil
	}

	// Walk with periodic partial flushes.
	cursor := ""
	done := false
	for !done {
		var err error
		var last bool
		cursor, last, err = walk(cursor)
		if err != nil {
			fmt.Fprintln(os.Stderr, "gather:", err)
			break
		}
		done = last
		if scanned%o.streamEvery < 1000 || time.Since(lastFlush) >= time.Duration(o.streamEveryS)*time.Second {
			flush()
			lastFlush = time.Now()
		}
	}
	flush()
	_ = os.WriteFile(defaultKalshiHome()+"/data/tickers.json", mustJSON(tickers), 0644)
	fmt.Printf("gathered %d traded markets in %s\n", len(tickers), time.Since(t0).Round(time.Second))

	// Refinement pass: real orderbooks for depth/liquidity, then final classify.
	if len(tickers) > 0 {
		books := sweepBooks(client, tickers, o.workers)
		booksCount = len(books)
		for t, bi := range books {
			mu.Lock()
			old := all[t]
			var rules string
			if old != nil {
				rules = old.RuleExcerpt
			}
			det, winner := parseDeterministic(rules)
			all[t] = classify(bi, det, winner, rules)
			mu.Unlock()
		}
		flush()
	}

	// Final counts + write.
	counts := map[string]int{}
	for _, s := range all {
		counts[s.SchemaClass]++
	}
	fmt.Println("\nclass distribution:")
	for _, c := range []string{"GUARANTEED", "ARB_SELL", "ARB_BUY", "TIGHT", "NEUTRAL", "STALE", "DEAD"} {
		fmt.Printf("  %-12s %d\n", c, counts[c])
	}

	f := ProbFilter{
		MinLiquidity:   o.minLiq,
		MinDepth:       float64(o.minDepth),
		OnlyActionable: o.actionableOnly,
		MaxPerSeries:   o.maxPerSeries,
	}
	shortlist := make([]*ProbabilitySchema, 0, len(all))
	for _, s := range all {
		shortlist = append(shortlist, s)
	}
	final := Narrow(shortlist, f)
	out := map[string]any{
		"generated": time.Now().UTC().Format(time.RFC3339),
		"scanned":   scanned,
		"books":     booksCount,
		"shortlist": final,
	}
	os.WriteFile(o.out, mustJSON(out), 0644)
	fmt.Printf("\n=== NARROWED ACTION LIST (%d) ===\n", len(final))
	for i, s := range final {
		if i >= 40 {
			fmt.Printf("  ... and %d more\n", len(final)-40)
			break
		}
		fmt.Printf("  [%-11s] %-52s liq=%5.1f depth=%9.0f", s.SchemaClass, s.Ticker, s.LiquidityScore, s.YesSize+s.NoSize)
		if s.EdgePerCtr != nil {
			fmt.Printf(" edge/ctr=$%.3f", *s.EdgePerCtr)
		}
		if s.Winner != "" {
			fmt.Printf(" winner=%s", s.Winner)
		}
		fmt.Println()
	}
	fmt.Printf("Saved %s\n", o.out)
}

func mustJSON(v any) []byte {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return []byte("{}")
	}
	return b
}
