# Runbook: llm-gateway availability

For `SLOErrorBudgetBurnPage` and `SLOErrorBudgetBurnTicket` with `slo="llm-gateway-availability"`.

**SLO:** 99% of LLM requests over a rolling 30 days do not answer with a 5xx status. The SLI is
`gateway_requests_total{code=~"5.."}` over all `gateway_requests_total`.

**What it does not see:** a stream that breaks after the first byte was already sent as 200 (see
[stream-completion](stream-completion.md)), and a primary target that fails before the first byte
is hidden by the fallback (`LLMGatewayFallbackSustained` sees that). If the gateway process is
down, it exports nothing and this alert goes quiet: check `up{job="llm-gateway"}` too.

## 1. Confirm and scope (2 minutes)

```promql
# error ratio now, by status code and route model
sum by (code, model) (rate(gateway_requests_total{job="llm-gateway",code=~"5.."}[5m]))
  / ignoring(code) group_left sum by (model) (rate(gateway_requests_total{job="llm-gateway"}[5m]))

# why the upstream attempts fail, per target
sum by (target, reason) (rate(gateway_upstream_errors_total{job="llm-gateway"}[5m]))

# open circuits (2 = open, 1 = half-open)
gateway_breaker_state{job="llm-gateway"} > 0
```

- **503 with error type `circuit_open`** in the response body: every target of a route has an open circuit. The
  route has run out of fallbacks. Go to step 2.
- **502 with `reason="connect"`**: the gateway cannot reach Ollama. Go to step 3.
- **504 or `reason="ttft_timeout"` on every target**: Ollama answers but too slowly for the route's
  `ttft_timeout`. Go to [ttft](ttft.md), step 2.
- **429**: not a 5xx, so not this alert. A key is over its budget (`llm-gateway keys list`).

## 2. Every target of a route is failing

```sh
# the gateway logs one JSON line per request to stderr; wherever you send it:
grep -E '"status":5[0-9]{2}' gateway.log | tail -20
curl -s http://127.0.0.1:11434/api/ps
```

The llm-gameday `mid-stream-cut-solo` drill is this case: a route with one target, whose streams
break, trips the breaker after 3 failures, and the gateway then answers 503 for 30 s at a time.

- If the route has only one target, add a second one (a different model, or the same model on
  another backend) in `routes:` and restart the gateway. A single-target route turns any upstream
  fault into 503s.
- If the model itself is broken (corrupt pull, bad template), re-pull it: `ollama pull <model>`.

## 3. Ollama is down or unreachable

```sh
curl -s -m 2 http://127.0.0.1:11434/api/version || echo "ollama down"
pgrep -fl ollama
```

Start Ollama again (`ollama serve`, or the menu-bar app). The breaker closes on its own after the
next successful half-open trial; no gateway restart is needed. If Ollama keeps dying, look at memory
pressure: two 7B models loaded at once on a 24 GB Mac can push it out.

## 4. After recovery

- The page keeps firing until the 5 m (and 30 m) windows are clean again: expect up to about 30
  minutes of "still firing" after a long incident. Do not silence it to make it stop.
- Note start, detection and recovery times. llm-gameday's `docs/examples/*.report.md` show the
  postmortem format.
