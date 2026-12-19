# Runbook: llm-gateway generation speed floor

For `SLOErrorBudgetBurnPage` and `SLOErrorBudgetBurnTicket` with
`slo="llm-gateway-tokens-per-second"`.

**SLO:** 99% of streamed responses over a rolling 30 days are generated faster than 10 tokens a
second after the first token. The SLI is the `le="10.0"` bucket of `gateway_tokens_per_second` over
its count. Like [ttft](ttft.md), it was 95% until llm-gameday showed a 95% target cannot page a
total breach within an hour.

Normal speeds on the M4 the routes were seeded on: Qwen2.5-1.5B about 100 tok/s, a 7B about
25 tok/s. Under 10 tok/s answers stream visibly slower than people read.

## 1. Confirm and scope (2 minutes)

```promql
# median and slowest-5% generation speed per target
histogram_quantile(0.5,  sum by (target, le) (rate(gateway_tokens_per_second_bucket{job="llm-gateway"}[5m])))
histogram_quantile(0.05, sum by (target, le) (rate(gateway_tokens_per_second_bucket{job="llm-gateway"}[5m])))

gateway_in_flight_requests{job="llm-gateway"}
```

- **Every target slow:** the machine is slow (thermal throttling, another GPU job, swapping). Go to
  step 2.
- **Slow only with many requests in flight:** parallel decoding shares the GPU. Go to step 3.
- **Slow on one model only:** a CPU fallback or a model that does not fit. Go to step 4.

## 2. The machine is slow

```sh
memory_pressure | tail -1
vm_stat | grep -E 'Swapouts|Pageouts'
top -l 1 -o cpu | head -15
```

Swapping makes generation fall off a cliff. Unload the models you do not need
(`ollama stop <model>`), or stop the process that is using the GPU or memory.

## 3. Too many parallel streams

Each extra stream on the same model shares the decode. llm-capacity-lab measured on an M4 that a
1.5B model keeps its floor at 4 to 8 streams and a 7B at 1 to 4. Above that, lower
`OLLAMA_NUM_PARALLEL` (requests then queue, which [ttft](ttft.md) sees instead) or cap the noisy
key with `llm-gateway keys budget`.

## 4. One model is slow

```sh
ollama ps        # PROCESSOR column: "100% GPU" is normal; a CPU share means it did not fit
```

A model partly on CPU runs at a fraction of its GPU speed. Use a smaller quantisation or free
memory. If the slow target is a fallback, check `gateway_fallbacks_total`: a primary that keeps
failing sends everyone to the slower model.

## 5. After recovery

The page clears once the 5 m window is clean. Record the speed before, during and after.
