# Pointing the monorepo's AI apps at the gateway

Both apps talk to Ollama's native API (`/api/generate`, `/api/chat`, `/api/embed`, `/api/tags`) and send no `Authorization` header. The gateway serves that API too, and accepts the key in the URL path (`/k/<key>/...`), so each app needs only one setting changed. Neither app's code changes.

```bash
bin=.data/bin/llm-gateway            # built by ci/run.sh (static stage)
$bin keys add -name local-repo-assistant -tokens 500000    # prints lgw_... once
$bin keys add -name offline-summariser -tokens 200000
$bin serve                           # 127.0.0.1:8088, config/gateway.yaml
```

## local-repo-assistant: one env var

```bash
export LRA_OLLAMA_URL="http://127.0.0.1:8088/k/lgw_xxx"
```

Its chat, generate and embedding calls now count against the `local-repo-assistant` key's budget. They appear per key in `gateway_tokens_total` and use the routes in `config/gateway.yaml`.

## offline-summariser: one flag

offline-summariser reads its Ollama URL from `--ollama-url`, not an environment variable:

```bash
bin/summarise --ollama-url "http://127.0.0.1:8088/k/lgw_yyy" ...
```

Checked on 2026-12-12 against the real gateway and Ollama: `Client.available()`, `tags()` and `generate("fast", ...)` all worked, and the gateway logged the call under the `offline-summariser` key. `fast` is a route alias: Qwen2.5-1.5B, with mistral:7b as fallback.

## OpenAI-compatible clients (selftape-coach, new apps)

```bash
export OPENAI_BASE_URL=http://127.0.0.1:8088/v1
export OPENAI_API_KEY=lgw_zzz
```

## Caveats

- A key in a URL can end up in shell history and process lists. This is fine on one machine; it is not a pattern for a shared network.
- Non-streamed native calls (all of these apps use `stream: false`) wait for the whole answer before the first byte arrives. Their fallback timeout is `nonstream_timeout` (300 s), not the TTFT timeout.
