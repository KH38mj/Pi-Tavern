package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

func installWorldJournal(t *testing.T, st *Store) {
	t.Helper()
	tx, err := st.db.Begin()
	if err != nil {
		t.Fatalf("begin schema: %v", err)
	}
	if _, err := tx.Exec(worldSchema); err != nil {
		_ = tx.Rollback()
		t.Fatalf("install worldSchema: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit schema: %v", err)
	}
}

func openWorldJournalStore(t *testing.T, path string) *Store {
	t.Helper()
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	installWorldJournal(t, st)
	return st
}

func journalEvent(id, sid, op string, turn int64) world.Event {
	return world.Event{
		Edge:       world.Edge{SessionID: sid, ID: id, Parent: ""},
		Version:    world.RuleVersion,
		RecordedAt: 1700000000000,
		Minute:     30,
		Command: world.Command{
			OperationID: op, TriggerID: "tr-" + id, TurnID: turn,
			CandidateID: "cand-a", Rule: world.AdvanceClock, Amount: 1,
		},
	}
}

func appendWorld(t *testing.T, ctx context.Context, st *Store, e world.Event) {
	t.Helper()
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin append: %v", err)
	}
	if err := appendWorldEvent(ctx, tx, e); err != nil {
		_ = tx.Rollback()
		t.Fatalf("appendWorldEvent %s: %v", e.ID, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit append: %v", err)
	}
}

func loadWorld(t *testing.T, ctx context.Context, st *Store, sid string, through int64) []world.Event {
	t.Helper()
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin load: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	got, err := loadWorldEvents(ctx, tx, sid, through)
	if err != nil {
		t.Fatalf("loadWorldEvents %s/%d: %v", sid, through, err)
	}
	return got
}

func insertRawWorldRow(t *testing.T, st *Store, sid, eid, op string, turn int64, cand, payload string) {
	t.Helper()
	if _, err := st.db.Exec(`INSERT INTO world_event(session_id,event_id,operation_id,turn_id,candidate_id,event_json)
 VALUES(?,?,?,?,?,?)`, sid, eid, op, turn, cand, payload); err != nil {
		t.Fatalf("insert raw world row: %v", err)
	}
}

