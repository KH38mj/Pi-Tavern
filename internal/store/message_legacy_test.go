package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strconv"
	"testing"
)

const (
	legacyLastText  = "末楼同文候选正文"
	legacyCoins118  = `{"stat_data":{"coins":118}}`
	legacyCoins125  = `{"stat_data":{"coins":125}}`
	legacyCoins100  = `{"stat_data":{"coins":100}}`
	legacyCoins90   = `{"stat_data":{"coins":90}}`
	legacyCoins7    = `{"stat_data":{"coins":7}}`
	legacyTurn20ID  = int64(20)
	legacyOldSchema = `
CREATE TABLE sessions (
	id TEXT PRIMARY KEY,
	card_id TEXT NOT NULL,
	title TEXT NOT NULL,
	vars_json TEXT NOT NULL DEFAULT '{}',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE turns (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id TEXT NOT NULL,
	role TEXT NOT NULL,
	content TEXT NOT NULL,
	state_json TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
);
CREATE INDEX idx_turns_session ON turns(session_id, id);
`
)

// legacyMessageDB writes a real SQLite file with only the original pre-message-state
// sessions/turns schema, bypassing Store.Open so migrations cannot pre-shape it.
func legacyMessageDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "legacy_messages.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open legacy sqlite: %v", err)
	}
	tx, err := db.Begin()
	if err != nil {
		_ = db.Close()
		t.Fatalf("begin legacy fixture: %v", err)
	}
	if _, err := tx.Exec(legacyOldSchema); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		t.Fatalf("create legacy schema: %v", err)
	}
	const baseTS = int64(1700000000000)
	if _, err := tx.Exec(`
		INSERT INTO sessions (id, card_id, title, vars_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, "legacy", "legacy-card", "旧库会话", legacyCoins118, baseTS, baseTS+20000); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		t.Fatalf("insert legacy session: %v", err)
	}
	if _, err := tx.Exec(`
		INSERT INTO sessions (id, card_id, title, vars_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, "other", "other-card", "另局无快照与系统末楼", legacyCoins7, baseTS, baseTS+22000); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		t.Fatalf("insert other session: %v", err)
	}

	turn18State, err := json.Marshal(TurnState{
		PreVarsJSON:  legacyCoins90,
		PostVarsJSON: legacyCoins100,
	})
	if err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		t.Fatalf("marshal turn 18 state: %v", err)
	}
	lastState, err := json.Marshal(TurnState{
		Swipes: []SwipeCandidate{
			{
				Content:      legacyLastText,
				PreVarsJSON:  legacyCoins100,
				PostVarsJSON: legacyCoins118,
				CreatedAt:    baseTS + 20000,
			},
			{
				Content:      legacyLastText,
				PreVarsJSON:  legacyCoins100,
				PostVarsJSON: legacyCoins125,
				CreatedAt:    baseTS + 20001,
			},
		},
		SwipeIndex:   0,
		PreVarsJSON:  legacyCoins100,
		PostVarsJSON: legacyCoins118,
	})
	if err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		t.Fatalf("marshal legacy last state: %v", err)
	}

	for i := 1; i <= 20; i++ {
		role := "user"
		content := "历史楼 " + strconv.Itoa(i)
		if i%2 == 0 {
			role = "assistant"
		}
		stateJSON := ""
		switch i {
		case 18:
			stateJSON = string(turn18State)
		case 20:
			content = legacyLastText
			stateJSON = string(lastState)
		}
		if _, err := tx.Exec(`
			INSERT INTO turns (id, session_id, role, content, state_json, created_at)
			VALUES (?, ?, ?, ?, ?, ?)
		`, i, "legacy", role, content, stateJSON, baseTS+int64(i)*1000); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			t.Fatalf("insert legacy turn %d: %v", i, err)
		}
	}
	for _, row := range []struct {
		id      int
		role    string
		content string
	}{
		{21, "assistant", "单页无快照"},
		{22, "system", "系统末楼"},
	} {
		if _, err := tx.Exec(`
			INSERT INTO turns (id, session_id, role, content, state_json, created_at)
			VALUES (?, ?, ?, ?, ?, ?)
		`, row.id, "other", row.role, row.content, "", baseTS+int64(row.id)*1000); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			t.Fatalf("insert other turn %d: %v", row.id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		_ = db.Close()
		t.Fatalf("commit legacy fixture: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy fixture: %v", err)
	}
	return path
}

