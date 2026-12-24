package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestMessageOperationAcrossStorage(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		a, b int
		race bool
	}{
		{"sql-ram", 0, 1, false}, {"ram-sql", 1, 0, false}, {"two-handles", 1, 2, false}, {"other-handle-ram", 0, 3, false}, {"concurrent", 1, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			a, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			b, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			dbs := []*Store{a, a, b, b}
			sids := []string{"a", "tmp_a", "b", "tmp_b"}
			var pages [4]MessagePage
			for _, i := range []int{tc.a, tc.b} {
				s, sid := dbs[i], sids[i]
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
				pages[i] = msgSelected(t, msgPages(t, s, sid, u.ID))
			}
			var writes [4]func() error
			for _, i := range []int{tc.a, tc.b} {
				p := pages[i]
				m := msgRequest(t, p.SessionID, p.CandidateID, p.TurnID, p.SelectionEpoch, p.Revision, "shared", "message.replace", `{"x":1}`)
				binding := msgBindingFor(p.SessionID)
				writes[i] = func() error { _, e := dbs[i].WriteMessage(ctx, m, binding, binding); return e }
			}
			var x, y error
			if tc.race {
				ch := make(chan error, 1)
				go func() { ch <- writes[tc.a]() }()
				y = writes[tc.b]()
				x = <-ch
			} else {
				x = writes[tc.a]()
				y = writes[tc.b]()
			}
			winner, loser := tc.a, tc.b
			if tc.race && y == nil {
				winner, loser = loser, winner
				x, y = y, x
			}
			if x != nil || !errors.Is(y, ErrMessageOperation) {
				t.Fatalf("first=%v second=%v", x, y)
			}
			if err := writes[winner](); err != nil {
				t.Fatal(err)
			}
			for _, i := range []int{winner, loser} {
				p := pages[i]
				got := msgSelected(t, msgPages(t, dbs[i], p.SessionID, p.TurnID))
				want := p.Revision
				if i == winner {
					want++
				}
				if got.Revision != want {
					t.Fatal("wrong page changed")
				}
			}
			n := msgRawCount(t, a, "SELECT count(*) FROM message_receipts")
			if IsEphemeralSession(sids[winner]) && n != 0 || !IsEphemeralSession(sids[winner]) && n != 1 {
				t.Fatalf("persistent receipts: %d", n)
			}
		})
	}
}
