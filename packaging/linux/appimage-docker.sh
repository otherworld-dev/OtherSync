#!/usr/bin/env bash
# Builds the AppImage in an Ubuntu 22.04 container and puts it in a folder
# (default: bin/ in the repo). It works on a copy of the tree.
#
#   packaging/linux/appimage-docker.sh [output folder]
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
OUT="${1:-$ROOT/bin}"
mkdir -p "$OUT"
OUT="$(cd "$OUT" && pwd)"

docker run --rm --name "${CONTAINER:-othersync-appimage}" ${CPUS:+--cpus "$CPUS"} -v "$ROOT":/src:ro -v "$OUT":/out ubuntu:22.04 bash -c '
  set -euo pipefail
  export DEBIAN_FRONTEND=noninteractive
  apt-get update
  apt-get install -y --no-install-recommends build-essential pkg-config git file curl \
    ca-certificates desktop-file-utils libgtk-3-dev libwebkit2gtk-4.1-dev
  go=go1.26.3.linux-amd64.tar.gz
  curl -fsSLO "https://go.dev/dl/$go"
  echo "2b2cfc7148493da5e73981bffbf3353af381d5f93e789c82c79aff64962eb556  $go" | sha256sum --check
  tar -C /usr/local -xzf "$go"
  mkdir /build
  tar -C /src --exclude=./bin --exclude=./.git --exclude=node_modules -cf - . | tar -C /build -xf -
  PATH="/usr/local/go/bin:$PATH" GOFLAGS=-buildvcs=false /build/packaging/linux/appimage.sh
  cp /build/bin/*.AppImage /out/
'
ls -l "$OUT"/*.AppImage
