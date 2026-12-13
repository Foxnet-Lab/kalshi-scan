# kalshi-scan

Single static Go binary: Kalshi research, scanning, and execution engine.
No Python runtime, no Postgres, no Redis, no sidecars — one executable with
everything in-process.

Monorepo layout:

```
kalshi-scan/                # this engine (own go.mod)
kalshi-gemini-harness/      # companion research/verify harness (separate go.mod,
                            # module kalshigemini): Drive the gemma research →
                            # communicate → embed → verify loop and check live
                            # model access. See its README for commands.
```

## What it does

- **Full-board scanning** — sweeps the entire open Kalshi board (millions of
  markets, most zero-volume stubs) via batched orderbook fetches across CPU
  cores. Skips non-traded stubs at gather time so the walk is O(traded).
  Classifies every book into a probability schema:
  `GUARANTEED / ARB_SELL / ARB_BUY / TIGHT / NEUTRAL / STALE / DEAD`.
- **Background schema sweeper** — a throttled `--schema-loop` runs forever
  (default every 10m, 120 req/min token-bucket cap so research/executor keep
  their API share). Pass 1 walks the board discovering newly-traded markets;
  passes 2–6 are cheap book refreshes over the cached traded set; the engine
  hot-reloads `schema.json` via `proxySchemaReload`, so targets grow live
  without a restart.
- **Gemma research stack via OpenRouter BYOK** — the primary research
  pipeline runs entirely through OpenRouter with your own key:
  - **Researcher:** Gemma 4 31B (`google/gemma-4-31b-it`), 2 parallel reads
  - **Communicator:** Gemma 4 26B (`google/gemma-4-26b-a4b-it`), structured
    JSON probability extraction
  - **Verifier:** Gemini Decision-1 via OpenRouter `/api/alpha/decisions`
    (200 RPM budget on BYOK; gemma-26B verifier is the fallback when no
    Decision-1 availability)
  - **Free model router backup** — on 429/402/5xx/timeouts/drops the client
    alternates to the `:free` variant of the same model with exponential
    backoff (1s → 30s cap), so quota pressure never stalls research.
  - All generation routes through `openrouter.ai` chat completions; the
    harness (`kalshi-gemini-harness`) also routes Decision-1 and embeddings
    (`gemini-embedding-2`) through the same BYOK connection.
- **Underwriter (bookie) agent** — before every bet the executor asks a
  free-router-first bookie for `{approved, max_contracts, max_price,
  min_edge_required, reason}`. The bookie can only tighten below the static
  caps, currently blocking thin-edge trades the raw edge math would accept.
- **Per-market position cap** — the executor hard-caps contracts held per
  ticker (`--max-contracts-per-market`, default 3) with a live operator
  override (`--pos-cap-scale`), so a repeated research read can never stack
  the whole runway on one thesis the way it once did (12× on a single market).
