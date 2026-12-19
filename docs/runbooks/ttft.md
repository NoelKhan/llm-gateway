# Runbook: llm-gateway time to first token

For `SLOErrorBudgetBurnPage` and `SLOErrorBudgetBurnTicket` with `slo="llm-gateway-ttft"`. The
related ticket `LLMGatewayTTFTHigh` (TTFT p95 over 1 s for 30 s, per target) usually fires first.

**SLO:** 99% of streamed responses over a rolling 30 days get their first content token within
1 s. The SLI is `gateway_ttft_seconds` (histogram, measured to the first content token, not the
first byte) with a 1 s threshold.

**Why 99%, not 95%:** at 95% a page needs a 72% bad ratio over the last hour, so even a total
breach (every request slow) took about 43 minutes to page. At 99% a total breach pages in about
9 minutes. llm-gameday's `slow-upstream` drill found this.

## 1. Confirm and scope (2 minutes)

```promql
# TTFT p95 per target, last 5 minutes
histogram_quantile(0.95, sum by (target, le) (rate(gateway_ttft_seconds_bucket{job="llm-gateway"}[5m])))

# share of streams slower than 1 s
1 - sum(rate(gateway_ttft_seconds_bucket{job="llm-gateway",le="1"}[5m]))
  / sum(rate(gateway_ttft_seconds_count{job="llm-gateway"}[5m]))

gateway_in_flight_requests{job="llm-gateway"}
```

- **Every request slow by about the same amount:** added latency on the path (network, proxy,
  an overloaded Mac). Go to step 2.
- **Slow requests come in bursts, one after each pause:** cold loads. Go to step 3.
- **Slow requests grow with in-flight count:** queueing on Ollama. Go to step 4.

## 2. The whole path is slow

```sh
time curl -s http://127.0.0.1:11434/api/generate -d '{"model":"<model>","prompt":"hi","stream":false,"options":{"num_predict":1}}' >/dev/null
```

If Ollama directly is fast, the slowness is between the gateway and Ollama (proxy, VPN, DNS). If
Ollama is slow too, check CPU and GPU load (`sudo powermetrics --samplers gpu_power -n 1`, Activity
Monitor) for another process using the GPU. A route's `ttft_timeout` turns very slow first tokens
into fallbacks; if the second target is also slow there is nothing to fall back to.

## 3. Cold loads and evictions

```sh
watch -n 2 'curl -s http://127.0.0.1:11434/api/ps'
```

If the model list changes every few seconds, another app is asking Ollama for a different model and
Ollama evicts yours to load it (llm-gameday's `cold-load-7b` drill: TTFT p95 from 0.2 s to 4.5 s).
Fixes: `OLLAMA_MAX_LOADED_MODELS=2` (if memory allows), `OLLAMA_KEEP_ALIVE=-1` for the routed
model, or move the other app to the gateway so both share one model.

## 4. Requests queue

Ollama serves `OLLAMA_NUM_PARALLEL` requests per model at a time; the rest wait. If in-flight
requests sit above that, lower concurrency at the clients, set a per-key request budget
(`llm-gateway keys budget`), or raise `OLLAMA_NUM_PARALLEL` (llm-capacity-lab has the measured
stream counts per model on an M4).

## 5. After recovery

The page clears once the 5 m window is clean. Record the TTFT p95 before, during and after.
