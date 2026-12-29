package agent

// Keeping "Sync stopped" on the status line for as long as it is true.
//
// The bulk-delete guard refuses a pass and says so, but the account has one
// status line: the next quiet pass, of this folder or another, put "Up to
// date" over it while the deletions were still waiting. So what was refused
// is remembered, and status() keeps the line until none of it is waiting: the
// items are back on this PC, or the server no longer has them either.

import (
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"github.com/otherworld-dev/othersync/internal/engine"
)

type guardStop struct {
	line  string // the status line it was announced with
	local string
	paths []string // the refused server deletions, those already settled cut off the front
}

type guardStops struct {
	mu sync.Mutex
	m  map[string]*guardStop // by pair key
}

// noteGuardStop records a refused pass and shows its line.
func (e *Engine) noteGuardStop(p Pair, line string, actions []engine.Action) {
	s := &guardStop{line: line, local: p.LocalDir}
	for _, a := range actions {
		if a.Kind == engine.ActDeleteRemote {
			s.paths = append(s.paths, a.Path)
		}
	}
	e.stops.mu.Lock()
	if e.stops.m == nil {
		e.stops.m = map[string]*guardStop{}
	}
	e.stops.m[PairKey(p.LocalDir, p.RemoteRoot)] = s
	e.stops.mu.Unlock()
	e.status(line)
}

// forgetGuardStop drops a folder's stop, for a folder that no longer syncs.
func (e *Engine) forgetGuardStop(key string) {
	e.stops.mu.Lock()
	delete(e.stops.m, key)
	e.stops.mu.Unlock()
}

// guardStatus is the line that must stand in for "Up to date" while a guard
// has a folder stopped, or "" when none has.
func (e *Engine) guardStatus() string {
	e.stops.mu.Lock()
	defer e.stops.mu.Unlock()
	line, first := "", ""
	for key, s := range e.stops.m {
		if !e.stopStands(key, s) {
			delete(e.stops.m, key)
			continue
		}
		if line == "" || key < first { // the same one each time, with several
			line, first = s.line, key
		}
	}
	if line == "" && len(e.FrozenViews()) > 0 {
		line = frozenStatus
	}
	return line
}

// stopStands reports whether any refused deletion is still waiting: gone from
// this PC, with the row that says the server had it. It stops at the first,
// which is the usual answer, so asking costs one look at the disk and one row.
func (e *Engine) stopStands(key string, s *guardStop) bool {
	for len(s.paths) > 0 {
		rel := s.paths[0]
		if _, err := os.Lstat(filepath.Join(s.local, filepath.FromSlash(rel))); err != nil {
			st, serr := e.getStore()
			if serr != nil {
				return true
			}
			rows, rerr := st.LoadBaselinePaths(key, []string{rel})
			if rerr != nil {
				slog.Warn("cannot check a stopped folder; leaving it shown as stopped", "err", rerr)
				return true
			}
			if _, waiting := rows[rel]; waiting {
				return true
			}
		}
		s.paths = s.paths[1:]
	}
	return false
}
