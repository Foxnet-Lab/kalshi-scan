# kalshi-scan

Single static Go binary: Kalshi research, scanning, and execution engine.
No Python runtime, no Postgres, no Redis, no sidecars — one executable with
everything in-process.

## What it does

- **Full-board scanning** — sweeps all ~228k open Kalshi markets via batched
  orderbook fetches across all CPU cores (~2,000 markets/s sustained,
  account rate-limit bound). Classifies every book into a probability schema:
  `GUARANTEED / ARB_SELL / ARB_BUY / TIGHT / NEUTRAL / STALE / DEAD`.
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
  external feeds), Execution Agent, and an optional vector Inference Agent,
  all communicating through a thread-safe shared AgentSpace (JSON-persisted).
- **Live execution** — signed Kalshi V2 order placement (Ed25519), order
  lifecycle management, edge-collapse pulls, deterministic-signal priority,
  labeled-evidence gating on vector-derived signals.
- **WebSocket feeds** — hand-rolled RFC6455 client (no external deps) for
  Kalshi orderbook deltas with conflation, plus Coinbase/Kraken streaming.
- **Vector store** — 48-dim market-state embeddings, in-process HNSW
  (cgo/hnswlib) or exact brute-force, Platt-calibrated kNN inference,
  walk-forward Brier scoring, JSON persistence.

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
kalshi-scan --ws --tickers KXBTC1M-...        # live orderbook streaming
kalshi-scan --dual-agent --dry-run            # research + simulated execution
kalshi-scan --dual-agent --vector-infer --dry-run   # + vector kNN agent
```

In dual-agent mode a live terminal dashboard is drawn at the bottom of the
screen by default: uptime, signal/book counts, order tallies, top signals and a
rolling event tail. It never owns stdout — normal logs keep printing as before
— and silently disables itself when stdout is not a TTY (pipes, CI, logs).
Turn it off with `--tui=false`. In tmux it renders in the pane just like any
other full-screen terminal program.

Run `kalshi-scan --help-all` for the full manual: all flags, architecture,
feed registry, model documentation, and honest caveats.

### Safety

`--dry-run` defaults to **true**. Live orders require `--dry-run=false`.
Authentication: `--key` (API key ID) + `--keyfile` (Ed25519 private key).
Demo and production keys are environment-isolated.

## First live order checklist

1. `--schema` to confirm targets exist and books are live
2. `--dual-agent --dry-run` — verify the executor's edge math on real books
3. `--dual-agent --dry-run=false --max-order-size 1` — smallest live size
4. Only scale size after verifying fills, pulls, and settlements behave

## Architecture notes

- **Auth**: `timestamp + METHOD + path` (query stripped) signed with Ed25519;
  demo/prod keys isolated; ±30s clock window.
- **Rate limits**: token-bucket (read 600 cap / 200 per sec refill, default
  10 tokens/request); batch endpoints cost the same as singles — always
  batch.
- **Orderbooks are bids-only** (`orderbook_fp.yes_dollars` / `no_dollars`,
  best bid = LAST element); asks are implied at `1 - opposite_bid`.
- **Order writes are V2-only**: `POST /portfolio/events/orders` with
  fixed-point dollar price strings; legacy V1 endpoints return 410.
- **Settlement**: demo environments can wedge — positions may fill and never
  determine. Check `/portfolio/settlements` before assuming profit.

## Testing

```
go test ./...        # unit: rule parser, barrier math, weather, quakes, freshness, vol
go vet ./...
go build -race -o /tmp/scan-race . && /tmp/scan-race --dual-agent --dry-run ...  # race detector
```

## Status

Built and verified against the Kalshi demo environment. The demo settlement
engine has been observed wedged for 24h+ (positions fill but never
determine); treat demo balances as unreliable until settlements flow.
Production (real-money) trading is supported by the code path but has not
been exercised — start with `--max-order-size 1`.
