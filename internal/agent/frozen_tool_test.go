package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/lorevm"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestFrozenLoreToolReadSet(t *testing.T) {
	db, sid, turns := legacyPageTestStore(t)
	ctx := context.Background()
	tx, err := db.BeginTurnTransaction(ctx, sid, "send", nil)
	if err != nil {
		t.Fatal(err)
	}
	pages := newFrozenPages(ctx, db, sid, turns)
	messages := make([]lorevm.ChatMessageItem, len(turns))
	for i, x := range turns {
		messages[i].Role = x.Role
		messages[i].Content = x.Content
	}
	ctx = context.WithValue(ctx, frozenLoreKey{}, frozenLoreView{pages, messages})
	pc := &card.ParsedCard{LoreEntries: []card.LoreEntrySummary{{Enabled: true, Comment: "marker", Content: `<%= getMessageVar('n', 5, {message_id:0}) %>/<%= getMessageVar('n', 7) %>`}}}
	tc := toolCall{Function: toolFunction{Name: "card_lore", Arguments: `{"query":"marker"}`}}
	e := NewEngine(db)
	var wg sync.WaitGroup
	lookup := func() {
		defer wg.Done()
		out, _, _ := e.executeToolInner(ctx, sid, "c", pc, turns, 0, `{"n":37}`, "", "player", tc)
		if !strings.Contains(out, "45/7") {
			t.Errorf("unexpected lore view %q", out)
		}
	}
	for range 6 {
		wg.Add(1)
		go lookup()
	}
	wg.Wait()
	p, _, err := db.SelectedMessageTail(ctx, sid, turns[2].ID)
	if err != nil {
		t.Fatal(err)
	}
	b := store.MessageBinding{SessionID: sid, GrantID: "grant", ActorID: "test", FrameEpoch: 1, GrantEpoch: 1, ExpiresAt: time.Now().Add(time.Minute).UnixMilli()}
	w := store.MessageWrite{Version: 1, SessionID: sid, TurnID: p.TurnID, CandidateID: p.CandidateID, SelectionEpoch: p.SelectionEpoch, Action: "message.initialize", OperationID: "late", Value: []byte(`{"n":70}`)}
	if _, err = db.WriteMessage(ctx, w, b, b); err != nil {
		t.Fatal(err)
	}
	wg.Add(1)
	lookup()
	proof, err := pages.seal()
	if err != nil || len(proof.Reads) != 2 {
		t.Fatalf("%v %v", proof, err)
	}
	if _, ok := pages.read(1); ok {
		t.Fatal("late callback changed read set")
	}
	_, err = db.CommitTurnTransaction(ctx, tx, store.TurnCommitPayload{Content: "stale", Message: proof})
	if !errors.Is(err, store.ErrTurnConflict) {
		t.Fatal(err)
	}
}