func TestWorldJournalSchemaIdempotentAndTxRollback(t *testing.T) {
	st := openWorldJournalStore(t, ":memory:")
	ctx := context.Background()
	e := journalEvent("e-rollback", "s-rollback", "op-rollback", 4)

	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(worldSchema); err != nil {
		t.Fatalf("reinstall worldSchema: %v", err)
	}
	if err := appendWorldEvent(ctx, tx, e); err != nil {
		t.Fatalf("append in tx: %v", err)
	}
	gotInTx, err := loadWorldEvents(ctx, tx, e.SessionID, 0)
	if err != nil || len(gotInTx) != 1 || !reflect.DeepEqual(gotInTx[0], e) {
		t.Fatalf("in-tx load=%+v err=%v", gotInTx, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got := loadWorld(t, ctx, st, e.SessionID, 0); len(got) != 0 {
		t.Fatalf("rolled back rows survived: %+v", got)
	}
	appendWorld(t, ctx, st, e)
	if _, err := st.db.Exec(worldSchema); err != nil {
		t.Fatalf("reinstall after commit: %v", err)
	}
	if got := loadWorld(t, ctx, st, e.SessionID, 0); len(got) != 1 || !reflect.DeepEqual(got[0], e) {
		t.Fatalf("reopened rows=%+v", got)
	}
}

func TestWorldJournalOperationAndEventUniqueAcrossSessions(t *testing.T) {
	st := openWorldJournalStore(t, ":memory:")
	ctx := context.Background()
	appendWorld(t, ctx, st, journalEvent("e-a", "s-a", "op-shared", 1))

	for _, tc := range []struct {
		name string
		e    world.Event
	}{
		{"operation", journalEvent("e-b-op", "s-b", "op-shared", 1)},
		{"event", journalEvent("e-a", "s-b", "op-new", 1)},
	} {
		tx, err := st.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("%s begin: %v", tc.name, err)
		}
		err = appendWorldEvent(ctx, tx, tc.e)
		_ = tx.Rollback()
		if err == nil {
			t.Fatalf("%s duplicate was accepted across sessions", tc.name)
		}
	}
	if got := loadWorld(t, ctx, st, "s-b", 0); len(got) != 0 {
		t.Fatalf("failed append leaked rows: %+v", got)
	}
	e := journalEvent("e-b-ok", "s-b", "op-b-ok", 1)
	appendWorld(t, ctx, st, e)
	if got := loadWorld(t, ctx, st, "s-b", 0); len(got) != 1 || got[0].ID != e.ID {
		t.Fatalf("s-b rows=%+v", got)
	}
}

func TestWorldJournalReopenAndDeleteSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "world-journal.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	installWorldJournal(t, st)
	for _, sid := range []string{"s-keep", "s-drop"} {
		if _, err := st.CreateSession(ctx, sid, "card-synth", sid, "", "{}"); err != nil {
			t.Fatalf("CreateSession %s: %v", sid, err)
		}
	}
	eKeep := journalEvent("e-keep", "s-keep", "op-keep", 2)
	eDrop := journalEvent("e-drop", "s-drop", "op-drop", 2)
	appendWorld(t, ctx, st, eKeep)
	appendWorld(t, ctx, st, eDrop)
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	if got := loadWorld(t, ctx, st2, "s-keep", 0); len(got) != 1 || !reflect.DeepEqual(got[0], eKeep) {
		t.Fatalf("reopened keep=%+v", got)
	}
	if got := loadWorld(t, ctx, st2, "s-drop", 0); len(got) != 1 || !reflect.DeepEqual(got[0], eDrop) {
		t.Fatalf("reopened drop=%+v", got)
	}
	if err := st2.DeleteSession(ctx, "s-drop"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if got := loadWorld(t, ctx, st2, "s-drop", 0); len(got) != 0 {
		t.Fatalf("session delete trigger left rows: %+v", got)
	}
	if got := loadWorld(t, ctx, st2, "s-keep", 0); len(got) != 1 || got[0].ID != eKeep.ID {
		t.Fatalf("delete removed other session rows: %+v", got)
	}
}

func TestWorldJournalPrefixReadOrderedBySeq(t *testing.T) {
	st := openWorldJournalStore(t, ":memory:")
	ctx := context.Background()
	appendWorld(t, ctx, st, journalEvent("e-5", "s-prefix", "op-5", 5))
	appendWorld(t, ctx, st, journalEvent("e-1", "s-prefix", "op-1", 1))
	appendWorld(t, ctx, st, journalEvent("e-3", "s-prefix", "op-3", 3))
	appendWorld(t, ctx, st, journalEvent("e-2", "s-prefix", "op-2", 2))
	appendWorld(t, ctx, st, journalEvent("e-other", "s-other", "op-other", 1))

	ids := func(es []world.Event) []string {
		out := make([]string, len(es))
		for i := range es {
			out[i] = es[i].ID
		}
		return out
	}
	for _, tc := range []struct {
		through int64
		want    []string
	}{
		{0, []string{"e-5", "e-1", "e-3", "e-2"}},
		{1, []string{"e-1"}},
		{2, []string{"e-1", "e-2"}},
		{3, []string{"e-1", "e-3", "e-2"}},
		{4, []string{"e-1", "e-3", "e-2"}},
		{99, []string{"e-5", "e-1", "e-3", "e-2"}},
	} {
		got := loadWorld(t, ctx, st, "s-prefix", tc.through)
		if !reflect.DeepEqual(ids(got), tc.want) {
			t.Fatalf("through=%d ids=%v want=%v", tc.through, ids(got), tc.want)
		}
	}
	if got := loadWorld(t, ctx, st, "s-other", 0); len(got) != 1 || got[0].ID != "e-other" {
		t.Fatalf("other session=%+v", got)
	}
}

func TestWorldJournalAppendRejectsInvalidShapeWithoutCandidateLookup(t *testing.T) {
	st := openWorldJournalStore(t, ":memory:")
	ctx := context.Background()
	bad := journalEvent("secret-eid", "secret-sid", "secret-op", 1)
	bad.Version = 2
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	err = appendWorldEvent(ctx, tx, bad)
	_ = tx.Rollback()
	if !errors.Is(err, ErrWorldJournalInvalid) {
		t.Fatalf("unsupported version err=%v", err)
	}
	if strings.Contains(err.Error(), "secret-") {
		t.Fatalf("error leaked event fields: %v", err)
	}

	ok := journalEvent("e-cand", "s-cand", "op-cand", 1)
	ok.Command.CandidateID = "candidate-not-in-any-table"
	appendWorld(t, ctx, st, ok)
	if got := loadWorld(t, ctx, st, "s-cand", 0); len(got) != 1 || !reflect.DeepEqual(got[0], ok) {
		t.Fatalf("candidate-free append rows=%+v", got)
	}
}

func TestWorldJournalRejectsCorruptRowsWithoutLeakingPayload(t *testing.T) {
	ctx := context.Background()
	base := journalEvent("e-good", "s-corrupt", "op-good", 3)
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatalf("marshal base: %v", err)
	}
	badVersion := base
	badVersion.Version = 2
	verRaw, _ := json.Marshal(badVersion)
	badSession := base
	badSession.SessionID = "s-payload"
	sessionRaw, _ := json.Marshal(badSession)
	cases := []struct {
		name, payload, sid, eid, op, cand string
		turn                              int64
	}{
		{"unknown-field", strings.Replace(string(raw), "{", `{"Unknown":true,`, 1), base.SessionID, base.ID, base.Command.OperationID, base.Command.CandidateID, base.Command.TurnID},
		{"unknown-nested", strings.Replace(string(raw), `"Command":{`, `"Command":{"Bogus":1,`, 1), base.SessionID, base.ID, base.Command.OperationID, base.Command.CandidateID, base.Command.TurnID},
		{"version", string(verRaw), base.SessionID, base.ID, base.Command.OperationID, base.Command.CandidateID, base.Command.TurnID},
		{"trailing", string(raw) + " {}", base.SessionID, base.ID, base.Command.OperationID, base.Command.CandidateID, base.Command.TurnID},
		{"invalid-json", `{"SessionID":`, base.SessionID, base.ID, base.Command.OperationID, base.Command.CandidateID, base.Command.TurnID},
		{"null", `null`, base.SessionID, base.ID, base.Command.OperationID, base.Command.CandidateID, base.Command.TurnID},
		{"array", `[]`, base.SessionID, base.ID, base.Command.OperationID, base.Command.CandidateID, base.Command.TurnID},
		{"invalid-utf8", string([]byte{'{', 0xff, '}'}), base.SessionID, base.ID, base.Command.OperationID, base.Command.CandidateID, base.Command.TurnID},
		{"session-mismatch", string(sessionRaw), base.SessionID, base.ID, base.Command.OperationID, base.Command.CandidateID, base.Command.TurnID},
		{"event-mismatch", string(raw), base.SessionID, "e-row-other", base.Command.OperationID, base.Command.CandidateID, base.Command.TurnID},
		{"operation-mismatch", string(raw), base.SessionID, base.ID, "op-row-other", base.Command.CandidateID, base.Command.TurnID},
		{"candidate-mismatch", string(raw), base.SessionID, base.ID, base.Command.OperationID, "cand-row-other", base.Command.TurnID},
		{"turn-mismatch", string(raw), base.SessionID, base.ID, base.Command.OperationID, base.Command.CandidateID, base.Command.TurnID + 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := openWorldJournalStore(t, ":memory:")
			insertRawWorldRow(t, st, tc.sid, tc.eid, tc.op, tc.turn, tc.cand, tc.payload)
			tx, err := st.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			got, err := loadWorldEvents(ctx, tx, tc.sid, 0)
			_ = tx.Rollback()
			if !errors.Is(err, ErrWorldJournalCorrupt) || len(got) != 0 {
				t.Fatalf("load got=%+v err=%v", got, err)
			}
			for _, secret := range []string{"e-good", "op-good", "s-corrupt", "cand-a", "Unknown", "Bogus", "s-payload"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error leaked %q: %v", secret, err)
				}
			}
		})
	}
}

func TestWorldJournalSQLErrorsAreNotSwallowed(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	// Open now installs the journal. Inject a missing table inside this test only.
	if _, err := tx.ExecContext(ctx, `DROP TABLE world_event`); err != nil {
		t.Fatal(err)
	}
	if _, err := loadWorldEvents(ctx, tx, "s-missing", 0); err == nil || errors.Is(err, ErrWorldJournalCorrupt) {
		t.Fatalf("load missing table err=%v", err)
	}
	if err := appendWorldEvent(ctx, tx, journalEvent("e-sql", "s-sql", "op-sql", 1)); err == nil || errors.Is(err, ErrWorldJournalCorrupt) {
		t.Fatalf("append missing table err=%v", err)
	}
	_ = tx.Rollback()
	if _, err := loadWorldEvents(ctx, tx, "s-missing", 0); err == nil {
		t.Fatal("load on finished tx returned nil error")
	}
	if err := appendWorldEvent(ctx, tx, journalEvent("e-sql", "s-sql", "op-sql", 1)); err == nil {
		t.Fatal("append on finished tx returned nil error")
	}
}
