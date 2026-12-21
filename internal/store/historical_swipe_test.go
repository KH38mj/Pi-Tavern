package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func setupHistoricalSwipeSession(t *testing.T, st *Store, id string, ephemeral bool) (turnID, greetingID int64, sessionID string) {
	t.Helper()
	ctx := context.Background()
	var sess *Session
	var err error
	if ephemeral {
		sess, err = st.CreateEphemeralSessionWithSwipes(ctx, EphemeralPrefix+id, "card_hist", "历史卡", "历史测试", []string{"开场甲", "开场乙"}, 0, `{"score":0}`, "")
	} else {
		sess, err = st.CreateSessionWithSwipes(ctx, id, "card_hist", "历史测试", []string{"开场甲", "开场乙"}, 0, `{"score":0}`)
	}
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	turns, err := st.ListTurns(ctx, sess.ID)
	if err != nil || len(turns) == 0 {
		t.Fatalf("list initial turns: %v %+v", err, turns)
	}
	greetingID = turns[0].ID
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "第一轮", ""); err != nil {
		t.Fatalf("append user: %v", err)
	}
	if _, err := st.CommitAssistantTurnState(ctx, sess.ID, "A版本", matrixState(`{"score":0}`, `{}`, `{"score":1}`, `{}`), `{"score":1}`, `{}`); err != nil {
		t.Fatalf("commit A: %v", err)
	}
	last, err := st.AppendTurnSwipeWithState(ctx, sess.ID, "B版本", nil, `{"score":0}`, `{}`, `{"score":2}`, `{}`)
	if err != nil {
		t.Fatalf("append swipe B: %v", err)
	}
	if len(last.StateJSON) == 0 {
		t.Fatalf("append swipe B returned empty state")
	}
	// The swipe helper returns the assistant floor carrying swipes; locate it by content as a guard.
	turns, _ = st.ListTurns(ctx, sess.ID)
	turnID = last.ID
	for _, tr := range turns {
		if tr.Role == "assistant" && tr.Content == "B版本" {
			turnID = tr.ID
		}
	}
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "下一轮", ""); err != nil {
		t.Fatalf("append next user: %v", err)
	}
	if _, err := st.CommitAssistantTurnState(ctx, sess.ID, "C版本", matrixState(`{"score":2}`, `{}`, `{"score":3}`, `{}`), `{"score":3}`, `{}`); err != nil {
		t.Fatalf("commit C: %v", err)
	}
	return turnID, greetingID, sess.ID
}

