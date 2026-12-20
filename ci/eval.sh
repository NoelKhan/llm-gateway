#!/usr/bin/env bash
# Replay set and answer-quality gate for the routes in config/gateway.yaml.
# Usage: ci/eval.sh OUT_DIR [--live | --record] [--min-score N]
#   default : the real gateway binary with the production routes, in front of fake-ollama serving
#             replay/cassettes (answers recorded from the real models). No model, no network.
#             Fails when a route scores under the threshold, or when a route now sends traffic
#             to a model that has no recording (re-record after changing routes).
#   --live  : the same gate against the local Ollama; also says which answers drifted from the
#             recordings. Skips without Ollama.
#   --record: record replay/cassettes again from the local Ollama (every routed target model,
#             no fallback allowed), then gate on them.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
OUT=${1:?out dir}
shift
MODE=fake
MIN_SCORE=0.9
while [ $# -gt 0 ]; do
  case "$1" in
    --live) MODE=live ;;
    --record) MODE=record ;;
    --min-score) MIN_SCORE=$2; shift ;;
    *) echo "unknown option: $1" >&2; exit 64 ;;
  esac
  shift
done
mkdir -p "$OUT"
BIN=$PWD/.data/bin
for b in llm-gateway fake-ollama llm-replay; do
  [ -x "$BIN/$b" ] || { echo "binaries missing: run the static stage first"; exit 1; }
done
OLLAMA=${OLLAMA_URL:-http://127.0.0.1:11434}
FAKE=127.0.0.1:18435
GW=127.0.0.1:18089

# The production routes: route names to score, and the upstream models they can send traffic to.
ROUTES=$(sed -n 's/^  - model: *//p' config/gateway.yaml | tr -d "'\"" | paste -sd, -)
TARGETS=$(grep -oE "backend: ollama, model: '[^']+'" config/gateway.yaml | sed "s/.*model: '//; s/'$//" | sort -u | paste -sd, -)
[ -n "$ROUTES" ] && [ -n "$TARGETS" ] || { echo "no routes found in config/gateway.yaml"; exit 1; }
echo "routes:  $ROUTES"
echo "targets: $TARGETS"

pids=()
cleanup() { [ ${#pids[@]} -eq 0 ] || kill "${pids[@]}" 2>/dev/null; wait 2>/dev/null; }
trap cleanup EXIT
wait_up() { for _ in $(seq 100); do curl -fs "$1" >/dev/null 2>&1 && return 0; sleep 0.1; done; echo "FAIL: $1 did not come up"; exit 1; }

if [ "$MODE" = fake ]; then
  "$BIN/fake-ollama" -addr "$FAKE" -cassettes replay/cassettes >"$OUT/eval-fake.log" 2>&1 & pids+=($!)
  wait_up "http://$FAKE/api/version"
  export LLM_GATEWAY_OLLAMA_URL="http://$FAKE"
else
  if ! curl -fs -m 2 "$OLLAMA/api/version" >/dev/null 2>&1; then
    echo "SKIP: no Ollama at $OLLAMA"
    exit 0
  fi
  export LLM_GATEWAY_OLLAMA_URL=$OLLAMA
fi

# The production config, with its own database and port. Each mode starts from a fresh database, so
# a run can be repeated into the same OUT_DIR.
rm -f "$OUT/eval-$MODE.sqlite"*
cfg="$OUT/eval-$MODE-gateway.yaml"
{ echo "db: $OUT/eval-$MODE.sqlite"; grep -v '^db:' config/gateway.yaml; } >"$cfg"
KEY=$("$BIN/llm-gateway" keys add -config "$cfg" -name eval) || { echo "FAIL: keys add"; exit 1; }
LLM_GATEWAY_LISTEN=$GW "$BIN/llm-gateway" serve -config "$cfg" >"$OUT/eval-$MODE-gateway.log" 2>&1 & pids+=($!)
wait_up "http://$GW/healthz"

if [ "$MODE" = record ]; then
  "$BIN/llm-replay" record -gateway "http://$GW" -key "$KEY" -models "$TARGETS" -out replay/cassettes || exit 1
fi
"$BIN/llm-replay" run -gateway "http://$GW" -key "$KEY" -models "$ROUTES" \
  -cassettes replay/cassettes --min-score "$MIN_SCORE" -report "$OUT/eval-$MODE.md"
