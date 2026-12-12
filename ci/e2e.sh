#!/usr/bin/env bash
# End to end against the fake backend: real binaries, real HTTP, no model.
# Usage: ci/e2e.sh OUT_DIR
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
OUT=${1:?out dir}
BIN=$PWD/.data/bin
GW=http://127.0.0.1:18088
export LLM_GATEWAY_CONFIG=config/e2e.yaml
DB="$OUT/e2e.sqlite"
cfg="$OUT/e2e.yaml"
{ echo "db: $DB"; cat config/e2e.yaml; } >"$cfg"
[ -x "$BIN/llm-gateway" ] || { echo "binaries missing: run the static stage first"; exit 1; }

pids=()
cleanup() { for p in "${pids[@]}"; do kill "$p" 2>/dev/null; done; wait 2>/dev/null; }
trap cleanup EXIT
fail() { echo "FAIL: $*"; exit 1; }
wait_up() { for _ in $(seq 50); do curl -fs "$1" >/dev/null 2>&1 && return 0; sleep 0.1; done; fail "$1 did not come up"; }

"$BIN/fake-ollama" -addr 127.0.0.1:18434 >"$OUT/fake.log" 2>&1 & pids+=($!)
KEY=$("$BIN/llm-gateway" keys add -config "$cfg" -name e2e) || fail "keys add"
TINY=$("$BIN/llm-gateway" keys add -config "$cfg" -name tiny -requests 1) || fail "keys add tiny"
"$BIN/llm-gateway" serve -config "$cfg" >"$OUT/gateway.log" 2>&1 & pids+=($!)
wait_up http://127.0.0.1:18434/api/version
wait_up $GW/healthz

post() { # post KEY PATH BODY -> headers in $OUT/h, body on stdout
  curl -s -D "$OUT/h" -H "Authorization: Bearer $1" -H 'Content-Type: application/json' -d "$3" "$GW$2"
}
hdr() { grep -i "^$1:" "$OUT/h" | tr -d '\r' | cut -d' ' -f2-; }
status() { head -1 "$OUT/h" | cut -d' ' -f2; }

code=$(curl -s -o /dev/null -w '%{http_code}' -d '{}' $GW/v1/chat/completions)
[ "$code" = 401 ] || fail "no key gave $code"
echo "ok   401 without a key"

start=$(date +%s)
body=$(post "$KEY" /v1/chat/completions '{"model":"demo","stream":true,"messages":[{"role":"user","content":"hi"}]}')
[ "$(status)" = 200 ] || fail "stream status $(status)"
[ "$(hdr X-Gateway-Target)" = fake/fast ] || fail "target $(hdr X-Gateway-Target)"
[ "$(hdr X-Gateway-Fallback)" = 1 ] || fail "no fallback header"
grep -q 'data: \[DONE\]' <<<"$body" || fail "stream not finished: $body"
[ $(( $(date +%s) - start )) -le 3 ] || fail "fallback too slow"
echo "ok   stream fell back slow -> broken -> fast and finished"

for _ in 1 2 3; do post "$KEY" /v1/chat/completions '{"model":"demo","stream":true,"messages":[{"role":"user","content":"again"}]}' >/dev/null; done
curl -s $GW/metrics >"$OUT/metrics.txt"
grep -q 'gateway_breaker_state{target="fake/slow"} 1' "$OUT/metrics.txt" || fail "breaker for fake/slow not open"
echo "ok   breaker opened for the slow target"

req='{"model":"demo","temperature":0,"messages":[{"role":"user","content":"cache me"}]}'
b1=$(post "$KEY" /v1/chat/completions "$req"); c1=$(hdr X-Cache)
b2=$(post "$KEY" /v1/chat/completions "$req"); c2=$(hdr X-Cache)
[ "$c1/$c2" = MISS/HIT ] && [ "$b1" = "$b2" ] || fail "cache $c1/$c2"
echo "ok   exact-match cache MISS then HIT, identical body"

out=$(curl -s -X POST -d '{"model":"fast","prompt":"hi","stream":false}' "$GW/k/$KEY/api/generate")
grep -q '"response":"Hello from fast"' <<<"$out" || fail "native generate via path key: $out"
curl -fs "$GW/k/$KEY/api/version" >/dev/null || fail "native version passthrough"
echo "ok   Ollama-native API with the key in the URL path"

post "$TINY" /v1/chat/completions '{"model":"fast","messages":[]}' >/dev/null
post "$TINY" /v1/chat/completions '{"model":"fast","messages":[]}' >/dev/null
[ "$(status)" = 429 ] && [ -n "$(hdr Retry-After)" ] || fail "request budget: status $(status)"
echo "ok   request budget: 429 with Retry-After $(hdr Retry-After)s"

curl -s $GW/metrics >"$OUT/metrics.txt"
for m in gateway_ttft_seconds_count gateway_fallbacks_total gateway_budget_rejections_total 'gateway_cache_requests_total{result="HIT"}'; do
  grep -q "^$m" "$OUT/metrics.txt" || fail "metric $m missing"
done
"$BIN/llm-gateway" keys list -config "$cfg" | tee "$OUT/keys.txt"
echo "e2e passed"
