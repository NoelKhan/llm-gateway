# Runbooks

One runbook per SLO. Each `SLOErrorBudgetBurnPage` and `SLOErrorBudgetBurnTicket` alert carries a
`runbook_url` annotation that points here. The SLOs live in
[llm-gameday](https://github.com/NoelKhan/llm-gameday) (`slo/llm-gateway.yaml`, compiled by
[slo-compiler](https://github.com/NoelKhan/slo-compiler)); the drills in that repo are where these
steps were tried.

| SLO                                                   | Target | Pages on                                  |
| ----------------------------------------------------- | ------ | ----------------------------------------- |
| [llm-gateway-availability](availability.md)           | 99%    | 5xx answers (Ollama down, circuit open)   |
| [llm-gateway-stream-completion](stream-completion.md) | 99%    | streams cut after the first byte          |
| [llm-gateway-ttft](ttft.md)                           | 99%    | first token later than 1 s                |
| [llm-gateway-tokens-per-second](tokens-per-second.md) | 99%    | generation slower than 10 tokens a second |

All four use the same multi-window burn rates: a page at 14.4x over 1 h (with a 5 m check) or 6x
over 6 h (with 30 m), a ticket at 3x over 1 day or 1x over 3 days.

Common first steps for every page:

```sh
curl -s http://127.0.0.1:8088/healthz                       # the gateway itself answers
curl -s http://127.0.0.1:11434/api/version                  # Ollama answers
curl -s http://127.0.0.1:11434/api/ps                       # which models are loaded right now
curl -s http://127.0.0.1:8088/metrics | grep -E '^gateway_(breaker_state|in_flight)'
```

A breaker state of 2 means open: that target is skipped for the cooldown (30 s by default), then
one trial request is let through.
