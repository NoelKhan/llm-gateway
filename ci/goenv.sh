#!/usr/bin/env bash
# Sourced by the ci scripts. Finds Go and keeps its caches inside the repo:
#   1. $GO if set; 2. Self-made's pinned toolchain in .local-ci/tools/go
#   (found by walking up from here, or via the main checkout of a git
#   worktree); 3. go on PATH (the public copy's CI uses actions/setup-go).
# Caches go to .local-ci/tools/{gopath,gocache,gomodcache} next to the
# pinned toolchain, else to .data/go/ in this project. Never ~/go.
_lgw_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

_lgw_tools() {
  local d=$_lgw_root common
  while [ "$d" != / ]; do
    [ -x "$d/.local-ci/tools/go/bin/go" ] && { echo "$d/.local-ci/tools"; return 0; }
    d=$(dirname "$d")
  done
  common=$(git -C "$_lgw_root" rev-parse --path-format=absolute --git-common-dir 2>/dev/null) || return 1
  [ -x "$(dirname "$common")/.local-ci/tools/go/bin/go" ] && echo "$(dirname "$common")/.local-ci/tools"
}

_lgw_cache_base=""
if [ -z "${GO:-}" ]; then
  if tools=$(_lgw_tools); then
    GO="$tools/go/bin/go"
    _lgw_cache_base=$tools
  elif command -v go >/dev/null 2>&1; then
    GO=$(command -v go)
  fi
fi
# Use the shared caches only if this process may write there (a sandbox may forbid it).
if [ -n "$_lgw_cache_base" ] && ! (mkdir -p "$_lgw_cache_base/gocache" && touch "$_lgw_cache_base/gocache/.probe") 2>/dev/null; then
  _lgw_cache_base=""
fi
if [ -n "$_lgw_cache_base" ]; then
  export GOPATH="${GOPATH_OVERRIDE:-$_lgw_cache_base/gopath}" GOCACHE="$_lgw_cache_base/gocache" GOMODCACHE="$_lgw_cache_base/gomodcache"
elif [ -z "${CI:-}" ] && [ -z "${GOMODCACHE:-}" ]; then  # keep a parent script's or hosted CI's paths
  export GOPATH="$_lgw_root/.data/go/path" GOCACHE="$_lgw_root/.data/go/cache" GOMODCACHE="$_lgw_root/.data/go/mod"
fi
export GOFLAGS="${GOFLAGS:--modcacherw}" GOTOOLCHAIN="${GOTOOLCHAIN:-local}"
if [ -n "${GO:-}" ]; then PATH="$(dirname "$GO"):$PATH"; export PATH; fi
export GO
