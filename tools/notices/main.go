// Command notices writes the third-party licence notices that ship with the
// apps, from the licence files of what is really compiled into each of them:
//
//	go run ./tools/notices
//
// Needs the frontend's node_modules (npm ci). tools/ci/check-generated.sh runs
// it and fails when a committed notices file is out of date, so a new or
// updated dependency can't ship without its notice.
//
// It also refuses a library whose licence it doesn't recognise as permissive.
// Check such a licence by hand before adding it to permissive below: OtherSync
// isn't under an open source licence itself, so a GPL library can't go in.
//
// What no package manager knows about (the font, the MinGW runtime, what the
// AppImage runtime links in, the Android libraries) is kept by hand in texts/.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	frontend    = "cmd/othersync-gui/frontend"
	textsDir    = "tools/notices/texts"
	desktopOut  = frontend + "/public/third-party-notices.txt"
	androidOut  = "android/app/src/main/assets/third-party-notices.txt"
	appImageOut = "packaging/linux/appimage-notices.txt"
)

// notice is one entry: a component and the licence texts that go with it.
type notice struct {
	name, source, text string
}

// target is one build whose compiled-in Go packages need notices.
type target struct {
	goos, goarch, tags string
	pkgs               []string
}

var desktopPkgs = []string{"./cmd/othersync-gui", "./cmd/othersync"}

var desktopTargets = []target{
	{"windows", "amd64", "", desktopPkgs},
	{"windows", "amd64", "production", desktopPkgs},
	{"linux", "amd64", "production", desktopPkgs},
	{"linux", "amd64", "production,gtk3", desktopPkgs},
}

// The two ABIs the Android app ships; each has its own SQLite driver. gomobile
// adds its bind runtime to what ./mobile itself imports.
var androidTargets = []target{
	{"android", "arm64", "", []string{"./mobile", "golang.org/x/mobile/bind/seq"}},
	{"android", "amd64", "", []string{"./mobile", "golang.org/x/mobile/bind/seq"}},
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}
}

