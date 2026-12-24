package agent

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/pi-tavern/pi-tavern/internal/lorevm"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

type frozenLoreKey struct{}
type frozenLoreView struct {
	pages    *frozenPages
	messages []lorevm.ChatMessageItem
}

type frozenPages struct {
	mu     sync.Mutex
	sealed bool
	load   func() ([]store.MessagePage, error)
	pages  []store.MessagePage
	seen   map[int]map[string]any
	commit store.MessageCommit
	err    error
}

func newFrozenPages(ctx context.Context, db *store.Store, sid string, turns []store.Turn) *frozenPages {
	return &frozenPages{seen: make(map[int]map[string]any), load: func() ([]store.MessagePage, error) { return db.FreezeSelectedPages(ctx, sid, turns) }}
}

// Call before provider dispatch when a tool can be the first EJS reader.
// Only the pages actually read become commit dependencies.
func (f *frozenPages) freeze() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loadLocked()
}

func (f *frozenPages) seal() (store.MessageCommit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sealed = true
	return f.commit, f.err
}

func (f *frozenPages) loadLocked() {
	if f.load != nil {
		f.pages, f.err = f.load()
		f.load = nil
	}
}
func (f *frozenPages) read(i int) (map[string]any, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sealed {
		return nil, false
	}
	f.loadLocked()
	if f.err != nil || i < 0 || i >= len(f.pages) {
		return nil, false
	}
	if v, ok := f.seen[i]; ok {
		return v, v != nil
	}
	p := f.pages[i]
	f.commit.Reads = append(f.commit.Reads, store.MessageRead{TurnID: p.TurnID, CandidateID: p.CandidateID, SelectionEpoch: p.SelectionEpoch, Revision: p.Revision})
	var page map[string]any
	switch p.Origin {
	case "stored", "snapshot", "missing":
		if json.Unmarshal(p.Value, &page) != nil || page == nil {
			f.err = store.ErrMessageShape
			return nil, false
		}
	default:
		f.err = store.ErrMessageShape
		return nil, false
	}
	f.seen[i] = page
	return page, true
}
