#!/usr/bin/env bash
# Live check against the real local Ollama. Skips when Ollama is not running.
# Usage: ci/live.sh OUT_DIR    (LLM_GATEWAY_LIVE_MODEL picks the model; default: route "fast")
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
OUT=${1:?out dir}
BIN=$PWD/.data/bin
OLLAMA=${LLM_GATEWAY_OLLAMA_URL:-http://127.0.0.1:11434}
if ! curl -fs -m 3 "$OLLAMA/api/version" >/dev/null 2>&1; then
  echo "SKIP: Ollama not reachable at $OLLAMA"
  exit 0
fi
tags=$(curl -fs "$OLLAMA/api/tags")
MODEL=${LLM_GATEWAY_LIVE_MODEL:-fast}
if [ "$MODEL" = fast ] && ! grep -q 'Qwen2.5-1.5B-Instruct-GGUF:Q3_K_M' <<<"$tags"; then
  MODEL=$(sed -n 's/.*"name":"\([^"]*\)".*/\1/p' <<<"$tags" | head -1)
fi
[ -n "$MODEL" ] || { echo "SKIP: Ollama has no models"; exit 0; }

cfg="$OUT/live.yaml"
sed -e "s#^listen:.*#listen: 127.0.0.1:18089#" -e "s#^db:.*#db: $OUT/live.sqlite#" config/gateway.yaml >"$cfg"
KEY=$("$BIN/llm-gateway" keys add -config "$cfg" -name live) || exit 1
"$BIN/llm-gateway" serve -config "$cfg" >"$OUT/live-gateway.log" 2>&1 &
pid=$!
trap 'kill $pid 2>/dev/null; wait 2>/dev/null' EXIT
for _ in $(seq 50); do curl -fs http://127.0.0.1:18089/healthz >/dev/null 2>&1 && break; sleep 0.1; done

echo "model: $MODEL"
body=$(curl -s -D "$OUT/live-h" -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d "{\"model\":\"$MODEL\",\"stream\":true,\"temperature\":0,\"max_tokens\":24,\"messages\":[{\"role\":\"user\",\"content\":\"Say hello in five words.\"}]}" \
  http://127.0.0.1:18089/v1/chat/completions)
grep -q 'data: \[DONE\]' <<<"$body" || { echo "FAIL: stream did not finish"; echo "$body" | tail -5; exit 1; }
echo "target: $(grep -i '^x-gateway-target' "$OUT/live-h" | tr -d '\r')"
out=$(curl -s -X POST -d "{\"model\":\"$MODEL\",\"prompt\":\"2+2=\",\"stream\":false,\"options\":{\"num_predict\":4}}" "http://127.0.0.1:18089/k/$KEY/api/generate")
grep -q '"done":true' <<<"$out" || { echo "FAIL: native generate: $out"; exit 1; }
curl -s http://127.0.0.1:18089/metrics >"$OUT/live-metrics.txt"
grep -E '^gateway_(ttft_seconds_(sum|count)|tokens_total)' "$OUT/live-metrics.txt"
"$BIN/llm-gateway" keys list -config "$cfg"
echo "live passed"
