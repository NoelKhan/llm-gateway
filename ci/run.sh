#!/usr/bin/env bash
# shellcheck disable=SC2329  # stage_* functions are called indirectly
# llm-gateway local CI. Usage: ci/run.sh [--fast]   (STAGES=a,b to pick stages)
#   full : preflight, static, unit, e2e, live, compose (live/compose skip without Ollama/Docker)
#   fast : preflight, static, unit; no network, no model, no ports beyond test loopback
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
  RUN_STAGES=(preflight static unit)
else
  RUN_STAGES=(preflight static unit e2e live compose)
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
  unformatted=$(gofmt -l .) || return 1
  if [ -n "$unformatted" ]; then echo "gofmt needed:"; echo "$unformatted"; return 1; fi
  "$GO" vet ./... || return 1
  if command -v golangci-lint >/dev/null; then golangci-lint run ./... || return 1; else echo "golangci-lint not installed; skipped"; fi
  if command -v shellcheck >/dev/null; then shellcheck -x ci/*.sh || return 1; else echo "shellcheck not installed; skipped"; fi
  "$GO" build -o "$ROOT/.data/bin/" ./cmd/... && echo "built: $(ls "$ROOT/.data/bin")"
}

stage_unit() {
  "$GO" test -race -count=1 -coverprofile="$OUT/cover.out" ./... || return 1
  "$GO" tool cover -func="$OUT/cover.out" | tail -n 1
}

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
