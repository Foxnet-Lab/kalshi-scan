# kalshi-gemini — Gemini research/verify harness over opencode

Go harness that drives the **opencode service over HTTP** and the **Google AI
Studio (Gemini) API** directly. Model roles and free-tier quotas are verified
against the live API.

> Part of the `kalshi-scan` monorepo ([Foxnet-Lab/kalshi-scan]); lives in the
> `kalshi-gemini-harness/` directory. Build/run from that subdirectory (own
> `go.mod`, module `kalshigemini`). When `OPENROUTER_API_KEY` is set, verify
> and embedding calls route through OpenRouter BYOK (Decision-1 via
> `/alpha/decisions`, embeddings via `/v1/embeddings`) with direct Gemini
> fallback — matching the engine's transport.

## Models & roles (free tier, checked against the API)

| Model | Role | RPM | TPM | RPD |
|---|---|---|---|---|
| `gemini-3.1-flash-lite` | researcher | 15 | 250K | 500 |
| `gemini-3.5-flash-lite` | researcher | 15 | 250K | 500 |
| `gemma-4-26b-a4b-it` | communicator | 30 | 16K | 14.4K |
| `gemma-4-31b-it` | communicator | 30 | 16K | 14.4K |
| `gemini-embedding-2` | embedder (vector DB) | 100 | 30K | 1K |
| `gemini-decision-1` | verifier (Decisions API) | 200 | 50K | 10K |

## Build & run

```sh
export GEMINI_API_KEY=...
go build -o kalshi-gemini .

./kalshi-gemini status                     # probe the opencode service
./kalshi-gemini roles                      # print registry + quotas
./kalshi-gemini check                      # smoke-test every model
./kalshi-gemini verify "Will it resolve YES?" "market context..."
./kalshi-gemini research "topic..."        # researchers -> communicators -> embed -> verify
```

`--dry-run` and `--no-embed` flags exist on `research` for testing the loop
without burning quota.

## Free-tier safety

Every API call passes through `quota.go`, which enforces each model's
**RPM / TPM / RPD** with a per-model gate and day rollover. Output is emitted
only for what the API actually returned — no fabricated results.

Notes:
- The GenAI SDK's built-in `Decisions` service 404s (it resolves a wrong
  `api_version` path); `verify.go` talks to the Decisions API directly via
  `POST /v1beta/decisions` (verified live: calibrated level + confidence).
- `status` reads the opencode service password from
  `~/.config/opencode/service.json` and authenticates with HTTP basic auth.
