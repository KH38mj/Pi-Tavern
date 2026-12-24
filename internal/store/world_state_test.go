package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

func worldFixture(t *testing.T, db *Store, sid string) WorldView {
	t.Helper()
	ctx := context.Background()
	var err error
	if IsEphemeralSession(sid) {
		_, err = db.CreateEphemeralSessionWithSwipes(ctx, sid, "card", "card", "story", []string{"same", "same"}, 0, "{}", "")
	} else {
		_, err = db.CreateSessionWithSwipes(ctx, sid, "card", "story", []string{"same", "same"}, 0, "{}")
	}
	if err != nil {
		t.Fatal(err)
	}
	return worldRead(t, db, sid)
}
func worldRead(t *testing.T, db *Store, sid string) WorldView {
	t.Helper()
	v, err := db.WorldView(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
func worldInput(v WorldView, rule, subject string, n int64) WorldWrite {
	op := NewWorldOperation(v.SessionID)
	return WorldWrite{Base: v.WorldAnchor, Actor: "desktop", Command: world.Command{OperationID: op, TriggerID: op, TurnID: v.TurnID, CandidateID: v.CandidateID, Rule: rule, Subject: subject, Amount: n}}
}
func worldApply(t *testing.T, db *Store, v WorldView, rule, subject string, n int64) WorldView {
	t.Helper()
	_, err := db.ApplyWorld(context.Background(), worldInput(v, rule, subject, n))
	if err != nil {
		t.Fatal(err)
	}
	return worldRead(t, db, v.SessionID)
}
func TestWorldCandidateClock(t *testing.T) {
	for _, sid := range []string{"旧档/1", "tmp_trial"} {
		t.Run(sid, func(t *testing.T) {
			ctx := context.Background()
			db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "story.db"))
			v := worldFixture(t, db, sid)
			tx, err := db.BeginTurnTransaction(ctx, sid, "send", nil)
			if err != nil {
				t.Fatal(err)
			}
			w := worldInput(v, world.LeaveLetter, "mail", 0)
			a, err := db.ApplyWorld(ctx, w)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = db.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "stale"}); !errors.Is(err, ErrTurnConflict) {
				t.Fatal(err)
			}
			if b, err := db.ApplyWorld(ctx, w); err != nil || b != a {
				t.Fatal(b, err)
			}
			bad := w
			bad.Command.Subject = "other"
			if _, err = db.ApplyWorld(ctx, bad); err == nil {
				t.Fatal("parameter replay")
			}
			bad = w
			bad.Actor = "other"
			if _, err = db.ApplyWorld(ctx, bad); err == nil {
				t.Fatal("actor replay")
			}
			if _, err = db.ApplyWorld(ctx, worldInput(v, world.AdvanceClock, "", 1)); err == nil {
				t.Fatal("stale base")
			}
			v = worldApply(t, db, worldRead(t, db, sid), world.AdvanceClock, "", 4320)
			if v.Minute != 4320 || v.Jobs["mail"].Status != "settled" || v.Version != 2 {
				t.Fatal(v)
			}
			if _, err = db.SwitchTurnSwipe(ctx, v.TurnID, 1); err != nil {
				t.Fatal(err)
			}
			other := worldRead(t, db, sid)
			if other.Head != "" || other.Minute != 0 || len(other.Jobs) != 0 {
				t.Fatal(other)
			}
			other = worldApply(t, db, other, world.AdvanceClock, "", 10)
			if err = db.ReorderMessagePages(ctx, sid, v.TurnID, other.SelectionEpoch, []string{other.CandidateID, v.CandidateID}); err != nil {
				t.Fatal(err)
			}
			if x := worldRead(t, db, sid); x.Head != other.Head || x.Minute != 10 {
				t.Fatal(x)
			}
			if _, err = db.SwitchTurnSwipe(ctx, v.TurnID, 1); err != nil {
				t.Fatal(err)
			}
			if _, err = db.ApplyWorld(ctx, w); err == nil {
				t.Fatal("old receipt revived")
			}
			if x := worldRead(t, db, sid); x.Head != v.Head || x.Minute != 4320 || x.Version != 3 {
				t.Fatal(x)
			}
			if IsEphemeralSession(sid) && len(loadWorld(t, ctx, db, sid, 0)) != 0 {
				t.Fatal("RAM persisted")
			}
		})
	}
}
func TestWorldReceiptAtomic(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "x.db")
	a, b := openWorldJournalStore(t, path), openWorldJournalStore(t, path)
	v := worldFixture(t, a, "story")
	w := worldInput(v, world.AdvanceClock, "", 15)
	if _, err := a.db.Exec(`CREATE TRIGGER fail_before_receipt BEFORE INSERT ON world_receipt BEGIN SELECT RAISE(ABORT,'failure');END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ApplyWorld(ctx, w); err == nil {
		t.Fatal("expected rollback")
	}
	if now := worldRead(t, b, "story"); now.WorldAnchor != v.WorldAnchor {
		t.Fatal(now)
	}
	if _, err := a.db.Exec(`DROP TRIGGER fail_before_receipt`); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var got [2]WorldReceipt
	for i, db := range []*Store{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := db.ApplyWorld(ctx, w)
			if err != nil {
				t.Error(err)
			}
			got[i] = r
		}()
	}
	wg.Wait()
	if got[0] != got[1] || got[0].EventID == "" {
		t.Fatal(got)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if now := worldRead(t, reopened, "story"); now.Minute != 15 || now.Version != 1 {
		t.Fatal(now)
	}
	if r, err := reopened.ApplyWorld(ctx, w); err != nil || r != got[0] {
		t.Fatal(r, err)
	}
}

func TestWorldCopyChecksSelectedAndHidden(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	v := worldFixture(t, db, "alpha")
	w := worldInput(v, world.ChangeItem, "coin", 2)
	if _, err = db.ApplyWorld(ctx, w); err != nil {
		t.Fatal(err)
	}
	if _, err = db.SwitchTurnSwipe(ctx, v.TurnID, 1); err != nil {
		t.Fatal(err)
	}
	v = worldApply(t, db, worldRead(t, db, "alpha"), world.ChangeItem, "coin", 3)
	other := worldFixture(t, db, "beta")
	if _, err = db.SwitchTurnSwipe(ctx, other.TurnID, 1); err != nil {
		t.Fatal(err)
	}
	tx, err := db.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	src, err := readWorldLedger(ctx, tx, "alpha", 0)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := readWorldLedger(ctx, tx, "beta", 0)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[int64]int64{v.TurnID: other.TurnID}
	if _, err = remapLedger(src, dst, nil); err == nil {
		t.Fatal("missing mapping")
	}
	events, err := remapLedger(src, dst, ids)
	if err != nil || len(events) != 2 {
		t.Fatal(err)
	}
	for i, e := range events {
		if e.Command.TurnID != other.TurnID || e.ID == src.events[i].ID || e.Command.OperationID == src.events[i].Command.OperationID {
			t.Fatal(e)
		}
	}
	if err = copyWorldTx(ctx, tx, src, "beta", ids); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	next := worldRead(t, db, "beta")
	if next.Items["coin"] != 3 || next.Head == v.Head {
		t.Fatal(next)
	}
	if _, err = db.SwitchTurnSwipe(ctx, next.TurnID, 0); err != nil {
		t.Fatal(err)
	}
	next = worldRead(t, db, "beta")
	if next.Items["coin"] != 2 {
		t.Fatal(next)
	}
	replay := worldInput(next, world.ChangeItem, "coin", 2)
	replay.Command.OperationID = w.Command.OperationID
	if _, err = db.ApplyWorld(ctx, replay); err == nil {
		t.Fatal("borrowed source operation")
	}
}

func TestWorldCommittedView(t *testing.T) {
	ctx := context.Background()
	for _, sid := range []string{"story", "tmp_trial"} {
		t.Run(sid, func(t *testing.T) {
			db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "world.db"))
			v := worldFixture(t, db, sid)
			for _, rule := range []string{world.LeaveLetter, world.AdvanceClock} {
				w := worldInput(v, rule, "mail", 0)
				if rule == world.AdvanceClock {
					w = worldInput(v, rule, "", 4320)
				}
				for i := 0; i < 2; i++ {
					got, err := db.ApplyWorldView(ctx, w)
					if err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(got, worldRead(t, db, sid)) || got.Version != w.Base.Version+1 || got.Revision != w.Base.Revision+1 {
						t.Fatal("commit projection differs from stored version")
					}
					v = got
				}
			}
			if v.Minute != 4320 || v.Recent[1].Minute != 2880 {
				t.Fatal("unexpected settlement")
			}
		})
	}
}