func mustLegacyTurnState(t *testing.T, raw string) TurnState {
	t.Helper()
	var st TurnState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		t.Fatalf("unmarshal turn state %q: %v", raw, err)
	}
	return st
}

func assertLegacyLastTurn(t *testing.T, turn Turn, wantIndex int, wantVars string) {
	t.Helper()
	if turn.Content != legacyLastText {
		t.Fatalf("turn %d content = %q, want %q", turn.ID, turn.Content, legacyLastText)
	}
	st := mustLegacyTurnState(t, turn.StateJSON)
	if st.SwipeIndex != wantIndex {
		t.Fatalf("turn %d swipeIndex = %d, want %d", turn.ID, st.SwipeIndex, wantIndex)
	}
	if st.PostVarsJSON != wantVars {
		t.Fatalf("turn %d postVarsJson = %q, want %q", turn.ID, st.PostVarsJSON, wantVars)
	}
	if len(st.Swipes) != 2 {
		t.Fatalf("turn %d swipes = %d, want 2", turn.ID, len(st.Swipes))
	}
	if st.Swipes[0].Content != legacyLastText || st.Swipes[1].Content != legacyLastText {
		t.Fatalf("turn %d same-text candidate contents changed: %q / %q", turn.ID, st.Swipes[0].Content, st.Swipes[1].Content)
	}
	if st.Swipes[0].PostVarsJSON != legacyCoins118 || st.Swipes[1].PostVarsJSON != legacyCoins125 {
		t.Fatalf("turn %d candidates overwritten: A=%q B=%q", turn.ID, st.Swipes[0].PostVarsJSON, st.Swipes[1].PostVarsJSON)
	}
	if st.Swipes[0].PreVarsJSON != legacyCoins100 || st.Swipes[1].PreVarsJSON != legacyCoins100 {
		t.Fatalf("turn %d candidate pre snapshots changed: A=%q B=%q", turn.ID, st.Swipes[0].PreVarsJSON, st.Swipes[1].PreVarsJSON)
	}
}