- **Deterministic rule solver** — parses market rules (e.g. "If 1+1 equals 2
  at the scheduled time, the market resolves to Yes"), evaluates the
  arithmetic, and tags the mathematically-guaranteed winning side.
- **Calibrated probability models** — EWMA tick volatility (RiskMetrics
  λ=0.94) on bid/ask mid-prices; reflection-principle barrier-hit
  probabilities for "will the high exceed strike" markets; Gutenberg-Richter
  + Poisson for quakes; diurnal-bridge for weather; daily-vol lognormal for
  FX; hazard rates for fee markets. Freshness-weighted confidence with
  per-feed staleness horizons.
- **Dual-agent architecture** — Research Agent, FeedHub (16 verified free
  external feeds), Execution Agent, an optional vector Inference Agent, and
  the Underwriter, all communicating through a thread-safe shared AgentSpace
  (JSON-persisted, autosaved every 15s, restored on restart so order activity
  and resting orders survive relaunches).
- **Live execution** — signed Kalshi V2 order placement (Ed25519), order
  lifecycle management, edge-collapse pulls, deterministic-signal priority,
  labeled-evidence gating on vector-derived signals, fee-aware edge (taker
  `0.07·P·(1−P)` subtracted before the edge gate), settlement alarm logging
  held-ticker resolutions, and reconcile that imports pre-existing resting
  orders from the exchange.
- **WebSocket feeds** — hand-rolled RFC6455 client (no external deps) for
  Kalshi orderbook deltas with conflation, plus Coinbase/Kraken streaming.
- **Vector store** — 48-dim market-state embeddings, in-process HNSW
  (cgo/hnswlib) or exact brute-force, Platt-calibrated kNN inference (with
  honest confidence ceiling 0.85), walk-forward Brier scoring, JSON
  persistence, settle-label stamping.

## Terminal dashboard (TUI)

In dual-agent mode a live dashboard renders at the bottom of the screen by
default. It never owns the log stream; logs keep printing as before, and it
disables itself when stdout is not a TTY. In tmux it renders in the pane.

- **Page 1 — Dashboard (Ctrl+Shift+1):** uptime, signal/book counts, order
  tallies, vector stats, bank ledger, top signals, **Next Close** panel (live
  countdown to the soonest-closing market with its bet info and the book's
  odds), Gemini research trail, event tail.
- **Page 2 — Live Agent Output (Ctrl+Shift+2):** fixed-order parallel
  columns, one per agent (`EXECUTOR | GEMINI | UNDERWRITER | SETTLE-ALARM |
  WS-BOOKS | SCHEMA | OTHER`), each streaming its own newest captured stderr
  lines side-by-side. GEMINI-RAW/VERIFY merge into the GEMINI column; columns
  stay in stable order regardless of which agents are active.
- Keys are read in raw mode via CSI-u modified-key sequences, with plain
  digit and Shift+digit fallbacks. More pages are reserved for 3+.

## Build

```
go build -o kalshi-scan .
```

Requires Go 1.21+. The HNSW index needs cgo (hnswlib fetched at build time);
build with `CGO_ENABLED=0` and `--vector-index=exact` for a pure-Go binary.

## Usage

```
kalshi-scan                                   # full-board liquidity scan
kalshi-scan --schema                          # classify + narrow to action list
kalshi-scan --schema --schema-loop            # throttled background sweep, forever
kalshi-scan --ws --tickers KXBTC1M-...        # live orderbook streaming
kalshi-scan --dual-agent --dry-run            # research + simulated execution
kalshi-scan --dual-agent --vector-infer --dry-run   # + vector kNN agent
```

The OpenRouter research stack is enabled with `--openrouter-key`
(env `OPENROUTER_API_KEY`); `--gemini-key` powers the Decision-1 verifier
path. `--underwriter` attaches the bookie agent. `--max-contracts-per-market`
and `--pos-cap-scale` control concentration. `--settle-alarm 30s` logs held
position resolutions.

Run `kalshi-scan --help-all` for the full manual: all flags, architecture,
feed registry, model documentation, and honest caveats.

### Safety

`--dry-run` defaults to **true**. Live orders require `--dry-run=false`.
Authentication: `--key` (API key ID) + `--keyfile` (Ed25519 private key).
Demo and production keys are environment-isolated. Multiple layers guard real
money: ticker verification against the exchange, fee-cleared edge gates,
per-market position caps, daily loss cap, resting-order cap, kill switch,
underwriter vetoes, and honest vector-confidence ceilings.

## First live order checklist

1. `--schema` to confirm targets exist and books are live
2. `--dual-agent --dry-run` — verify the executor's edge math on real books
3. `--dual-agent --dry-run=false --max-order-size 1` — smallest live size
4. Only scale size after verifying fills, pulls, and settlements behave

## Architecture notes

- **Auth**: `timestamp + METHOD + path` (query stripped) signed with Ed25519;
  demo/prod keys isolated; ±30s clock window.
- **Rate limits**: per-client token-bucket (read 600 cap / 200 per sec
  refill, default 10 tokens/request); the background sweeper gets its own
  low-RPM bucket (`--schema-rpm`); `authedGetN` backs off on remote 429s.
- **Orderbooks are bids-only** (`orderbook_fp.yes_dollars` / `no_dollars`,
  best bid = LAST element); asks are implied at `1 - opposite_bid`.
- **Order writes are V2-only**: `POST /portfolio/events/orders` with
  fixed-point dollar price strings; legacy V1 endpoints return 410.
- **Settlement**: demo environments can wedge — positions may fill and never
  determine. Check `/portfolio/settlements` before assuming profit (the
  `--settle-alarm` loop and `--settle-label` job exist for exactly this).

## Testing

```
go test ./...        # rule parser, barrier/weather/quake math, verifier gate,
                     # underwriter sizing/veto, position caps, TUI pages,
                     # OpenRouter fallback alternation, state restoration
go vet ./...
go build -race -o /tmp/scan-race . && /tmp/scan-race --dual-agent --dry-run ...  # race detector
```

## Status

Live trading enabled (real account): the engine has placed and filled live
orders, enforced the position cap, and routed the entire research stack
(Gemma 4 31B researcher → Gemma 4 26B communicator → Decision-1 verifier)
through OpenRouter BYOK with the free model router as the rate-limit
fallback. Research verdicts, underwriter decisions, and settlement alarms are
visible in the two-page TUI. Start any new size changes with
`--max-order-size 1` and re-verify the full place → fill → settle → label
loop before scaling.