func TestHistoricalSwipeRepeatNoOpAndRejectFormalAndEphemeral(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "historical_swipe.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	for _, ephemeral := range []bool{false, true} {
		name := "formal"
		if ephemeral {
			name = "ephemeral"
		}
		t.Run(name, func(t *testing.T) {
			turnID, greetingID, sid := setupHistoricalSwipeSession(t, st, "hist_"+name, ephemeral)

			beforeSess, err := st.GetSession(ctx, sid)
			if err != nil {
				t.Fatalf("GetSession: %v", err)
			}
			if !strings.Contains(beforeSess.VarsJSON, `"score":3`) {
				t.Fatalf("setup vars: %s", beforeSess.VarsJSON)
			}
			beforeTurns, _ := st.ListTurns(ctx, sid)
			if len(beforeTurns) != 5 {
				t.Fatalf("setup turns=%d", len(beforeTurns))
			}
			beforeEvents, _ := st.ListVariableEvents(ctx, sid, 50)

			// Re-selecting the already-active swipe on a historical floor must be a no-op.
			turn, sess, err := st.SwitchTurnSwipeWithSession(ctx, turnID, 1)
			if err != nil {
				t.Fatalf("repeat current swipe: %v", err)
			}
			if turn == nil || turn.Content != "B版本" {
				t.Fatalf("repeat current swipe changed content: %+v", turn)
			}
			if sess == nil || !strings.Contains(sess.VarsJSON, `"score":3`) {
				t.Fatalf("repeat current swipe changed vars: %+v", sess)
			}
			afterRepeatTurns, _ := st.ListTurns(ctx, sid)
			afterRepeatEvents, _ := st.ListVariableEvents(ctx, sid, 50)
			if len(afterRepeatTurns) != len(beforeTurns) || len(afterRepeatEvents) != len(beforeEvents) {
				t.Fatalf("repeat swipe had side effects: turns=%d events=%d", len(afterRepeatTurns), len(afterRepeatEvents))
			}

			// Switching a historical floor that owns snapshots/memories must be rejected
			// instead of overwriting later floors' variables or memories.
			if _, _, err := st.SwitchTurnSwipeWithSession(ctx, turnID, 0); !errors.Is(err, ErrHistoricalSwipeNeedsFork) {
				t.Fatalf("expected ErrHistoricalSwipeNeedsFork on historical switch, got %v", err)
			}
			afterRejectSess, _ := st.GetSession(ctx, sid)
			if afterRejectSess.VarsJSON != beforeSess.VarsJSON {
				t.Fatalf("rejected switch mutated vars: %s", afterRejectSess.VarsJSON)
			}
			afterRejectTurns, _ := st.ListTurns(ctx, sid)
			if len(afterRejectTurns) != len(beforeTurns) {
				t.Fatalf("rejected switch changed turn count: %d", len(afterRejectTurns))
			}
			for i := range beforeTurns {
				if afterRejectTurns[i].ID != beforeTurns[i].ID || afterRejectTurns[i].Content != beforeTurns[i].Content {
					t.Fatalf("rejected switch mutated turn %d: %+v -> %+v", i, beforeTurns[i], afterRejectTurns[i])
				}
			}
			if _, _, err := st.ReplaceTurnSwipes(ctx, turnID, []string{"A版本", "B版本改"}, 0); !errors.Is(err, ErrHistoricalSwipeNeedsFork) {
				t.Fatalf("expected ErrHistoricalSwipeNeedsFork on historical replace, got %v", err)
			}

			// Greeting floor (stateless swipes) keeps working even with later floors.
			gTurn, gSess, err := st.SwitchTurnSwipeWithSession(ctx, greetingID, 1)
			if err != nil {
				t.Fatalf("greeting switch should stay allowed: %v", err)
			}
			if gTurn.Content != "开场乙" {
				t.Fatalf("greeting content not switched: %q", gTurn.Content)
			}
			if gSess == nil || !strings.Contains(gSess.VarsJSON, `"score":3`) {
				t.Fatalf("greeting switch wiped later vars: %+v", gSess)
			}

			// Repeating the greeting's current index is also a no-op.
			revBefore, evsBefore := 0, len(beforeEvents)
			_ = st.db.QueryRowContext(ctx, `SELECT state_revision FROM sessions WHERE id = ?`, sid).Scan(&revBefore)
			if _, _, err := st.SwitchTurnSwipeWithSession(ctx, greetingID, 1); err != nil {
				t.Fatalf("repeat greeting swipe: %v", err)
			}
			revAfter := 0
			_ = st.db.QueryRowContext(ctx, `SELECT state_revision FROM sessions WHERE id = ?`, sid).Scan(&revAfter)
			evsAfter, _ := st.ListVariableEvents(ctx, sid, 50)
			if revAfter != revBefore || len(evsAfter) != evsBefore {
				t.Fatalf("repeat greeting swipe bumped state: rev %d->%d events %d->%d", revBefore, revAfter, evsBefore, len(evsAfter))
			}
		})
	}
}

func TestHistoricalSwipeRejectsMemoryBearingFloor(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "historical_swipe_mem.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	_, greetingID, sid := setupHistoricalSwipeSession(t, st, "hist_mem", false)

	// Attach a memory sourced from the greeting floor. Even though greeting swipes
	// carry no variable snapshots, switching it on a non-last floor would resync
	// that floor's memories, so it must be rejected as well.
	if _, err := st.AddMemoryWithSource(ctx, "card_hist", "fact", "开场记忆", sid, greetingID); err != nil {
		t.Fatalf("AddMemoryWithSource: %v", err)
	}
	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, greetingID, 1); !errors.Is(err, ErrHistoricalSwipeNeedsFork) {
		t.Fatalf("expected ErrHistoricalSwipeNeedsFork for memory-bearing historical floor, got %v", err)
	}
}

func TestLastTurnSwipeStillSwitchesState(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "last_swipe.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	sess, err := st.CreateSession(ctx, "last_swipe", "card_hist", "末楼", "", `{"score":0}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.CommitAssistantTurnState(ctx, sess.ID, "A", matrixState(`{"score":0}`, `{}`, `{"score":1}`, `{}`), `{"score":1}`, `{}`); err != nil {
		t.Fatalf("commit A: %v", err)
	}
	turn, err := st.AppendTurnSwipeWithState(ctx, sess.ID, "B", nil, `{"score":0}`, `{}`, `{"score":2}`, `{}`)
	if err != nil {
		t.Fatalf("append B: %v", err)
	}
	sw, sess2, err := st.SwitchTurnSwipeWithSession(ctx, turn.ID, 0)
	if err != nil {
		t.Fatalf("last turn swipe failed: %v", err)
	}
	if sw.Content != "A" || sess2.VarsJSON != `{"score":1}` {
		t.Fatalf("last turn swipe state mismatch: content=%q vars=%s", sw.Content, sess2.VarsJSON)
	}
}
