package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
)

func TestMessageCommitDependencyIsolation(t *testing.T) {
	ctx := context.Background()
	for _, sid := range []string{"normal", EphemeralPrefix + "ram"} {
		t.Run(sid, func(t *testing.T) {
			s, err := Open(filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if IsEphemeralSession(sid) {
				_, err = s.CreateEphemeralSession(ctx, sid, "card", "name", "", "", "{}", "")
			} else {
				_, err = s.CreateSession(ctx, sid, "card", "name", "", "{}")
			}
			if err != nil {
				t.Fatal(err)
			}
			u, err := s.AppendTurn(ctx, sid, "user", "question", "")
			if err != nil {
				t.Fatal(err)
			}
			before := msgSelected(t, msgPages(t, s, sid, u.ID))
			read := MessageRead{u.ID, before.CandidateID, before.SelectionEpoch, before.Revision}
			attempt := func(op string, reads []MessageRead, want error) {
				t.Helper()
				tx, err := s.BeginTurnTransaction(ctx, sid, "send", nil)
				if err != nil {
					t.Fatal(err)
				}
				msgReplace(t, s, sid, msgSelected(t, msgPages(t, s, sid, u.ID)), op, `{"x":1}`)
				_, err = s.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "answer", Message: MessageCommit{Reads: reads, Initial: json.RawMessage(`{"coins":118}`)}})
				if !errors.Is(err, want) {
					t.Fatalf("got %v want %v", err, want)
				}
			}
			attempt("read", []MessageRead{read}, ErrTurnConflict)
			if got := msgLastTurnID(t, s, sid); got != u.ID {
				t.Fatal("stale read produced a reply")
			}
			attempt("other", nil, nil)
			tid := msgLastTurnID(t, s, sid)
			original := msgSelected(t, msgPages(t, s, sid, tid))
			msgJSONEqual(t, original.Value, `{"coins":118}`)
			regen := func(initial string, want error) {
				t.Helper()
				tx, err := s.BeginTurnTransaction(ctx, sid, "regenerate", nil)
				if err != nil {
					t.Fatal(err)
				}
				_, err = s.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Regenerate: true, Content: "answer", Message: MessageCommit{Initial: json.RawMessage(initial)}})
				if !errors.Is(err, want) {
					t.Fatal(err)
				}
			}
			regen(`{"a":0,"a":1}`, ErrMessageShape)
			if pages := msgPages(t, s, sid, tid); len(pages) != 1 || pages[0].CandidateID != original.CandidateID {
				t.Fatal("failed regeneration changed identity")
			}
			regen(`{"coins":125}`, nil)
			pages := msgPages(t, s, sid, tid)
			if len(pages) != 2 || pages[0].CandidateID != original.CandidateID || !pages[1].Selected {
				t.Fatal(pages)
			}
			msgJSONEqual(t, pages[1].Value, `{"coins":125}`)
			if err = s.ReorderMessagePages(ctx, sid, tid, pages[1].SelectionEpoch, []string{pages[1].CandidateID, pages[0].CandidateID}); err != nil {
				t.Fatal(err)
			}
			if _, _, err = s.SwitchTurnSwipeWithSession(ctx, tid, 1); err != nil {
				t.Fatal(err)
			}
			msgJSONEqual(t, msgSelected(t, msgPages(t, s, sid, tid)).Value, `{"coins":118}`)
			if !IsEphemeralSession(sid) {
				return
			}
			fork, err := s.ForkSession(ctx, "side", sid, tid)
			if err != nil {
				t.Fatal(err)
			}
			fp := msgSelected(t, msgPages(t, s, fork.ID, msgLastTurnID(t, s, fork.ID)))
			if fp.CandidateID == original.CandidateID {
				t.Fatal("shared candidate")
			}
			msgReplace(t, s, fork.ID, fp, "side", "{}")
			for _, tab := range []string{"message_state", "message_receipts", "message_candidates", "turns"} {
				if msgRawCount(t, s, "SELECT count(*) FROM "+tab) != 0 {
					t.Fatal("RAM write leaked", tab)
				}
			}
			if _, err = s.db.Exec(`CREATE TRIGGER reject_promote BEFORE UPDATE ON message_state BEGIN SELECT RAISE(ABORT,'stop'); END`); err != nil {
				t.Fatal(err)
			}
			if _, _, err = s.PromoteSession(ctx, sid, "saved", ""); err == nil {
				t.Fatal("accepted broken promotion")
			}
			if msgRawCount(t, s, `SELECT count(*) FROM sessions`) != 0 {
				t.Fatal("partial promotion")
			}
			msgJSONEqual(t, msgSelected(t, msgPages(t, s, sid, tid)).Value, `{"coins":118}`)
			if _, err = s.db.Exec(`DROP TRIGGER reject_promote`); err != nil {
				t.Fatal(err)
			}
			_, turns, err := s.PromoteSession(ctx, sid, "saved", "")
			if err != nil {
				t.Fatal(err)
			}
			promoted := msgPages(t, s, "saved", turns[len(turns)-1].ID)
			if len(promoted) != 2 || promoted[1].CandidateID == original.CandidateID || !promoted[1].Selected {
				t.Fatal(promoted)
			}
			msgJSONEqual(t, promoted[0].Value, `{"coins":125}`)
			msgJSONEqual(t, promoted[1].Value, `{"coins":118}`)
			if _, err = s.MessagePages(ctx, sid, tid); err == nil {
				t.Fatal("old handles still usable")
			}
		})
	}
}
