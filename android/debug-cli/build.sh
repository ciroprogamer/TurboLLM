#!/usr/bin/env bash
# Builds tdbg for Android: dist/tdbg-android-arm64 (phones) and dist/tdbg-android-x86_64 (emulators).
# Pure Go, no cgo: one static binary per ABI, nothing to install on the phone. Needs Go 1.24+.
#
#   ./build.sh            both ABIs
#   ./build.sh arm64      one
#   VERSION=1.2.3 ./build.sh
set -euo pipefail
cd "$(dirname "$0")"

version="${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"
ldflags="-s -w -X turbollm.dev/tdbg/internal/cli.Version=${version}"
mkdir -p dist

build() {
  local goarch="$1" name="$2"
  local out="dist/tdbg-android-${name}"
  # GOOS=android is the phone's own target; a static linux binary runs there too, if this Go cannot build android
  # without cgo.
  if ! CGO_ENABLED=0 GOOS=android GOARCH="$goarch" go build -trimpath -ldflags "$ldflags" -o "$out" ./cmd/tdbg 2>/dev/null; then
    echo "GOOS=android needs cgo with this Go; building a static linux/${goarch} binary instead" >&2
    CGO_ENABLED=0 GOOS=linux GOARCH="$goarch" go build -trimpath -ldflags "$ldflags" -o "$out" ./cmd/tdbg
  fi
  echo "built $out ($(du -h "$out" | cut -f1), ${version})"
}

case "${1:-all}" in
  arm64) build arm64 arm64 ;;
  x86_64 | amd64) build amd64 x86_64 ;;
  all) build arm64 arm64; build amd64 x86_64 ;;
  *) echo "usage: $0 [arm64|x86_64|all]" >&2; exit 2 ;;
esac
