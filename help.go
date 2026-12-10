package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
)

// handleHelpFlags prints the requested manual and returns true when main should exit.
func handleHelpFlags(short, long, all bool) bool {
	if all {
		printFullHelp(os.Stdout)
		return true
	}
	if short || long {
		printQuickHelp(os.Stdout)
		return true
	}
	return false
}

func printQuickHelp(w io.Writer) {
	fmt.Fprintln(w, `kalshi-scan - HEADHUNTER Kalshi research / execution engine (single static binary)

USAGE
  kalshi-scan [MODE FLAGS] [OPTIONS]

MODES
  (default)              Full-board scan: fetch books, rank liquidity, write --out JSON.
  --schema               Scan, classify into GUARANTEED/ARB/TIGHT/NEUTRAL/STALE/DEAD,
                         narrow, write --schema-out JSON.
  --ws                   WebSocket mode: stream orderbook deltas for --tickers.
  --dual-agent           Run research agents + execution agent over a shared AgentSpace.
  --dual-agent --vector-infer
                         Same, plus 48-dim vector store and kNN inference agent.
  --dual-agent --vector-infer --dry-run=false
                         LIVE mode: signed orders go to Kalshi. Use with care.

COMMON EXAMPLES
  kalshi-scan --cores 4 --top 30
  kalshi-scan --schema --min-liq 1 --min-depth 10 --actionable=false --schema-out /tmp/opencode/schema.json
  kalshi-scan --ws --tickers KXBTC1M-...,KXETH-... --duration 30s --channels orderbook_delta
  kalshi-scan --dual-agent --dry-run --agent-duration 30s
  kalshi-scan --dual-agent --vector-infer --dry-run --vector-index hnsw --vector-ef-search 256
  kalshi-scan --targets targets.json --dual-agent --dry-run=false   # LIVE ORDERS

SAFETY
  --dry-run defaults to true. Set --dry-run=false only when you mean to send real orders.
  Authentication uses --key (API key ID) and --keyfile (Ed25519 private key).

FLAGS (all)`)
	printFlagAppendix(w)
	fmt.Fprintln(w, `
Run 'kalshi-scan --help-all' for the full manual: architecture, target JSON schema,
feed registry, vector store tuning, output files, and caveats.`)
}

