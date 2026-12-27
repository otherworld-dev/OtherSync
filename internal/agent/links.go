package agent

import (
	"log/slog"
	"slices"

	"github.com/otherworld-dev/othersync/internal/engine"
)

// skipLinks is ig.Match for the passes that ask about paths rather than walk
// the folder: also true for a link on this PC and anything beneath one.
func skipLinks(ig *engine.Ignore, links *engine.Links) func(rel string) bool {
	return func(rel string) bool {
		if ig.Match(rel) {
			return true
		}
		_, ok := links.Find(rel)
		return ok
	}
}

// noteLinks logs the links a full pass left out, once for each set: "why isn't
// this folder syncing" should have its answer in the log.
func (e *Engine) noteLinks(p Pair, links []string) {
	slices.Sort(links)
	pk := PairKey(p.LocalDir, p.RemoteRoot)
	prev, _ := e.linksNoted.Load(pk)
	if was, _ := prev.([]string); slices.Equal(was, links) {
		return
	}
	e.linksNoted.Store(pk, slices.Clone(links))
	if len(links) > 0 {
		slog.Info("links in the sync folder are not synced", "local", p.LocalDir, "count", len(links), "first", links[:min(len(links), 10)])
	}
}
