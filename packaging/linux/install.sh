#!/usr/bin/env bash
# Installs the GUI built by build.sh, its icon and its applications-menu entry
# under a prefix. The desktop file has to keep the executable's name: desktops
# match the running app's windows to it by that, which is where they get the
# icon from.
#
#   packaging/linux/install.sh             # into ~/.local
#   packaging/linux/install.sh /usr/local  # for everyone (as root)
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
PREFIX="${1:-$HOME/.local}"

install -Dm755 "$ROOT/bin/nimbo-gui" "$PREFIX/bin/nimbo-gui"
for size in 16 24 32 48 256; do
  install -Dm644 "$ROOT/packaging/msix/Assets/Square44x44Logo.targetsize-$size.png" \
    "$PREFIX/share/icons/hicolor/${size}x${size}/apps/othersync.png"
done
for doc in LICENSE cmd/othersync-gui/frontend/public/third-party-notices.txt; do
  install -Dm644 "$ROOT/$doc" "$PREFIX/share/doc/othersync/$(basename "$doc")"
done
desktop="$PREFIX/share/applications/nimbo-gui.desktop"
install -Dm644 "$ROOT/packaging/linux/nimbo-gui.desktop" "$desktop"
# The prefix's bin may not be in the desktop's PATH, so name the file in full.
# In an AppImage the path is only known at run time (see appimage.sh).
if [ -z "${KEEP_EXEC:-}" ]; then
  escaped=$(printf '%s' "$PREFIX/bin/nimbo-gui" | sed 's/[&|\\]/\\&/g')
  sed -i "s|^Exec=.*|Exec=\"$escaped\"|" "$desktop"
fi
# Menus that keep a cache notice the new icon once the folder's time changes.
touch "$PREFIX/share/icons/hicolor"
echo "Installed under $PREFIX"
