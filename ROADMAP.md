# Roadmap

## v1 (done)

- Streaming pass-through (OpenAI `/v1` and Ollama native), keys, daily token/request budgets, RED + TTFT metrics
- Pre-first-byte fallback via YAML routes seeded from Edge Bench, per-target breaker, exact-match cache with tee buffer
- Grafana dashboard as code, optional Prometheus/Grafana/Jaeger compose stack, client docs
- SLO burn-rate alerts (with slo-compiler), proven by chaos drills in llm-gameday:
  status code, stream completion, TTFT and tokens-per-second SLOs. The first drill found that a client
  hanging up mid-stream counted as a backend failure and tripped the breaker (fixed).

## v2

- Semantic cache (embedding similarity, opt-in per key, with a wrong-answer evaluation before enabling)
- PII redaction on prompts and logs
- Per-key QPS limits (x/time/rate) and concurrency caps per backend. llm-capacity-lab's first run
  on an M4 suggests caps of 4 for qwen2.5-1.5B Q4_K_M and 1 for qwen2.5:7b at `OLLAMA_NUM_PARALLEL=1`
  (8 and 4 at 4) for TTFT p95 under 1 s; re-run the lab with the cap in place
- ~~k6 smoke/load test stage~~: done in llm-capacity-lab (a 30 s load through the gateway to
  fake-ollama in its full CI, and the measured sweep)
- Persist cache and usage counters across restarts; admin API for keys
- Put injection-range, llm-flight-recorder and lines-run behind the gateway
