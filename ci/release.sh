#!/usr/bin/env bash
# Build the release binaries reproducibly: ci/release.sh [OUT_DIR]   (default .data/dist)
# Static (CGO off; the SQLite driver is pure Go), -trimpath, no build id, VCS stamping off, so the
# same commit and Go version give byte-identical files on any machine. The release-attest
# workflow attests exactly these files; ci/run.sh builds them twice and compares the hashes.
set -euo pipefail
cd "$(dirname "$0")/.."
OUT=${1:-.data/dist}
# shellcheck source=ci/goenv.sh disable=SC1091
. ci/goenv.sh
[ -n "${GO:-}" ] || { echo "Go not found" >&2; exit 1; }
mkdir -p "$OUT"
rm -f "$OUT"/llm-gateway-* "$OUT"/SHA256SUMS
for target in linux/amd64 linux/arm64 darwin/arm64; do
  os=${target%/*} arch=${target#*/}
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch "$GO" build -trimpath -buildvcs=false \
    -ldflags='-s -w -buildid=' -o "$OUT/llm-gateway-$os-$arch" ./cmd/llm-gateway
done
if command -v sha256sum >/dev/null; then SUM=(sha256sum); else SUM=(shasum -a 256); fi
(cd "$OUT" && "${SUM[@]}" llm-gateway-* | tee SHA256SUMS)
