#!/usr/bin/env bash
# shellcheck disable=SC2329  # stage_* functions are called indirectly
# llm-gateway local CI. Usage: ci/run.sh [--fast]   (STAGES=a,b to pick stages)
#   full : preflight, static, reproducible, unit, eval, e2e, live, eval_live, compose (live, eval_live
#          and compose skip without Ollama/Docker)
#   fast : preflight, static, reproducible, unit, eval; no network, no model, only loopback ports
#   eval : the replay set through the real binaries and production routes, gated on --min-score
#          (fake backend serving recorded answers); eval_live runs the same gate on Ollama
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
ROOT=$PWD
FAST=0
for a in "$@"; do
  case "$a" in
    --fast) FAST=1 ;;
    -h|--help) sed -n 2,4p "$0"; exit 0 ;;
    *) echo "unknown option: $a" >&2; exit 64 ;;
  esac
done
if [ -n "${STAGES:-}" ]; then
  IFS=',' read -r -a RUN_STAGES <<<"$STAGES"
elif [ "$FAST" = 1 ]; then
  RUN_STAGES=(preflight static reproducible unit eval)
else
  RUN_STAGES=(preflight static reproducible unit eval e2e live eval_live compose)
fi

RUN_ID="$(date +%Y%m%d-%H%M%S)"
OUT="$ROOT/.data/ci/$RUN_ID"
mkdir -p "$OUT"
# shellcheck source=ci/goenv.sh disable=SC1091
. "$ROOT/ci/goenv.sh"
RESULTS=()
FAILED=0

stage_preflight() {
  [ -n "${GO:-}" ] || { echo "Go not found: install it or put Self-made's pinned toolchain in .local-ci/tools/go"; return 1; }
  "$GO" version || return 1
  echo "GOCACHE=$("$GO" env GOCACHE)"
  "$GO" mod download && "$GO" mod verify
}

stage_static() {
  local unformatted
  unformatted=$(gofmt -l cmd internal) || return 1
  if [ -n "$unformatted" ]; then echo "gofmt needed:"; echo "$unformatted"; return 1; fi
  "$GO" vet ./... || return 1
  if command -v golangci-lint >/dev/null; then golangci-lint run ./... || return 1; else echo "golangci-lint not installed; skipped"; fi
  if command -v shellcheck >/dev/null; then shellcheck -x ci/*.sh || return 1; else echo "shellcheck not installed; skipped"; fi
  "$GO" build -o "$ROOT/.data/bin/" ./cmd/... && echo "built: $(ls "$ROOT/.data/bin")"
}

# The release binaries are reproducible: two clean builds give the same SHA-256 (see ci/release.sh).
stage_reproducible() {
  "$ROOT/ci/release.sh" "$OUT/dist-a" >/dev/null || return 1
  "$ROOT/ci/release.sh" "$OUT/dist-b" >/dev/null || return 1
  diff "$OUT/dist-a/SHA256SUMS" "$OUT/dist-b/SHA256SUMS" || { echo "release build is not reproducible"; return 1; }
  cat "$OUT/dist-a/SHA256SUMS"
  rm -rf "$OUT/dist-a" "$OUT/dist-b"
}

stage_unit() {
  "$GO" test -race -count=1 -coverprofile="$OUT/cover.out" ./... || return 1
  "$GO" tool cover -func="$OUT/cover.out" | tail -n 1
}

# The answer-quality floor for every route in config/gateway.yaml (ci/eval.sh).
EVAL_MIN_SCORE=${EVAL_MIN_SCORE:-0.9}
stage_eval() { "$ROOT/ci/eval.sh" "$OUT" --min-score "$EVAL_MIN_SCORE"; }
stage_eval_live() { "$ROOT/ci/eval.sh" "$OUT" --live --min-score "$EVAL_MIN_SCORE"; }
stage_e2e() { "$ROOT/ci/e2e.sh" "$OUT"; }
stage_live() { "$ROOT/ci/live.sh" "$OUT"; }

stage_compose() {
  if ! command -v docker >/dev/null || ! docker info >/dev/null 2>&1; then
    echo "SKIP: Docker is not running; compose file not checked"
    return 0
  fi
  docker compose -f deploy/compose.yaml config -q && echo "deploy/compose.yaml is valid"
}

for s in "${RUN_STAGES[@]}"; do
  if ! declare -F "stage_$s" >/dev/null; then echo "unknown stage: $s" >&2; exit 64; fi
  printf '== %s\n' "$s"
  start=$(date +%s)
  stage_"$s" >"$OUT/$s.log" 2>&1
  rc=$?
  dur=$(( $(date +%s) - start ))
  status=pass
  if [ $rc -eq 0 ] && grep -q '^SKIP:' "$OUT/$s.log"; then status=skip; fi
  if [ $rc -ne 0 ]; then status=fail; FAILED=1; fi
  tail -n 3 "$OUT/$s.log" | sed 's/^/   /'
  printf '   -> %s (%ss)\n' "$status" "$dur"
  RESULTS+=("$s|$status|$dur")
  [ $rc -ne 0 ] && break
done

{
  echo "# llm-gateway CI $RUN_ID"
  echo
  echo "| stage | result | seconds |"
  echo "|---|---|---|"
  for r in "${RESULTS[@]}"; do IFS='|' read -r n st d <<<"$r"; echo "| $n | $st | $d |"; done
} >"$OUT/report.md"
{
  printf '{"run":"%s","ok":%s,"stages":[' "$RUN_ID" "$([ $FAILED = 0 ] && echo true || echo false)"
  sep=""
  for r in "${RESULTS[@]}"; do IFS='|' read -r n st d <<<"$r"; printf '%s{"name":"%s","result":"%s","seconds":%s}' "$sep" "$n" "$st" "$d"; sep=","; done
  printf ']}\n'
} >"$OUT/report.json"
echo "report: $OUT/report.md"
exit $FAILED
