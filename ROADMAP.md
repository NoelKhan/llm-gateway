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
- Per-key QPS limits (x/time/rate) and concurrency caps per backend
- k6 smoke/load test stage
- Persist cache and usage counters across restarts; admin API for keys
- Put injection-range, llm-flight-recorder and lines-run behind the gateway
