#!/usr/bin/env bash
# Builds bin/OtherSync-<version>-x86_64.AppImage. Run it on the OLDEST
# distribution the AppImage should start on (Ubuntu 22.04), as the binary needs
# at least the C library it was built with; README.md has a container command.
# Nothing is published.
#
#   packaging/linux/appimage.sh
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$ROOT"
[ "$(uname -m)" = x86_64 ] || { echo "only x86_64 is set up here" >&2; exit 1; }

# Pinned, from the projects' own release pages. Both are MIT; the runtime, which
# ends up in the AppImage, also has libfuse (LGPL-2.1), squashfuse, zstd, zlib,
# mimalloc and musl linked in. After changing the runtime, check its
# scripts/common/install-dependencies.sh and update tools/notices/texts.
TOOL_URL=https://github.com/AppImage/appimagetool/releases/download/1.9.1/appimagetool-x86_64.AppImage
TOOL_SHA256=ed4ce84f0d9caff66f50bcca6ff6f35aae54ce8135408b3fa33abfc3cb384eb0
RUNTIME_URL=https://github.com/AppImage/type2-runtime/releases/download/20251108/runtime-x86_64
RUNTIME_SHA256=2fca8b443c92510f1483a883f60061ad09b46b978b2631c807cd873a47ec260d

VERSION="$(tr -d '[:space:]' < packaging/msix/VERSION)"
TOOLS="$ROOT/bin/appimage-tools"
APPDIR="$ROOT/bin/OtherSync.AppDir"
OUT="$ROOT/bin/OtherSync-$VERSION-x86_64.AppImage"

fetch() { # url sha256 file
  if ! echo "$2  $3" | sha256sum --check --status 2>/dev/null; then
    curl -fsSL -o "$3" "$1"
    echo "$2  $3" | sha256sum --check --quiet
  fi
}
mkdir -p "$TOOLS"
fetch "$TOOL_URL" "$TOOL_SHA256" "$TOOLS/appimagetool"
fetch "$RUNTIME_URL" "$RUNTIME_SHA256" "$TOOLS/runtime"
chmod +x "$TOOLS/appimagetool"

# GTK 3 + WebKit2GTK 4.1: the pair that both older and current distributions
# have. GTK 4 + WebKitGTK 6.0 isn't on Ubuntu 22.04.
GUI_TAGS=gtk3 APP_VERSION="${APP_VERSION:-v$VERSION.0}" packaging/linux/build.sh

rm -rf "$APPDIR"
KEEP_EXEC=1 packaging/linux/install.sh "$APPDIR/usr"
install -Dm755 bin/othersync "$APPDIR/usr/bin/othersync"
install -Dm644 packaging/linux/appimage-notices.txt "$APPDIR/usr/share/doc/othersync/appimage-notices.txt"
install -m755 packaging/linux/AppRun "$APPDIR/AppRun"
cp "$APPDIR/usr/share/applications/nimbo-gui.desktop" "$APPDIR/"
cp "$APPDIR/usr/share/icons/hicolor/256x256/apps/othersync.png" "$APPDIR/othersync.png"
ln -s othersync.png "$APPDIR/.DirIcon"

# Unpack-and-run: containers have no FUSE for appimagetool to mount itself with.
ARCH=x86_64 APPIMAGE_EXTRACT_AND_RUN=1 "$TOOLS/appimagetool" \
  --no-appstream --runtime-file "$TOOLS/runtime" "$APPDIR" "$OUT"
echo "Built $OUT"
