package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testUpdaterScript(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	return updaterScript(
		"https://example.invalid/v1.2.3.4/OtherSync.msix",
		"Nimbo_hthxzjrt90bbe",
		filepath.Join(dir, "othersync-update.log"),
		"NimboSelfUpdate",
		filepath.Join(dir, "othersync-update-task.xml"),
		"Nimbo", "Nimbo", `nimbo-gui\.exe`, "nimbo-gui",
		filepath.Join(dir, "othersync-update.vbs"),
	)
}

// The updater checks the relaunched app is still running and starts it again
// if not (the 0.4.1.412 update relaunched an app that died a second later).
func TestUpdaterScriptRetriesRelaunch(t *testing.T) {
	s := testUpdaterScript(t)
	for _, want := range []string{
		"app running after relaunch",
		"app not running after relaunch; starting it again",
		"Get-Process -Name 'nimbo-gui'",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("updater script is missing %q", want)
		}
	}
	// One initial launch plus at most two retries.
	if n := strings.Count(s, "explorer.exe 'shell:AppsFolder\\Nimbo_hthxzjrt90bbe!Nimbo'"); n != 2 {
		t.Errorf("explorer relaunch lines = %d, want 2 (first launch + the retry in the loop)", n)
	}
	// The watchdog runs after the install and before the task removes itself.
	install := strings.Index(s, "Add-AppxPackage")
	watch := strings.Index(s, "app running after relaunch")
	cleanup := strings.Index(s, "schtasks /delete")
	if !(install < watch && watch < cleanup) {
		t.Errorf("order install=%d watchdog=%d cleanup=%d, want install < watchdog < cleanup", install, watch, cleanup)
	}
}

// The whole script must parse: a syntax error would only show up mid-update,
// after the app has already been closed.
func TestUpdaterScriptParses(t *testing.T) {
	if _, err := exec.LookPath("powershell.exe"); err != nil {
		t.Skip("powershell.exe not available")
	}
	ps1 := filepath.Join(t.TempDir(), "updater.ps1")
	if err := os.WriteFile(ps1, []byte(testUpdaterScript(t)), 0o644); err != nil {
		t.Fatal(err)
	}
	check := `$errs = $null; $tokens = $null; ` +
		`[System.Management.Automation.Language.Parser]::ParseFile('` + ps1 + `', [ref]$tokens, [ref]$errs) | Out-Null; ` +
		`$errs | ForEach-Object { $_.ToString() }`
	out, err := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", check).CombinedOutput()
	if err != nil {
		t.Fatalf("running the parser: %v: %s", err, out)
	}
	if msg := strings.TrimSpace(string(out)); msg != "" {
		t.Fatalf("updater script has PowerShell syntax errors:\n%s", msg)
	}
}

// The download address comes from the update feed. Nothing in it may reach
// PowerShell as code.
func TestCheckUpdateURL(t *testing.T) {
	for _, ok := range []string{
		"https://github.com/otherworld-dev/OtherSync/releases/download/v0.5.0.419/OtherSync.msix",
		"https://downloads.example.com:8443/acme/Acme%20Cloud-0.5.0.7.msix?x=1&y=2",
	} {
		if err := checkUpdateURL(ok); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "OtherSync.msix", "https:///x.msix", "file:///C:/x.msix",
		"http://github.com/x.msix",
		"https://user:pass@example.com/x.msix",
		"https://example.com/$(calc).msix",
		"https://example.com/x.msix'; calc; '",
		`https://example.com/x.msix"`,
		"https://example.com/x`n.msix",
		"https://example.com/x\u2019.msix",
		"https://example.com/x y.msix",
		"https://example.com/x\r\ncalc",
	} {
		if err := checkUpdateURL(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if err := applyUpdate("https://example.com/$(calc).msix"); err == nil || !strings.Contains(err.Error(), "download address") {
		t.Errorf("applyUpdate didn't check the address first: %v", err)
	}
}

// A user name with an apostrophe is part of every path in the script.
func TestUpdaterScriptQuotesHomeFolder(t *testing.T) {
	home := `C:\Users\O'Brien\`
	s := updaterScript("https://example.invalid/x.msix", "Nimbo_x", home+"u.log", "T", home+"u.xml", "Nimbo", "Nimbo", "x", "x", home+"u.vbs")
	for _, want := range []string{`'C:\Users\O''Brien\u.log'`, `'C:\Users\O''Brien\u.xml'`, `'C:\Users\O''Brien\u.vbs'`} {
		if !strings.Contains(s, want) {
			t.Errorf("the script doesn't have %s, so it won't parse", want)
		}
	}
	if strings.Contains(s, "O'Brien") {
		t.Error("an unescaped home folder is left in the script")
	}
}
