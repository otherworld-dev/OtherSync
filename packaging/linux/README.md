# OtherSync on Linux — status & build

Nimbo's core is cross-platform Go and already compiles cleanly for Linux. The CLI
is fully usable today; the GUI builds with the Wails v3 native deps. Windows-only
OS integrations (on-demand files, Explorer overlays/menu) are absent on Linux for
now — handled by no-op stubs so everything still builds and runs.

## Status

| Area | Linux | Notes |
|---|---|---|
| Sync engine, diff, transfer, state | ✅ | Pure Go; `go build ./internal/...` is clean for `GOOS=linux`. |
| WebDAV transport, notify_push, capabilities | ✅ | Pure Go (incl. the push keepalive). |
| File watcher | ✅ | `fsnotify` → inotify on Linux (`watch_fsnotify.go`). |
| Account secrets (keychain) | ✅ | `zalando/go-keyring` → D-Bus **Secret Service** (gnome-keyring / KWallet). Needs a running, unlocked secret service; the sign-in screen says what to do without one. |
| Desktop notifications | ✅ | `beeep` → `notify-send`. |
| Autostart at login | ✅ | `~/.config/autostart/nimbo.desktop` (`autostart_linux.go`). |
| CLI (`othersync`) | ✅ | Login, sync, watch, ls/get/put/rm, repair, share, ignore, … |
| GUI (`nimbo-gui`) | 🟡 | Runs with GTK 4/WebKitGTK 6.0 (Ubuntu 24.04) and GTK 3/WebKit2GTK 4.1 (Ubuntu 22.04), checked in containers. Not yet used day to day on a real desktop (see below). |
| On-demand / virtual files | ❌ | Windows Cloud Files API only. Linux would need a FUSE/`kio`/`gvfs` approach (future). |
| Explorer overlays + context menu | ❌ | Windows shell extensions. Linux: Nautilus/Dolphin extensions (future). |
| In-place auto-update | ❌→🟡 | The App Installer feed is Windows-only. On Linux download the new AppImage, or use the package manager. |

## Building the CLI

Trivial — pure Go, no dependencies:

```bash
CGO_ENABLED=0 go build -o bin/othersync ./cmd/othersync
./bin/othersync login https://your.nextcloud
./bin/othersync sync ~/Nextcloud
```

## Building the GUI

Wails v3 uses GTK4 + WebKitGTK 6.0 via cgo, so build **on Linux** (no cross-compile
from Windows). Install the native deps first.

**Debian 13 / Ubuntu 24.04+:**
```bash
sudo apt install -y build-essential pkg-config libgtk-4-dev libwebkitgtk-6.0-dev
```
**Fedora:**
```bash
sudo dnf install -y gtk4-devel webkitgtk6.0-devel
```
**Arch:**
```bash
sudo pacman -S gtk4 webkitgtk-6.0
```

Plus Go (1.26+, see `go.mod`) and Node (18+). Then:

```bash
packaging/linux/build.sh      # CLI + frontend + GUI -> bin/
./bin/nimbo-gui
packaging/linux/install.sh    # optional: menu entry and icon, under ~/.local
```

Without Node, `build.sh` uses the built frontend that is in the repo.

Older distros without WebKitGTK 6.0 can build against GTK 3 + WebKit2GTK 4.1
instead (`libgtk-3-dev libwebkit2gtk-4.1-dev`):

```bash
GUI_TAGS=gtk3 packaging/linux/build.sh
```

The tray talks to the StatusNotifier service over D-Bus, so no appindicator
library is needed.

The crashes in WebKit as the windows loaded were a Wails bug (it finished
requests off the GTK thread) and are gone since v3.0.0-beta.26.

## Building the AppImage

```bash
packaging/linux/appimage.sh   # -> bin/OtherSync-<version>-x86_64.AppImage
```

Build it on Ubuntu 22.04: the result only starts on systems with the same C
library or a newer one. On anything else, let Docker do it, on a copy of the
tree in an Ubuntu 22.04 container:

```bash
packaging/linux/appimage-docker.sh [output folder]
```

- **What it needs to run:** x86_64, glibc 2.34 or newer, and the system's GTK 3 and
  WebKitGTK 4.1 (`libwebkit2gtk-4.1-0` on Debian and Ubuntu, `webkit2gtk4.1` on
  Fedora, `webkit2gtk-4.1` on Arch). It says so if they are missing. They are not
  bundled on purpose: app windows show pages from your server, so the web
  engine should be the one your distribution keeps patched. (WebKitGTK also has
  the paths to its helper programs compiled in, so it can't simply be moved.)
- **Tools:** [appimagetool](https://github.com/AppImage/appimagetool) 1.9.1 and
  the [type 2 runtime](https://github.com/AppImage/type2-runtime) 20251108, both
  MIT, downloaded from their release pages and checked against the SHA-256 in
  the script. The runtime is the start of the AppImage and has libfuse
  (LGPL-2.1), squashfuse, zstd, zlib, mimalloc and musl linked in. Their
  notices are in `appimage-notices.txt`, which goes into the AppImage. When you
  publish an AppImage, publish the libfuse and runtime source archives named in
  that file next to it, as the LGPL asks for the source from the same place.
- **Menu entry:** an AppImage doesn't add itself to the applications menu. Tools
  such as Gear Lever or AppImageLauncher do that with the desktop file and icon
  inside it.
- Starting at login and restarting use the `.AppImage` file itself, so turn
  "start at login" off and on again after moving it.

## Tray and flyout

- The tray needs a StatusNotifier host: KDE and Xfce have one, GNOME needs the
  AppIndicator extension (Ubuntu ships it).
- GNOME's extension opens the menu on a click, not the flyout. The menu's first
  entry, "Open OtherSync", opens the flyout.
- The flyout opens by the icon when the desktop says where the click was, else
  in the corner by the panel (top right, or bottom right with a bottom panel).
  Under **Wayland** an app can't place its own windows, so the desktop decides;
  `GDK_BACKEND=x11 nimbo-gui` goes through XWayland, where it can.

## Known Linux work items

- **Real desktops:** try the tray, the flyout and app windows on GNOME, KDE and
  Xfce, on X11 and Wayland. So far they have only run in containers.
- **More packages:** **Flatpak** (Flathub) and/or **.deb/.rpm**.
- **Updates:** wire the in-app "Check for updates" (already GitHub-backed) to the
  Linux artifact, or rely on the chosen package manager / AppImageUpdate.

## What deliberately won't be on Linux (for now)

On-demand/virtual files, Explorer status-icon overlays, and the right-click
"Share/keep/free" menu are Windows shell integrations. They're stubbed off
Windows so the app builds and runs; Linux file-manager equivalents are a separate
effort. Everything else — real two-way sync, selective sync, conflicts, versions,
trash, sharing, notifications, presence — is platform-neutral.
