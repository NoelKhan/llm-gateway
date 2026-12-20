# llm-gateway

An OpenAI-compatible (and Ollama-compatible) gateway in Go for a local Ollama. It does the job a platform team's LLM gateway does: per-app API keys, daily token and request budgets, an exact-match cache, model fallback when a model is slow or down, and SRE telemetry (time to first token, tokens per second, cache hits, usage per key).

## Why

Every local AI app in this monorepo calls Ollama directly. Nobody can see which app used what, nothing stops one app from hogging the machine, and a slow cold model just hangs the caller. The gateway applies standard SRE tools to LLM traffic: rate limits and budgets, circuit breakers, fallbacks, RED metrics and traces. It also gives one dashboard for every app.

## Quick start

```bash
bash ci/run.sh --fast                 # builds .data/bin/{llm-gateway,fake-ollama}, runs vet + tests
.data/bin/llm-gateway keys add -name my-app -tokens 200000 -requests 2000   # prints lgw_... once
.data/bin/llm-gateway serve           # 127.0.0.1:8088 using config/gateway.yaml

curl -N http://127.0.0.1:8088/v1/chat/completions -H "Authorization: Bearer lgw_..." \
  -d '{"model":"fast","stream":true,"messages":[{"role":"user","content":"hello"}]}'
curl -s http://127.0.0.1:8088/metrics | grep ^gateway_
```

Go: in Self-made, `ci/goenv.sh` finds the pinned toolchain in `.local-ci/tools/go` and keeps `GOPATH`, `GOCACHE` and `GOMODCACHE` there. Elsewhere it uses `go` from `PATH`.

Optional dashboards: `docker compose -f deploy/compose.yaml up -d`, then run the gateway with `LLM_GATEWAY_LISTEN=0.0.0.0:8088 OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318`. Grafana is on :3000 (the `llm-gateway` dashboard is provisioned from `deploy/grafana/dashboards/`), Prometheus on :9090 and Jaeger on :16686.

Pointing existing apps at it: [docs/clients.md](docs/clients.md).

## What it does

| Feature         | How                                                                                                                                                                                                                                                                                                                                                                   |
| --------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Endpoints       | `POST /v1/chat/completions`, `/v1/embeddings`, `GET /v1/models`; Ollama-native `POST /api/chat`, `/api/generate`, `/api/embed`, `/api/embeddings`, plus `GET /api/tags`, `/api/version`; `/metrics`, `/healthz`                                                                                                                                                       |
| Auth            | `Authorization: Bearer lgw_...`, or the key in the path (`/k/lgw_.../api/chat`) for apps that only let you set a base URL. SQLite stores only SHA-256 hashes of keys.                                                                                                                                                                                                 |
| Budgets         | Daily tokens and requests per key (UTC day). When spent: `429` + `Retry-After` (seconds to UTC midnight). Checked at admission, so one request can overshoot.                                                                                                                                                                                                         |
| Routing         | `routes:` in YAML maps a requested model (or an alias such as `fast`) to ordered targets, each with its own `ttft_timeout`. Unrouted models pass straight to the default backend. `llm-gateway routes seed -bench leaderboard.sqlite` builds routes from edge-model-lab's Edge Bench numbers.                                                                         |
| Fallback        | Only **before the first byte**: on a connect error, `5xx`/`429`, or no first byte within the target's TTFT timeout. After the first byte the gateway is committed. A stream that breaks mid-way ends for the client as it is (no `[DONE]`), and is never retried or cached.                                                                                           |
| Circuit breaker | Per target: after N consecutive failures it is skipped for a cooldown, then one half-open trial.                                                                                                                                                                                                                                                                      |
| Cache           | Exact match on endpoint + canonical JSON body. Covers embeddings, non-streamed calls, and streams at `temperature: 0` (native: `options.temperature`). The tee buffer stores a stream only when it finished cleanly (`[DONE]` / `done:true`), and replays it byte for byte. `X-Cache: HIT/MISS/BYPASS`.                                                               |
| Telemetry       | `gateway_requests_total` (endpoint, model, key, code, cache), `gateway_request_duration_seconds`, `gateway_ttft_seconds` (to the first content token), `gateway_tokens_per_second`, `gateway_tokens_total` (per key), cache, fallback, upstream error, budget rejection and breaker-state series. OTel spans per request and per upstream attempt. JSON request logs. |

Response headers: `X-Gateway-Target` (backend/model that answered) and `X-Gateway-Fallback: 1` when it was not the first choice.

## Architecture

```
client ──► auth (SQLite key hash) ──► budget admit ──► cache lookup ──HIT──► replay bytes
                                                         │MISS/BYPASS
                                                         ▼
                      for each route target (breaker allows?):
                        send, wait ≤ ttft_timeout for first body byte
                        fail (connect / 5xx / 429 / timeout) → breaker.Failure, next target
                        first byte → COMMIT: headers + bytes stream to client
                                     tee → observer (SSE / NDJSON / JSON): first token, chunks, usage
                                     clean end → cache.Put; usage → SQLite + metrics
```

Code: `internal/gateway` (config, store, breaker, cache, observer, metrics, gateway, seed), `internal/fakeollama` (scriptable fake backend used by the tests and e2e), `cmd/llm-gateway`, `cmd/fake-ollama`.

## CI

`ci/run.sh [--fast]` runs these stages:

- preflight: Go and `go mod verify`
- static: `gofmt -l`, `go vet`, golangci-lint and shellcheck when installed, then build
- unit: `go test -race` against the fake SSE/NDJSON backend; this covers fallback timing, no fallback after the first byte, truncated streams, caching and budgets
- reproducible: builds the release binaries twice (`ci/release.sh`) and compares SHA-256 sums
- eval: 10 fixed prompts through every route in `config/gateway.yaml`, answered from recordings of the real models (`replay/cassettes/`); fails when a route scores under 0.9 or sends traffic to a model with no recording
- e2e: the real binaries against `fake-ollama` with curl
- live and eval_live: real Ollama; skip when Ollama is not running
- compose: `docker compose config`; skips without Docker

Reports go to `.data/ci/<run>/report.md`.

## Operating it

- **Runbooks**, one per SLO, linked from the alerts: [docs/runbooks/](docs/runbooks/).
- **Signed builds:** on the public repo, `release-attest.yml` builds the binaries, writes SPDX and CycloneDX SBOMs, and attests provenance. Check one with `gh attestation verify <binary> -R NoelKhan/llm-gateway`.
- **Changing a route or model:** record the replay set again with `ci/eval.sh <out dir> --record`.
- **Readiness review:** [llm-prr's review of this gateway](https://github.com/NoelKhan/llm-prr/blob/main/reviews/llm-gateway/review.md).

## Honest limits

- The eval set is 10 short prompts. It catches a wrong or broken route, not a subtle drop in quality.

- Token counts come from the upstream's usage block or Ollama's eval counts. When a stream has neither, the gateway estimates one token per content chunk and four request bytes per prompt token.
- Budgets are soft (checked at admission). Usage is written per request to SQLite. That is fine for one machine, not for a fleet of gateways.
- TTFT for non-streamed calls is not recorded, because the first byte only arrives with the whole answer. Their fallback uses `nonstream_timeout`.
- The cache is in memory, exact match and shared across keys. Cache hits cost no tokens.
- A fallback can change the model that answers, so quality can change too. The `X-Gateway-Target` header says which model answered.
- No semantic cache, PII redaction, per-key rate (QPS) limits or TLS (see ROADMAP).