func TestLegacyMessageDBOldBehaviorBeforeMessageState(t *testing.T) {
	ctx := context.Background()
	path := legacyMessageDB(t)

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy db: %v", err)
	}
	legacyTurns, err := st.ListTurns(ctx, "legacy")
	if err != nil {
		t.Fatalf("ListTurns legacy: %v", err)
	}
	if len(legacyTurns) != 20 {
		t.Fatalf("legacy turns = %d, want 20", len(legacyTurns))
	}
	for i, turn := range legacyTurns {
		if turn.ID != int64(i+1) || turn.SessionID != "legacy" {
			t.Fatalf("legacy turn[%d] id/session = %d/%q", i, turn.ID, turn.SessionID)
		}
	}
	assertLegacyLastTurn(t, legacyTurns[19], 0, legacyCoins118)
	originalTurn18State := legacyTurns[17].StateJSON
	if mustLegacyTurnState(t, originalTurn18State).PostVarsJSON != legacyCoins100 {
		t.Fatalf("fixture turn 18 snapshot missing: %q", originalTurn18State)
	}

	legacySess, err := st.GetSession(ctx, "legacy")
	if err != nil {
		t.Fatalf("GetSession legacy: %v", err)
	}
	if legacySess.VarsJSON != legacyCoins118 {
		t.Fatalf("legacy session vars = %q, want %q", legacySess.VarsJSON, legacyCoins118)
	}
	otherTurns, err := st.ListTurns(ctx, "other")
	if err != nil {
		t.Fatalf("ListTurns other: %v", err)
	}
	if len(otherTurns) != 2 || otherTurns[0].Role != "assistant" || otherTurns[0].Content != "单页无快照" || otherTurns[0].StateJSON != "" || otherTurns[1].Role != "system" || otherTurns[1].Content != "系统末楼" || otherTurns[1].StateJSON != "" {
		t.Fatalf("other legacy turns changed: %+v", otherTurns)
	}
	otherBefore, err := st.GetSession(ctx, "other")
	if err != nil {
		t.Fatalf("GetSession other: %v", err)
	}

	// Single-page no-snapshot floors and a trailing system floor keep the old no-op behavior.
	for _, tc := range []struct {
		name   string
		turnID int64
	}{
		{"single-page no snapshot", otherTurns[0].ID},
		{"last system floor", otherTurns[1].ID},
	} {
		got, sess, err := st.SwitchTurnSwipeWithSession(ctx, tc.turnID, 1)
		if err != nil {
			t.Fatalf("SwitchTurnSwipe %s: %v", tc.name, err)
		}
		if got.Content != otherTurns[tc.turnID-otherTurns[0].ID].Content || got.StateJSON != "" {
			t.Fatalf("SwitchTurnSwipe %s mutated turn: %+v", tc.name, got)
		}
		if sess == nil || sess.VarsJSON != otherBefore.VarsJSON {
			t.Fatalf("SwitchTurnSwipe %s mutated session vars: %+v", tc.name, sess)
		}
	}

	// Last-floor legacy swipe: A -> B -> A restores each candidate's own snapshot.
	turnB, sessB, err := st.SwitchTurnSwipeWithSession(ctx, legacyTurn20ID, 1)
	if err != nil {
		t.Fatalf("switch legacy last floor to B: %v", err)
	}
	assertLegacyLastTurn(t, *turnB, 1, legacyCoins125)
	if sessB == nil || sessB.VarsJSON != legacyCoins125 {
		t.Fatalf("session vars after B = %+v, want %s", sessB, legacyCoins125)
	}
	turnA, sessA, err := st.SwitchTurnSwipeWithSession(ctx, legacyTurn20ID, 0)
	if err != nil {
		t.Fatalf("switch legacy last floor back to A: %v", err)
	}
	assertLegacyLastTurn(t, *turnA, 0, legacyCoins118)
	if sessA == nil || sessA.VarsJSON != legacyCoins118 {
		t.Fatalf("session vars after A = %+v, want %s", sessA, legacyCoins118)
	}
	afterTurns, err := st.ListTurns(ctx, "legacy")
	if err != nil {
		t.Fatalf("ListTurns legacy after swipes: %v", err)
	}
	if len(afterTurns) != 20 || afterTurns[17].StateJSON != originalTurn18State {
		t.Fatalf("legacy history or turn 18 snapshot changed after swipes")
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	// Reopen proves persisted legacy snapshots and candidate selection survive restart.
	st, err = Open(path)
	if err != nil {
		t.Fatalf("reopen legacy db: %v", err)
	}
	reopenedTurns, err := st.ListTurns(ctx, "legacy")
	if err != nil {
		t.Fatalf("ListTurns legacy after reopen: %v", err)
	}
	if len(reopenedTurns) != 20 {
		t.Fatalf("legacy turns after reopen = %d, want 20", len(reopenedTurns))
	}
	assertLegacyLastTurn(t, reopenedTurns[19], 0, legacyCoins118)
	if reopenedTurns[17].StateJSON != originalTurn18State {
		t.Fatalf("turn 18 snapshot changed after reopen")
	}
	reopenedSess, err := st.GetSession(ctx, "legacy")
	if err != nil || reopenedSess.VarsJSON != legacyCoins118 {
		t.Fatalf("legacy session vars after reopen = %+v err=%v", reopenedSess, err)
	}

	// ForkSession copies the full prefix and candidate snapshots without aliasing the source.
	forkTip, err := st.ForkSession(ctx, "legacy-fork-tip", "legacy", legacyTurn20ID)
	if err != nil {
		t.Fatalf("ForkSession tip: %v", err)
	}
	if forkTip.VarsJSON != legacyCoins118 {
		t.Fatalf("fork tip vars = %q, want %q", forkTip.VarsJSON, legacyCoins118)
	}
	forkTurns, err := st.ListTurns(ctx, "legacy-fork-tip")
	if err != nil {
		t.Fatalf("ListTurns fork tip: %v", err)
	}
	if len(forkTurns) != 20 {
		t.Fatalf("fork tip turns = %d, want 20", len(forkTurns))
	}
	assertLegacyLastTurn(t, forkTurns[19], 0, legacyCoins118)
	forkB, forkSessB, err := st.SwitchTurnSwipeWithSession(ctx, forkTurns[19].ID, 1)
	if err != nil {
		t.Fatalf("switch fork tip to B: %v", err)
	}
	assertLegacyLastTurn(t, *forkB, 1, legacyCoins125)
	if forkSessB == nil || forkSessB.VarsJSON != legacyCoins125 {
		t.Fatalf("fork tip vars after B = %+v", forkSessB)
	}
	sourceAfterFork, _ := st.ListTurns(ctx, "legacy")
	assertLegacyLastTurn(t, sourceAfterFork[19], 0, legacyCoins118)
	sourceSessAfterFork, _ := st.GetSession(ctx, "legacy")
	if sourceSessAfterFork == nil || sourceSessAfterFork.VarsJSON != legacyCoins118 {
		t.Fatalf("source session changed through fork: %+v", sourceSessAfterFork)
	}

	forkMid, err := st.ForkSession(ctx, "legacy-fork-mid", "legacy", 19)
	if err != nil {
		t.Fatalf("ForkSession mid: %v", err)
	}
	if forkMid.VarsJSON != legacyCoins100 {
		t.Fatalf("fork mid vars = %q, want %q", forkMid.VarsJSON, legacyCoins100)
	}
	forkMidTurns, err := st.ListTurns(ctx, "legacy-fork-mid")
	if err != nil {
		t.Fatalf("ListTurns fork mid: %v", err)
	}
	if len(forkMidTurns) != 19 || forkMidTurns[17].StateJSON != originalTurn18State {
		t.Fatalf("fork mid prefix/snapshot mismatch: len=%d", len(forkMidTurns))
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store after fork: %v", err)
	}

	// Final reopen: branch selection and source snapshots stay isolated.
	st, err = Open(path)
	if err != nil {
		t.Fatalf("final reopen legacy db: %v", err)
	}
	defer st.Close()
	finalLegacy, err := st.ListTurns(ctx, "legacy")
	if err != nil || len(finalLegacy) != 20 {
		t.Fatalf("final ListTurns legacy: len=%d err=%v", len(finalLegacy), err)
	}
	assertLegacyLastTurn(t, finalLegacy[19], 0, legacyCoins118)
	finalLegacySess, _ := st.GetSession(ctx, "legacy")
	if finalLegacySess.VarsJSON != legacyCoins118 {
		t.Fatalf("final source vars = %q", finalLegacySess.VarsJSON)
	}
	finalForkTurns, err := st.ListTurns(ctx, "legacy-fork-tip")
	if err != nil || len(finalForkTurns) != 20 {
		t.Fatalf("final ListTurns fork: len=%d err=%v", len(finalForkTurns), err)
	}
	assertLegacyLastTurn(t, finalForkTurns[19], 1, legacyCoins125)
	finalForkSess, _ := st.GetSession(ctx, "legacy-fork-tip")
	if finalForkSess.VarsJSON != legacyCoins125 {
		t.Fatalf("final fork vars = %q, want %q", finalForkSess.VarsJSON, legacyCoins125)
	}
	finalMid, err := st.ListTurns(ctx, "legacy-fork-mid")
	if err != nil || len(finalMid) != 19 || finalMid[17].StateJSON != originalTurn18State {
		t.Fatalf("final fork mid mismatch: len=%d err=%v", len(finalMid), err)
	}
	finalOther, err := st.ListTurns(ctx, "other")
	if err != nil || len(finalOther) != 2 || finalOther[0].StateJSON != "" || finalOther[1].Role != "system" {
		t.Fatalf("final other turns changed: %+v err=%v", finalOther, err)
	}
	finalOtherSess, _ := st.GetSession(ctx, "other")
	if finalOtherSess.VarsJSON != legacyCoins7 {
		t.Fatalf("final other session vars = %q, want %q", finalOtherSess.VarsJSON, legacyCoins7)
	}
}
