package agent

import (
	"context"
	"errors"
	"github.com/pi-tavern/pi-tavern/internal/lorevm"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"testing"
	"time"
)

func TestFrozenEJSReadSet(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const sid = "page-ejs"
	_, err = db.CreateSession(ctx, sid, "c", "test", "", "{}")
	if err != nil {
		t.Fatal(err)
	}
	x, err := db.AppendTurn(ctx, sid, "assistant", "text", `{"postVarsJson":"{\"n\":45}"}`)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTurnTransaction(ctx, sid, "send", nil)
	if err != nil {
		t.Fatal(err)
	}
	f := newFrozenPages(ctx, db, sid, []store.Turn{*x})
	ec := lorevm.EvalContext{MessagePage: f.read, Vars: map[string]any{"n": 37}, Messages: []lorevm.ChatMessageItem{{Role: "assistant", Content: "text"}}}
	check := func() {
		t.Helper()
		if out := ec.Eval(`<%= getMessageVar('n', 5) %>`); out != "5" {
			t.Fatalf("unexpected %s", out)
		}
	}
	check()
	ps, err := db.MessagePages(ctx, sid, x.ID)
	if err != nil {
		t.Fatal(err)
	}
	p := ps[0]
	b := store.MessageBinding{SessionID: sid, GrantID: "grant", ActorID: "test", FrameEpoch: 1, GrantEpoch: 1, ExpiresAt: time.Now().Add(time.Minute).UnixMilli()}
	m := store.MessageWrite{Version: 1, SessionID: sid, TurnID: x.ID, CandidateID: p.CandidateID, SelectionEpoch: p.SelectionEpoch, BaseRevision: p.Revision, Action: "message.replace", OperationID: "change", Value: []byte(`{"n":70}`)}
	if _, err = db.WriteMessage(ctx, m, b, b); err != nil {
		t.Fatal(err)
	}
	check()
	if len(f.commit.Reads) != 1 {
		t.Fatal("read count")
	}
	_, err = db.CommitTurnTransaction(ctx, tx, store.TurnCommitPayload{Content: "stale", Message: f.commit})
	if !errors.Is(err, store.ErrTurnConflict) {
		t.Fatalf("conflict: %v", err)
	}
}