func run() error {
	root, err := output(nil, "go", "list", "-m", "-f", "{{.Dir}}")
	if err != nil {
		return err
	}
	if err := os.Chdir(root); err != nil {
		return err
	}
	if err := checkGradle(); err != nil {
		return err
	}

	npm, err := npmNotices()
	if err != nil {
		return err
	}
	for _, out := range []struct {
		path, intro string
		targets     []target
		more        []notice
		texts       []string
	}{
		{desktopOut, "This app contains the third-party software listed here, for Windows and Linux.", desktopTargets, npm, []string{"inter", "is-promise", "mingw"}},
		{androidOut, "This app contains the third-party software listed here.", androidTargets, nil, []string{"android-apache", "android-play", "android-publicsuffix"}},
		{appImageOut, "The AppImage starts with a small runtime made of the third-party software listed here.\nWhat the app itself contains is in third-party-notices.txt.", nil, nil, []string{
			"appimage-runtime", "appimage-libfuse", "appimage-mimalloc", "appimage-musl", "appimage-squashfuse", "appimage-zlib", "appimage-zstd"}},
	} {
		all := out.more
		if out.targets != nil {
			mods, err := goNotices(out.targets)
			if err != nil {
				return err
			}
			all = append(all, mods...)
		}
		for _, name := range out.texts {
			n, err := handKept(name)
			if err != nil {
				return err
			}
			all = append(all, n)
		}
		if err := os.MkdirAll(filepath.Dir(out.path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(out.path, []byte(render(out.intro, all)), 0o644); err != nil {
			return err
		}
		fmt.Printf("%s: %d components\n", out.path, len(all))
	}
	return nil
}

// goNotices covers the Go standard library and every module with a package in
// one of the targets. A licence file in a folder between the package and the
// module root covers bundled code, so those are included as well.
func goNotices(targets []target) ([]notice, error) {
	type module struct {
		path, version, dir string
	}
	files := map[module]map[string]bool{}
	for _, t := range targets {
		args := append([]string{"list", "-deps", "-tags", t.tags, "-f",
			"{{with .Module}}{{if not .Main}}{{.Path}}\t{{.Version}}\t{{.Dir}}\t{{$.Dir}}{{end}}{{end}}"}, t.pkgs...)
		out, err := output([]string{"GOOS=" + t.goos, "GOARCH=" + t.goarch, "CGO_ENABLED=1"}, "go", args...)
		if err != nil {
			return nil, err
		}
		for line := range strings.Lines(out) {
			f := strings.Split(strings.TrimSpace(line), "\t")
			if len(f) != 4 {
				continue
			}
			m := module{f[0], f[1], f[2]}
			if files[m] == nil {
				files[m] = map[string]bool{}
			}
			for dir := f[3]; ; dir = filepath.Dir(dir) {
				found, err := licenceFiles(dir)
				if err != nil {
					return nil, err
				}
				for _, name := range found {
					files[m][name] = true
				}
				if len(dir) <= len(m.dir) {
					break
				}
			}
		}
	}

	goroot, err := output(nil, "go", "env", "GOROOT")
	if err != nil {
		return nil, err
	}
	std, err := readLicences(goroot, []string{filepath.Join(goroot, "LICENSE")})
	if err != nil {
		return nil, fmt.Errorf("Go: %w", err)
	}
	all := []notice{{"Go standard library and runtime", "https://go.dev", std}}
	for m, set := range files {
		var names []string
		for name := range set {
			names = append(names, name)
		}
		text, err := readLicences(m.dir, names)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", m.path, m.version, err)
		}
		all = append(all, notice{m.path + " " + m.version, "https://pkg.go.dev/" + m.path, text})
	}
	return all, nil
}

// npmNotices covers what vite puts in the window bundle. vite.config.ts fails
// the build when a package that isn't in third-party.json ends up in there.
func npmNotices() ([]notice, error) {
	b, err := os.ReadFile(frontend + "/third-party.json")
	if err != nil {
		return nil, err
	}
	var names []string
	if err := json.Unmarshal(b, &names); err != nil {
		return nil, err
	}
	var all []notice
	for _, name := range names {
		dir := filepath.Join(frontend, "node_modules", filepath.FromSlash(name))
		b, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if err != nil {
			return nil, fmt.Errorf("%w (run npm ci in %s)", err, frontend)
		}
		var pkg struct{ Version string }
		if err := json.Unmarshal(b, &pkg); err != nil {
			return nil, err
		}
		files, err := licenceFiles(dir)
		if err != nil {
			return nil, err
		}
		if len(files) == 0 && name == "@wailsio/runtime" {
			// Published without a licence file; it's part of the Wails repo.
			dir, err = output(nil, "go", "list", "-m", "-f", "{{.Dir}}", "github.com/wailsapp/wails/v3")
			if err != nil {
				return nil, err
			}
			files = []string{filepath.Join(dir, "LICENSE")}
		}
		text, err := readLicences(dir, files)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		borrowed, err := borrowedCode(filepath.Join(frontend, "node_modules", filepath.FromSlash(name), "dist"))
		if err != nil {
			return nil, err
		}
		for _, b := range borrowed {
			text += "\n\n" + b
		}
		all = append(all, notice{name + " " + pkg.Version, "https://www.npmjs.com/package/" + name, text})
	}
	return all, nil
}

var comment = regexp.MustCompile(`(?m)(?:^//.*\n)+|(?s:/\*.*?\*/)`)

// borrowedCode collects the licence comments in a package's own scripts, which
// is where it says what it copied from elsewhere. The bundle loses them.
func borrowedCode(dir string) ([]string, error) {
	var out []string
	files, err := filepath.Glob(filepath.Join(dir, "*.js"))
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		for _, text := range licenceComments(clean(b) + "\n") {
			out = append(out, "["+filepath.Base(f)+"]\n\n"+text)
		}
	}
	return out, nil
}

func licenceComments(script string) []string {
	var out []string
	for _, c := range comment.FindAllString(script, -1) {
		if !permissive.MatchString(c) {
			continue
		}
		c = strings.TrimSuffix(strings.TrimPrefix(c, "/*"), "*/")
		lines := strings.Split(c, "\n")
		for i := range lines {
			lines[i] = strings.TrimSpace(strings.TrimPrefix(lines[i], "//"))
		}
		out = append(out, clean([]byte(strings.Join(lines, "\n"))))
	}
	return out
}

// handKept reads texts/<name>.txt: "Name:" and "Source:" lines, "---", the text.
func handKept(name string) (notice, error) {
	b, err := os.ReadFile(textsDir + "/" + name + ".txt")
	if err != nil {
		return notice{}, err
	}
	head, text, ok := strings.Cut(clean(b), "\n---\n")
	title, source, ok2 := strings.Cut(strings.TrimPrefix(head, "Name: "), "\nSource: ")
	if !ok || !ok2 {
		return notice{}, fmt.Errorf("%s.txt doesn't start with Name:, Source: and ---", name)
	}
	return notice{title, source, text}, nil
}

