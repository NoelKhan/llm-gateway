# Runbook: llm-gateway stream completion

For `SLOErrorBudgetBurnPage` and `SLOErrorBudgetBurnTicket` with
`slo="llm-gateway-stream-completion"`.

**SLO:** 99% of LLM requests over a rolling 30 days are not cut off after the first byte. The SLI
is `gateway_upstream_errors_total{reason="mid_stream"}` over all `gateway_requests_total`.

**Why it exists:** once the gateway has sent the first byte of a streamed answer, the status is
already 200 and it cannot fall back to another target. A user who sees half an answer is failed,
but the availability SLO counts a success. Only this SLO sees it.

**What a page means:** one of three things, all of them a lot of broken answers and not a blip:

| Windows   | Cut share needed | Pages after about                                             |
| --------- | ---------------- | ------------------------------------------------------------- |
| 15 m, 5 m | over 20%         | 11 minutes with one stream in three cut, 5 with every one cut |
| 1 h, 5 m  | over 14.4%       | 54 minutes with one stream in six cut                         |
| 6 h, 30 m | over 6%          | 3.6 hours with one stream in ten cut                          |

The 15 m pair is on this SLO only, and also needs at least 10 cut streams in the 15 minutes. Below
about 0.06 requests a second it is slower or silent, and the other two pairs page as before. A single
restart that cuts every open stream should not page; about three minutes of nothing but cut streams
will. slo-compiler's `docs/fast-page-tier.md` has the numbers.

## 1. Confirm and scope (2 minutes)

```promql
# cut ratio now, per target
sum by (target) (rate(gateway_upstream_errors_total{job="llm-gateway",reason="mid_stream"}[5m]))
  / scalar(sum(rate(gateway_requests_total{job="llm-gateway"}[5m])))

# how many streams were cut in the last 15 minutes? (the 15 m pair needs 10)
sum(increase(gateway_upstream_errors_total{job="llm-gateway",reason="mid_stream"}[15m]))

# is the breaker opening? (it needs 3 consecutive failures, so spread-out cuts rarely open it)
gateway_breaker_state{job="llm-gateway"}
```

- **One target, every stream cut:** Ollama or that model is crashing mid-generation. Go to step 2.
- **Every target, some streams cut:** something between the gateway and Ollama cuts connections.
  Go to step 3.

## 2. A model crashes mid-generation

```sh
curl -s http://127.0.0.1:11434/api/ps          # is the model still loaded after each cut?
tail -100 ~/.ollama/logs/server.log | grep -iE 'error|panic|out of memory|terminated'
```

Out-of-memory kills during generation look like this: the model unloads mid-stream. Lower the
context length (`num_ctx`), use a smaller quantisation, or stop the other app that loads a second
large model. Until then, move the route's first target to a model that holds up.

## 3. Connections are cut between the gateway and Ollama

A proxy, VPN or sidecar with a per-connection byte cap or idle timeout cuts long streams; short
answers get through. Check whether the cut responses are the long ones (`max_tokens` or answer
length in the request log). Point the backend URL at Ollama directly (`LLM_GATEWAY_OLLAMA_URL`) to
confirm, then fix or remove the middlebox. Keep-alive makes it worse: every request on a reused
connection adds to the same byte count.

## 4. After recovery

- Clients see cut answers as a stream that ends without `[DONE]` (or `"done": true`). Ask the app
  owners whether their clients retried; this is the user-facing impact for the postmortem.
- **A cleared page is not proof of recovery.** It clears once the 5 m cut share has been at 20% or below
  (14.4% if the 1 h pair is firing too) for 5 minutes, not when cuts stop; the 30 m pair can keep it
  firing longer. A partial fix can clear it with one stream in eight still cut, and at low traffic a fault
  near 20% can still clear and fire again by chance. Close only when the cut ratio in step 1 is back to its normal level, about zero.
- A page from the 15 m pair on a short fault clears within about 10 minutes of the fix. The last 5 are a
  deliberate hold (`keep_firing_for`), so a page that is still on is not proof that streams are still cut.
