# Runbook: llm-gateway stream completion

For `SLOErrorBudgetBurnPage` and `SLOErrorBudgetBurnTicket` with
`slo="llm-gateway-stream-completion"`.

**SLO:** 99% of LLM requests over a rolling 30 days are not cut off after the first byte. The SLI
is `gateway_upstream_errors_total{reason="mid_stream"}` over all `gateway_requests_total`.

**Why it exists:** once the gateway has sent the first byte of a streamed answer, the status is
already 200 and it cannot fall back to another target. A user who sees half an answer is failed,
but the availability SLO counts a success. Only this SLO sees it.

**What a page means:** at 99%, a page needs more than 14.4% of the last hour's responses cut. In
llm-gameday's `flaky-stream` drill a per-connection byte cap that cut about one response in six did
**not** page quickly once the windows held a full hour of history; it pages only after roughly 54
minutes. A page is a lot of broken answers, not a blip.

## 1. Confirm and scope (2 minutes)

```promql
# cut ratio now, per target
sum by (target) (rate(gateway_upstream_errors_total{job="llm-gateway",reason="mid_stream"}[5m]))
  / scalar(sum(rate(gateway_requests_total{job="llm-gateway"}[5m])))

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
- The page clears once the 5 m window is clean; the 30 m pair can keep it firing longer.