var gradleDep = regexp.MustCompile(`(?m)^\s*"?(\w*)[iI]mplementation"?\((?:platform\()?"([\w.-]+):`)

// checkGradle fails when the Android app uses a library group that the
// hand-kept Android texts don't mention.
func checkGradle() error {
	b, err := os.ReadFile("android/app/build.gradle.kts")
	if err != nil {
		return err
	}
	var known strings.Builder
	for _, name := range []string{"android-apache", "android-play"} {
		t, err := os.ReadFile(textsDir + "/" + name + ".txt")
		if err != nil {
			return err
		}
		known.Write(t)
	}
	if missing := unknownGroups(string(b), known.String()); len(missing) > 0 {
		return fmt.Errorf("android/app/build.gradle.kts uses %s: check the licence and add it to %s/android-*.txt",
			strings.Join(missing, ", "), textsDir)
	}
	return nil
}

func unknownGroups(gradle, known string) []string {
	var missing []string
	for _, m := range gradleDep.FindAllStringSubmatch(gradle, -1) {
		group := m[2]
		if strings.HasPrefix(strings.ToLower(m[1]), "test") || strings.HasPrefix(m[1], "androidTest") || strings.HasPrefix(group, "androidx.") {
			continue
		}
		if !strings.Contains(known, "("+group+")") && !slices.Contains(missing, group) {
			missing = append(missing, group)
		}
	}
	return missing
}

var licenceName = regexp.MustCompile(`(?i)licen[cs]e|^copying|^notice`)

// licenceFiles lists the licence files directly in dir. LICENSE-LOGO is about a
// project's logo, which isn't compiled in.
func licenceFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !licenceName.MatchString(e.Name()) || strings.HasSuffix(e.Name(), ".go") || e.Name() == "LICENSE-LOGO" {
			continue
		}
		out = append(out, filepath.Join(dir, e.Name()))
	}
	return out, nil
}

// readLicences joins licence files, each under its name when there are several.
func readLicences(root string, files []string) (string, error) {
	if len(files) == 0 {
		return "", fmt.Errorf("no licence file found")
	}
	slices.Sort(files)
	var parts []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		text := clean(b)
		if !isPermissive(text) {
			return "", fmt.Errorf("%s isn't a licence known to be permissive: check it by hand", f)
		}
		if len(files) > 1 {
			rel, err := filepath.Rel(root, f)
			if err != nil {
				return "", err
			}
			text = "[" + filepath.ToSlash(rel) + "]\n\n" + text
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n\n"), nil
}

var (
	copyleft   = regexp.MustCompile(`(?i)GNU\s+(Lesser|Library|Affero)?\s*General\s+Public|Mozilla\s+Public|Eclipse\s+Public|Server\s+Side\s+Public|noncommercial`)
	permissive = regexp.MustCompile(`(?i)Permission\s+is\s+hereby\s+granted,\s+free\s+of\s+charge` + // MIT
		`|Redistribution\s+and\s+use\s+in\s+source\s+and\s+binary\s+forms` + // BSD
		`|Permission\s+to\s+use,\s+copy,\s+modify,\s+and(/or)?\s+distribute\s+this\s+software` + // ISC
		`|Apache\s+License,?\s+Version\s+2\.0` +
		`|dedicated\s+to\s+the\s+public\s+domain|The\s+author\s+disclaims\s+copyright|in\s+the\s+public\s+domain`)
)

func isPermissive(text string) bool {
	return permissive.MatchString(text) && !copyleft.MatchString(text)
}

// clean makes a text the same whatever machine it was read on.
func clean(b []byte) string {
	b = bytes.TrimPrefix(b, []byte("\ufeff"))
	lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t\f")
	}
	return strings.Trim(strings.Join(lines, "\n"), "\n")
}

func render(intro string, all []notice) string {
	slices.SortFunc(all, func(a, b notice) int {
		return strings.Compare(strings.ToLower(a.name), strings.ToLower(b.name))
	})
	var s strings.Builder
	s.WriteString("Third-party notices\n\n" + intro + "\n\n")
	for _, n := range all {
		s.WriteString("  " + n.name + "\n")
	}
	line := strings.Repeat("=", 72)
	for _, n := range all {
		fmt.Fprintf(&s, "\n%s\n%s\n%s\n%s\n\n%s\n", line, n.name, n.source, line, n.text)
	}
	return s.String()
}

func output(env []string, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w\n%s", name, args[0], err, stderr.String())
	}
	return strings.TrimSpace(string(out)), nil
}
