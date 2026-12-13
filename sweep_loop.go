package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"sync"
	"time"
)

// ---------- background schema sweep loop ----------
//
// The foreground schema walk pages the ENTIRE open board (millions of
// markets). Running that on a timer starves the live engine's research,
// executor, and ledger calls on the same API key. This loop instead:
//
//   - runs one FULL walk (discovering newly-traded markets) every `fullEvery`
//     passes (or when --refresh is set), and
//   - runs cheap FAST refresh passes in between: re-read the cached traded
//     ticker set (tickers.json), re-sweep real orderbooks for only those
//     markets, re-fetch per-series rules, re-classify, and atomically rewrite
//     schema.json — the file the engine's proxySchemaReload hot-reloads.
//
// The whole loop is throttled by its own token bucket (--schema-rpm, default
// 120 req/min) so other API consumers on the same key keep their share. Every
// schema.json write is atomic (tmp + rename) so the hot-reloader never reads a
// torn file.

// runSchemaMode dispatches schema mode: one-shot when no loop cadence is set,
// otherwise the throttled background loop.
func runSchemaMode(client *Client, o schemaOpts) {
	if o.loopEvery > 0 {
		runSchemaLoop(client, o)
		return
	}
	runSchemaPass(client, o, true)
}

// runSchemaLoop runs schema passes forever, sleeping loopEvery between them.
func runSchemaLoop(client *Client, o schemaOpts) {
	if o.loopEvery <= 0 {
		o.loopEvery = 10 * time.Minute
	}
	if o.fullEvery <= 0 {
		o.fullEvery = 6 // full board walk every 6th pass by default
	}
	fmt.Fprintf(os.Stderr, "[schema-loop] background sweep: every=%v full-walk-every=%d passes rpm=%.0f\n",
		o.loopEvery, o.fullEvery, o.rpm)
	pass := 0
	for {
		full := o.refresh || pass%o.fullEvery == 0
		p0 := time.Now()
		runSchemaPass(client, o, full)
		pass++
		fmt.Fprintf(os.Stderr, "[schema-loop] pass %d (%s) done in %s; sleeping %v\n",
			pass, map[bool]string{true: "FULL", false: "fast"}[full], time.Since(p0).Round(time.Second), o.loopEvery)
		time.Sleep(o.loopEvery)
	}
}

// runSchemaPass runs one schema pass. full=true walks the whole board;
// full=false reuses the cached traded set and only refreshes orderbooks/rules.
func runSchemaPass(client *Client, o schemaOpts, full bool) {
	if !full {
		runSchemaFastRefresh(client, o)
		return
	}
	runSchemaFullWalk(client, o)
}

// runSchemaFastRefresh is the cheap loop pass: books + rules + classify only
// for the known traded universe (cached in tickers.json), then the same final
// narrow + atomic write as the full walk. Falls back to a full walk if the
// cache is missing.
func runSchemaFastRefresh(client *Client, o schemaOpts) {
	cachePath := defaultKalshiHome() + "/data/tickers.json"
	data, err := os.ReadFile(cachePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[schema-loop] no ticker cache %s (%v); running full walk\n", cachePath, err)
		runSchemaFullWalk(client, o)
		return
	}
	var tickers []string
	if err := json.Unmarshal(data, &tickers); err != nil || len(tickers) == 0 {
		fmt.Fprintf(os.Stderr, "[schema-loop] ticker cache unusable; running full walk\n")
		runSchemaFullWalk(client, o)
		return
	}
	fmt.Fprintf(os.Stderr, "[schema-loop] fast refresh on %d cached traded markets\n", len(tickers))

	books := sweepBooks(client, tickers, o.workers)
	rules := fetchRulesForSeries(client, books)

	all := map[string]*ProbabilitySchema{}
	for t, bi := range books {
		rule := rules[seriesOf(t)]
		det, winner := parseDeterministic(rule)
		all[t] = classify(bi, det, winner, rule)
	}
	schemaFinalWrite(o, all, len(tickers), len(books))
}

// runSchemaFullWalk is the original one-shot sweep: page the whole board with
// streaming partial flushes, refine with real orderbooks, cache the traded
// set, then final narrow + atomic write.
func runSchemaFullWalk(client *Client, o schemaOpts) {
	t0 := time.Now()

	if o.streamEvery <= 0 {
		o.streamEvery = 20000
	}
	if o.streamEveryS <= 0 {
		o.streamEveryS = 90
	}

	scanned := 0
	booksCount := 0
	all := map[string]*ProbabilitySchema{}
	var mu sync.Mutex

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
	schemaFinalWrite(o, all, scanned, booksCount)
}

// schemaFinalWrite computes the class distribution, narrows the shortlist, and
// atomically writes schema.json (tmp + rename; the engine hot-reloads it).
func schemaFinalWrite(o schemaOpts, all map[string]*ProbabilitySchema, scanned, books int) {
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
		"books":     books,
		"shortlist": final,
	}
	tmp := o.out + ".tmp"
	if err := os.WriteFile(tmp, mustJSON(out), 0644); err == nil {
		_ = os.Rename(tmp, o.out)
	}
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
