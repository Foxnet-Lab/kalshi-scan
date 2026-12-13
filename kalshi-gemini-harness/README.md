# kalshi-gemini — Gemini research/verify harness over opencode

Go harness that drives the **opencode service over HTTP** and the **Google AI
Studio (Gemini) API** directly. Model roles and free-tier quotas are verified
against the live API.

> Part of the `kalshi-scan` monorepo ([Foxnet-Lab/kalshi-scan]); lives in the
> `kalshi-gemini-harness/` directory. Build/run from that subdirectory (own
> `go.mod`, module `kalshigemini`). When `OPENROUTER_API_KEY` is set, verify
> and embedding calls route through OpenRouter BYOK (Decision-1 via
> `/alpha/decisions`, embeddings via `/v1/embeddings` with topic + researcher
> pool batched into ONE request) with direct Gemini fallback — matching the
> engine's transport.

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

`research` fingerprints the topic **and the whole researcher pool in a single
batched embedding request** (`embedTextsOR`), so N texts cost 1 API call
instead of N — the reason batching exists.

## Embedding batching

- `embedTextOR(ctx, client, s)` embeds one string.
- `embedTextsOR(ctx, client, []string{...})` embeds many strings in ONE
  OpenRouter `/v1/embeddings` call (`input` array), returning the shared
  vector dimension. `research` uses this with `[topic] + researcher pool`.

## Notes

- The GenAI SDK's built-in `Decisions` service 404s (it resolves a wrong
  `api_version` path); `verify.go` talks to the Decisions API directly via
  `POST /v1beta/decisions` (verified live: calibrated level + confidence).
  With `OPENROUTER_API_KEY`, Decision-1 routes through OpenRouter
  `/api/alpha/decisions` instead, with direct Gemini as fallback.