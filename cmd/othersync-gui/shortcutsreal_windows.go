//go:build windows

package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/windows"

	"github.com/otherworld-dev/othersync/internal/brand"
	"github.com/otherworld-dev/othersync/internal/psquote"
	"github.com/otherworld-dev/othersync/internal/shellns"
)

// Getting app shortcuts into the real Start menu where the package can't ask
// for it.
//
// Windows redirects a folder a packaged app makes directly under Start
// Menu\Programs into the package's private storage: the app sees its shortcuts
// there and Start never does (GitHub #16). The manifest excludes our folder
// from that, but Windows 10 is older than the exclusion and ignores it, and the
// Store build has to go without: the Store refuses the capability it needs.
//
// What always works is writing into a folder that really exists: only new
// folders are redirected. So a scheduled task, which runs outside the package,
// makes the real folder once and moves over whatever had been put in the
// private one. The private copy has to go as well. While it exists Windows
// keeps sending new files to it, real folder or not (measured with a test
// package on Windows 11, build 26300).

// exclusionMinBuild is the first Windows build that honours the manifest's
// virtualization:FileSystemWriteVirtualization.
const exclusionMinBuild = 20348

// startFolderRedirected reports whether this install's Start-menu folder is
// subject to the redirection above.
func startFolderRedirected(packaged, store bool, build uint32) bool {
	return packaged && (store || build < exclusionMinBuild)
}

func shortcutsRedirected() bool {
	return startFolderRedirected(packageFamilyName() != "", isStoreBuild(), windows.RtlGetVersion().BuildNumber)
}

// privateShortcutsDir is where Windows keeps the package's private copy of the
// folder real, "" when real is not under the roaming AppData folder.
func privateShortcutsDir(localAppData, roamingAppData, pfn, real string) string {
	if localAppData == "" || roamingAppData == "" || pfn == "" {
		return ""
	}
	rel, err := filepath.Rel(roamingAppData, real)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ""
	}
	return filepath.Join(localAppData, "Packages", pfn, "LocalCache", "Roaming", rel)
}

// settleMu keeps two shortcuts created together from both starting the task,
// and guards settleFailed: a task that never runs costs a 30-second wait, so one
// failure is remembered until the app restarts rather than paid for again with
// every app window opened.
var (
	settleMu     sync.Mutex
	settleFailed error
)

// settleShortcutsFolder makes sure the Start-menu folder is the real one and
// holds everything written so far. It does nothing where the folder isn't
// redirected, and costs two file checks once it has been done.
func settleShortcutsFolder() error {
	if !shortcutsRedirected() {
		return nil
	}
	real := shortcutsDir()
	private := privateShortcutsDir(os.Getenv("LOCALAPPDATA"), os.Getenv("APPDATA"), packageFamilyName(), real)
	if real == "" || private == "" {
		return errors.New("no Start menu folder")
	}
	settleMu.Lock()
	defer settleMu.Unlock()
	if !dirExists(private) && dirExists(real) {
		return nil
	}
	if settleFailed != nil {
		return settleFailed
	}
	if err := shellns.RunOutOfContainer("start-menu", settleScript(real, private)); err != nil {
		settleFailed = err
		return err
	}
	// With the private copy gone, what the app sees is the real folder.
	if dirExists(private) || !dirExists(real) {
		settleFailed = errors.New("the Start menu folder could not be made")
		return settleFailed
	}
	slog.Info("app shortcuts are in the real Start menu folder", "dir", real)
	return nil
}

// settleStrandedShortcuts moves shortcuts an earlier version left in the
// private copy. Run once at startup; an install with none is left alone.
func settleStrandedShortcuts() {
	if !shortcutsRedirected() {
		return
	}
	private := privateShortcutsDir(os.Getenv("LOCALAPPDATA"), os.Getenv("APPDATA"), packageFamilyName(), shortcutsDir())
	if private == "" || !holdsShortcut(private) {
		return
	}
	if err := settleShortcutsFolder(); err != nil {
		slog.Warn("could not move the app shortcuts into the Start menu", "brand", brand.Current.Name, "err", err)
	}
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// holdsShortcut reports whether dir has a .lnk directly in it.
func holdsShortcut(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.EqualFold(filepath.Ext(e.Name()), ".lnk") {
			return true
		}
	}
	return false
}

// settleScript renders the task's work: make real, move private's contents
// into it, remove private. The private copy of a file wins over a real one of
// the same name, as it is the one the app has been showing and updating. The
// private folder is removed only once no file is left in it, and a private file
// only once it has been copied, so nothing that can't be moved is lost. Nothing
// in here may stop the script early: the caller waits for the end of it.
func settleScript(real, private string) string {
	return fmt.Sprintf("$real = %s\r\n$private = %s\r\n", psquote.Quote(real), psquote.Quote(private)) +
		"try {\r\n" +
		"  [IO.Directory]::CreateDirectory($real) | Out-Null\r\n" +
		"  if ([IO.Directory]::Exists($private)) {\r\n" +
		// The listing spells short names like RUNNER~1 out in full, so the path
		// cut off the front of each name has to be spelled out too.
		"    $private = (New-Object IO.DirectoryInfo $private).FullName\r\n" +
		"    foreach ($d in @(Get-ChildItem -LiteralPath $private -Recurse -Force -Directory)) {\r\n" +
		"      $to = Join-Path $real $d.FullName.Substring($private.Length + 1)\r\n" +
		"      [IO.Directory]::CreateDirectory($to) | Out-Null\r\n" +
		"      [IO.File]::SetAttributes($to, $d.Attributes)\r\n" + // .icons stays hidden
		"    }\r\n" +
		"    foreach ($f in @(Get-ChildItem -LiteralPath $private -Recurse -Force -File)) {\r\n" +
		"      $to = Join-Path $real $f.FullName.Substring($private.Length + 1)\r\n" +
		"      try {\r\n" +
		"        if ([IO.File]::Exists($to)) { [IO.File]::SetAttributes($to, 'Normal') }\r\n" +
		"        [IO.File]::Copy($f.FullName, $to, $true)\r\n" + // attributes come too
		"        [IO.File]::SetAttributes($f.FullName, 'Normal')\r\n" +
		"        [IO.File]::Delete($f.FullName)\r\n" +
		"      } catch {}\r\n" +
		"    }\r\n" +
		// Deepest first and never recursive, so a file that turns up meanwhile
		// stops the removal instead of going with it.
		"    $dirs = @(Get-ChildItem -LiteralPath $private -Recurse -Force -Directory | ForEach-Object { $_.FullName }) + $private\r\n" +
		"    foreach ($d in @($dirs | Sort-Object -Property Length -Descending)) {\r\n" +
		"      try { [IO.File]::SetAttributes($d, 'Directory'); [IO.Directory]::Delete($d, $false) } catch {}\r\n" +
		"    }\r\n" +
		"  }\r\n" +
		"} catch {}\r\n"
}