func printFullHelp(w io.Writer) {
	printQuickHelp(w)
	fmt.Fprint(w, `
================================================================================
FULL MANUAL
================================================================================

1. WHAT THIS BINARY IS
  One statically linked Go executable. It contains:
    - signed Kalshi V2 REST client (Ed25519, token-bucket rate limiting)
    - full-board scanner with batched orderbook fetches and worker pool
    - probability schema classifier + deterministic rule parser
    - hand-rolled RFC6455 WebSocket client for live orderbook deltas
    - 16 free external data feeds normalized into the shared agent space
    - Research Agent, Execution Agent, and optional vector Inference Agent
    - in-process HNSW vector index (hnswlib, Apache-2.0, cgo) with JSON persistence
  No Postgres, no Redis, no Python runtime, no sidecar services.

2. MODES IN DETAIL

  A. DEFAULT SCAN
     Fetches every open market ticker (cached at /tmp/opencode/tickers.json),
     sweeps orderbooks in batches across --cores workers, ranks by combined
     depth, prints the top --top markets and ARB candidates, and writes --out.

  B. --schema
     Same sweep, then every book is classified:
       GUARANTEED  deterministic rule + winning side known
       ARB_SELL    hit both bids above 1.00
       ARB_BUY     buy both implied asks below 1.00
       TIGHT       two-sided, spread <= 0.02, liquid
       NEUTRAL     two-sided but wide
       STALE       one-sided dust
       DEAD        no book
     Rules are fetched once per series (one representative ticker) and parsed.
     --min-liq and --min-depth are post-classification gates.
     --actionable keeps only GUARANTEED/ARB_*.
     --max-per-series caps results per series ladder.
     Output: JSON with generated, scanned, books, shortlist.

  C. --ws
     Connects to wss://external-api-ws.demo.kalshi.co/trade-api/ws/v2 with
     Ed25519 handshake. --channels defaults to orderbook_delta. --interval is
     conflation in ms (0 = realtime). --stats-every controls progress prints.
     Feeds from --tickers (CSV) or, if omitted, the deepest 50 books from
     /tmp/opencode/scan-go-full.json. --duration ends the run.

  D. --dual-agent
     Starts three concurrent components sharing one AgentSpace:
       Research Agent   - Coinbase spot + Open-Meteo weather + rule solver
       FeedHub          - 16 verified free feeds (see section 4)
       Execution Agent  - parses books, places orders on edge, pulls on thesis break
     Space state is flushed to --space-file as JSON. --agent-duration ends the run.

  E. --dual-agent --vector-infer
     Adds the Inference Agent. It snapshots every market state as a normalized
     48-dim vector, stamps forward-return proxy labels, fits Platt scaling,
     retrieves k nearest historical analogues, and publishes its own signal
     with Source=\"vector_knn\" into the same AgentSpace. The executor treats it
     like any other research source.

3. COMMON AGENT SPACE (--space-file JSON)
  signals       map[ticker]EnrichedSignal  - research-derived true probabilities
  books         map[ticker]BookSnapshot    - latest parsed orderbooks
  orders        map[orderID]ManagedOrder   - placed / resting / cancelled orders
  observations  map[feedID:key]FeedObservation - normalized external feed data
  audit_log     ordered AgentAuditEntry records
  updated       UTC timestamp

  EnrichedSignal fields that matter:
    true_prob_yes, confidence, target_side (yes/no), fair_price_yes/no,
    min_edge, max_buy_price, action (ACTIVE/PULL/NEUTRAL/EXPIRED), source,
    observed_value, strike_value, rationale, expires_at.

  Execution rules:
    place when (true probability - market ask) >= --exec-min-edge
    pull on explicit PULL signal, on edge collapse <= 0.5%, or after 30s resting.

4. FREE FEED REGISTRY (FeedHub)
  Streaming, no key, sub-second:
    coinbase_ws   wss://ws-feed.exchange.coinbase.com   ticker channel
    kraken_ws     wss://ws.kraken.com                   ticker channel
  REST, no key:
    coinbase_rest          Coinbase spot for BTC/ETH/SOL
    kraken_rest            Kraken ticker (ask/bid + OHLC)
    coingecko              CoinGecko simple price (rate limited, 60s poll)
    open_meteo             current weather, Fahrenheit
    frankfurter            ECB FX rates
    exchangerate           open.er-api.com FX rates
    mempool                mempool.space fee recommendations
    blockstream            blockstream.info fee estimates
    usgs                   earthquakes past hour (max magnitude)
    metar                  aviationweather.gov METAR (station temp/wind)
    nws_alerts             active NWS watches/warnings by area
    espn                   ESPN scoreboard (no key)
    fred                   FRED CSV series (monthly)
    bls                    BLS public API series (monthly)
  Geo-blocked / key-required and deliberately NOT wired: Binance (HTTP 451),
  Finnhub demo (401), CryptoCompare (401).

  Target JSON schema (--targets):
  [
    {
      "Ticker": "KXBTC1M-DEMO-T49000",
      "Series": "KXBTC1M",
      "Category": "crypto",
      "Feed": "coinbase_ws",
      "FeedKey": "BTC",
      "Strike": 49000,
      "CloseTime": "2026-12-10T04:00:00Z"
    }
  ]
  Category: crypto, weather, deterministic, fx, quake, metar, alerts,
            sports, econ, fees, book.
  FeedKey \"GLOBAL\" acts as a wildcard for broad feeds (usgs, espn).
  If --targets-from-schema is set, GUARANTEED and TIGHT entries from that
  schema JSON are converted into targets; --targets is ignored.

5. VECTOR STORE TUNING (--vector-infer)
  --vector-index=hnsw      in-process HNSW graph; default, ~1.1ms at 100k on a
                           modest 4-core x86; approximate (published recall ~0.995)
  --vector-index=exact     brute-force cosine, recall 1.0, fine below ~10k
  --vector-k               neighbours retrieved (default 50)
  --vector-ef-search       HNSW query breadth (default 256). Higher = better
                           recall, more latency. 512 costs measurably more.
  --vector-capacity        max elements before automatic 2x rebuild (default 200000)
  --vector-min-edge        minimum vector-derived edge before publishing
  --vector-store           JSON persistence path; graph rebuilds on load
  The 48-dim layout: 32 numeric book/research/time/momentum features followed
  by 16 token-hash text projections. All vectors are L2-normalized.

6. OUTPUT FILES
  --out                  default /tmp/opencode/scan-go.json
  --schema-out           default /tmp/opencode/schema.json
  --space-file           default /tmp/opencode/agent_space.json
  --vector-store         default /tmp/opencode/vectors.json
  ticker cache           /tmp/opencode/tickers.json (bypass with --refresh)

7. EXIT CODES
  0  normal completion, or help requested
  2  flag parse error / invalid option
  1  runtime failure (client init, gather, WS, etc.)

8. HONEST CAVEATS
  --dry-run simulates orders and synthesizes books when no real book is cached.
  Proxy labels are forward returns, not settled outcomes. Until real settlement
  labels accumulate, vector Brier scores measure consistency, not profitability.
  HNSW is approximate; use --vector-index=exact when a missed neighbour matters.
  Demo settlement can be wedged; positions may fill but never pay out.

9. RESEARCH & EXECUTION MODEL (v2, calibrated)
  The researcher no longer uses a hardcoded 50% annual vol with N(d) clamps.
  Everything below lives in models.go and is unit-tested in prob_test.go.

  A. EWMA TICK VOLATILITY (VolEstimator)
     Per-feed-key EWMA variance of log-returns (RiskMetrics lambda=0.94),
     expressed as per-hour vol. Seeded per asset class until 20+ ticks accrue:
       BTC 1.2%/hr   ETH 1.6%/hr   FX 0.02%/hr   default 0.5%/hr
     Input is the BID/ASK MID, not last-trade prints -- raw prints made the
     estimator read 7.4%/hr on Coinbase WS from bid/ask bounce alone.
     Ticks <1s apart are treated as one print burst and skipped for variance.
     Pathological returns are capped at (10%/hr)^2.

  B. BARRIER-HIT MODEL (ProbMaxAbove) - for "will the HIGH exceed strike" markets
     P(max over horizon >= strike) = 2*N(-ln(K/S) / (sigma*sqrt(T)))
     (reflection principle, driftless GBM). This is NOT the terminal-value
     N(d) the old model used -- those markets pay on the running MAX.
     If S >= K already, P = max(0.9, 0.5 + 0.5*P(terminal >= K)).
     Sanity anchors (verified in tests):
       spot $1k below strike, 15min left  -> ~0.02%
       spot $1 below strike, 15min left   -> ~99.7%   (0.02 sigma gap)
       spot AT strike                     -> high (touch already implies print)
     Monotone increasing in horizon and in vol.

  C. PER-DOMAIN MODELS (probFromObservation switch)
     usgs      Gutenberg-Richter + Poisson: P(>=1 quake >= M) from observed
               count/max in a 1h window, b=1.0, window-scaled.
     metar     Diurnal-bridge (ProbWeatherHighAbove): time-weighted, accepts
               forecast peak; noise sigma 1.6F/hr, forecast error 2F.
     fx        Daily-vol lognormal (0.6%/day -> /sqrt(24) hourly), NOT the old
               sigmoid that pinned FX at ~0.50 forever.
     mempool   Exponential hazard: 1 - exp(-0.15 * (v/K) * min(hours,4)).
     fred/bls  Sigmoid on relative gap, scale 200 (print uncertainty).
     The old universal sigmoid(((v-K)/K)*12) is retired.

  D. FRESHNESS-WEIGHTED CONFIDENCE
     ConfidenceModel(base, freshness, agreement) =
       base * (0.4 + 0.6*freshness) * (0.7 + 0.3*agreement)
     FreshnessScore decays linearly over a per-feed staleness horizon:
       coinbase/kraken ws+rest 30s, coingecko/mempool/usgs/nws/espn 2m,
       open-meteo/blockstream 5m, METAR 15m, FRED/BLS/FX 26h. Floor 0.15.
     Rationale strings now carry "vol/hr=...% fresh=..." so every published
     signal shows its inputs.

  E. EXECUTOR CHANGES (live-execution readiness)
     - OrderRequest.Price is now the V2 fixed-point dollar STRING ("0.7000"),
       not cents-int. The old int form was rejected by Kalshi V2 outright.
     - fetchBook parses the REAL orderbook_fp bids-only book:
         yes_dollars / no_dollars, level = [price, count_fp], best bid = LAST
         element. Asks are implied (yes_ask = 1 - best_no_bid).
     - placeOrder takes dollars; priceToFP snaps to 4dp and clamps to
       [0.0001, 0.9999].
     - Deterministic signals: MaxBuyPrice raised 0.85 -> 0.95 (any ask below
       0.95 is +5c on a $1 payout).
     - Dry-run mock book: for deterministic targets the ask is quoted just
       under MaxBuyPrice so edge math exercises end-to-end.

  F. CONCURRENCY FIX (AgentSpace.Snapshot)
     Snapshot() previously returned live map references after releasing the
     RLock; json.Marshal in SaveToFile then raced concurrent writers and
     fatal-error crashed the process (concurrent map iteration and map write).
     Snapshot now deep-copies signals/books/orders/observations/audit under
     the lock. Verified under -race.

  G. BOOK-ONLY RESEARCH (category "book")
     Markets with no free external feed (all TIGHT schema entries) are
     researched via their own book mid. Confidence is honestly 0.5 and
     MinEdge is 0.50 -- the model refuses to claim an edge it cannot source.
     They publish NEUTRAL and the executor passes on them by design.

  H. TARGETS FROM SCHEMA (--targets-from-schema)
     GUARANTEED entries -> Category "deterministic", rule text attached.
     TIGHT entries      -> Category "book".
     --max-order-size and --exec-min-edge now flow through to the executor.

  I. LIVE DASHBOARD (--tui, default true)
     Dual-agent mode draws a compact dashboard pinned to the bottom of a real
     terminal: uptime, signal/book counts, order tallies, top signals, and a
     rolling event tail. It redraws in place from an AgentSpace snapshot and a
     rolling event buffer, both read under the same locks as the agents.
     The dashboard never owns stdout: research/executor/feed logs keep printing
     normally. On a non-TTY (pipe, CI, log file) it auto-disables with zero
     output and zero behavior change; --tui=false disables it explicitly.
     Works in tmux, screen, and any full-screen terminal emulator.

9.1 MODEL LIMITS (read before trusting the numbers)
     - EWMA vol needs ~20 ticks to be meaningful; before that it is the seed
       value, and signals carry seed-based confidence.
     - The barrier model assumes driftless GBM; real BTC has drift and jumps.
     - METAR/O'Meteo weather models assume the day's high resolves on observed
       temp; Kalshi settlement sources can differ.
     - Everything is demo-tested. No live order has been sent from this binary
       yet; first live run should be --max-order-size 1 or 2.
`)
}

func printFlagAppendix(w io.Writer) {
	var lines []string
	flag.CommandLine.VisitAll(func(f *flag.Flag) {
		name, usage := flag.UnquoteUsage(f)
		def := f.DefValue
		if def == "" {
			def = `""`
		}
		placeholder := ""
		if name != "" {
			placeholder = " " + name
		}
		dash := "--"
		if len(f.Name) == 1 {
			dash = "-"
		}
		line := fmt.Sprintf("  %s%-22s%-12s %s (default: %s)", dash, f.Name, placeholder, usage, def)
		lines = append(lines, line)
	})
	sort.Strings(lines)
	fmt.Fprintln(w, "")
	for _, l := range lines {
		fmt.Fprintln(w, l)
	}
}
