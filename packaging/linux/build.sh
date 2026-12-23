#!/usr/bin/env bash
# Builds OtherSync for Linux: the CLI (pure Go) and the Wails v3 GUI (needs the
# native GTK 4 + WebKitGTK 6.0 deps, see README.md). Run on a Linux machine from
# anywhere; paths are resolved relative to this script.
#
#   packaging/linux/build.sh
#   GUI_TAGS=gtk3 packaging/linux/build.sh       # GTK 3 + WebKit2GTK 4.1 instead
#   APP_VERSION=v1.2.3.0 packaging/linux/build.sh  # stamp a version ("dev" without)
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$ROOT"
mkdir -p bin

echo "==> CLI (pure Go, no cgo)"
CGO_ENABLED=0 go build -ldflags "-s -w" -o bin/othersync ./cmd/othersync

# The built frontend is committed, so Node is only needed after changing it.
if command -v npm >/dev/null; then
  echo "==> Frontend (Vite build, embedded into the GUI)"
  ( cd cmd/othersync-gui/frontend && npm ci && npm run build )
else
  echo "==> Frontend: no npm here, using the committed build"
fi

echo "==> GUI (Wails v3, cgo${GUI_TAGS:+, tags: $GUI_TAGS})"
# No -H windowsgui here (Windows-only); on Linux a plain build is a GUI app.
CGO_ENABLED=1 go build -tags "${GUI_TAGS:-}" \
  -ldflags "-s -w -X main.version=${APP_VERSION:-dev}" -o bin/nimbo-gui ./cmd/othersync-gui

echo
echo "Built:"
echo "  bin/othersync  (CLI)"
echo "  bin/nimbo-gui  (GUI)"
echo "Run the GUI: ./bin/nimbo-gui"
echo "Add it to the applications menu: packaging/linux/install.sh"
