# Production Deployment

One binary (`kalshi-scan`), one state directory (`~/.kalshi`), schema-driven
targets. Dry-run is hard-defaulted; real orders require deliberately removing
`--dry-run` from `run.sh`.

## Layout

```
~/.kalshi/
  data/
    schema.json        # live market shortlist (produced by `--schema` sweep)
    vectors.json       # vector store: settled outcomes + live snapshots
    agent_space.json   # shared agent state (signals, books, orders)
  logs/
    engine.log         # stderr: client warnings, API errors
    schema.log         # schema sweep output
  run.sh               # production launcher
  kalshi-engine.service  # optional systemd user unit
```

## Install

```bash
sudo install -m 0755 kalshi-scan /usr/local/bin/kalshi-scan
mkdir -p ~/.kalshi/data ~/.kalshi/logs
cp deploy/run.sh.example ~/.kalshi/run.sh && chmod +x ~/.kalshi/run.sh
```

## Daily operation

1. **Refresh the market shortlist** (fast box or cron; sweeps all open markets):
   ```bash
   kalshi-scan --schema --base https://api.elections.kalshi.com/trade-api/v2 \
     --key "$KALSHI_API_KEY_ID" --keyfile ~/.ssh/id_ed25519 \
     --schema-out ~/.kalshi/data/schema.json --refresh
   ```
2. **Run the engine** (dry-run):
   ```bash
   ~/.kalshi/run.sh           # foreground; or wrap in tmux / systemd
   ```
3. **Keep labels real** after positions settle:
   ```bash
   kalshi-scan --settle-label --base ... --key ... --keyfile ... \
     --vector-store ~/.kalshi/data/vectors.json
   ```
4. **Check the account**:
   ```bash
   kalshi-scan --balance --base ... --key ... --keyfile ...
   ```

## Safety model

- Ticker gate: executor verifies every ticker against the exchange before
  ordering; unknown tickers are research-only.
- Risk: `--max-daily-loss`, `--max-resting-orders`, `--kill-after-losses`,
  stale-signal sweeps, live balance check (orders capped at half balance).
- No synthetic books: no cached/live book = no trade.
- No built-in tickers: targets come only from schema/file sources.
- Reconciliation: 30s loop syncs order state with `/portfolio/orders` and
  `/portfolio/fills`; fills accrue against the daily loss budget.

## Going live

Edit `~/.kalshi/run.sh`, remove `--dry-run`. Start with `--max-order-size 1`
and the default $10 daily loss cap. Verify the full place→fill→settle→label
loop on one contract before scaling.
