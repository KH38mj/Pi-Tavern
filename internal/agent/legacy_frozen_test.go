package agent

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/lorevm"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func legacyPageTestStore(t *testing.T) (*store.Store, string, []store.Turn) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy_pages.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	const sid = "legacy-pages"
	if _, err = db.CreateSession(ctx, sid, "c", "test", "", "{}"); err != nil {
		t.Fatal(err)
	}
	for _, turn := range []struct{ content, state string }{
		{"text-snap", `{"postVarsJson":"{\"n\":45}"}`},
		{"text-stored", `{"postVarsJson":"{\"n\":99}"}`},
		{"text-missing", ""},
	} {
		if _, err = db.AppendTurn(ctx, sid, "assistant", turn.content, turn.state); err != nil {
			t.Fatal(err)
		}
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = raw.Exec(`DELETE FROM message_state WHERE turn_id IN (1,3)`); err != nil {
		t.Fatal(err)
	}
	if err = raw.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	turns, err := db.ListTurns(ctx, sid)
	if err != nil || len(turns) != 3 {
		t.Fatalf("turns=%d err=%v", len(turns), err)
	}
	return db, sid, turns
}

func TestFrozenPagesReadLegacySelectedSnapshotReadOnly(t *testing.T) {
	ctx := context.Background()
	db, sid, turns := legacyPageTestStore(t)
	f := newFrozenPages(ctx, db, sid, turns)
	for i, want := range []bool{true, true, true} {
		page, ok := f.read(i)
		if ok != want || page == nil {
			t.Fatalf("read(%d) ok=%v page=%v", i, ok, page)
		}
	}
	ec := lorevm.EvalContext{
		MessagePage: f.read,
		Vars:        map[string]any{"n": 37},
		Messages: []lorevm.ChatMessageItem{
			{Role: "assistant", Content: "text-snap"},
			{Role: "assistant", Content: "text-stored"},
			{Role: "assistant", Content: "text-missing"},
		},
	}
	for expr, want := range map[string]string{
		`<%= getMessageVar('n', 5, {message_id: 0}) %>`:        "45",
		`<%= getMessageVar('n', 5, {message_id: 1}) %>`:        "5",
		`<%= getMessageVar('n', 5, {message_id: 2}) %>`:        "5",
		`<%= JSON.stringify(getVariables({message_id: 0})) %>`: `{"n":45}`,
		`<%= JSON.stringify(getVariables({message_id: 2})) %>`: `{}`,
	} {
		if out := ec.Eval(expr); out != want {
			t.Fatalf("%s = %q, want %q", expr, out, want)
		}
	}
	if ec.Vars["n"] != 37 {
		t.Fatalf("host vars mutated: %v", ec.Vars)
	}
	for i, wantOrigin := range []string{"snapshot", "stored", "missing"} {
		pages, err := db.MessagePages(ctx, sid, turns[i].ID)
		if err != nil || pages[0].Revision != 0 && i != 1 || pages[0].Origin != wantOrigin {
			t.Fatalf("pages[%d]=%+v err=%v", i, pages, err)
		}
	}
	revs := map[int64]bool{}
	for _, r := range f.commit.Reads {
		revs[r.Revision] = true
	}
	if !revs[0] || !revs[1] || len(f.commit.Reads) != 3 {
		t.Fatalf("reads=%+v", f.commit.Reads)
	}
}
