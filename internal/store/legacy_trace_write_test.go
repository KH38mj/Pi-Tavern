package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

const legacyTraceSentinel = "LEGACY_TRACE_SENTINEL"

func legacyMultiCandidateState() string {
	return `{"traces":[{"toolName":"memory_store","title":"` + legacyTraceSentinel + `","detail":"` + legacyTraceSentinel + `"}],"swipes":[` +
		`{"content":"候选一","traces":[{"toolName":"memory_store","title":"` + legacyTraceSentinel + `","detail":"` + legacyTraceSentinel + `"}],"postVarsJson":"{\"hp\":1}","keepSwipe":"SLOT"},` +
		`{"content":"候选二","traces":[{"toolName":"pi_mcp__` + legacyTraceSentinel + `","title":"` + legacyTraceSentinel + `"}],"postVarsJson":"{\"hp\":2}","keepSwipe":"SLOT2"}` +
		`],"swipeIndex":0,"postVarsJson":"{\"hp\":1}","custom":9007199254740993,"keepState":{"story":"保留"}}`
}

func assertProjectedStoredState(t *testing.T, raw, mustKeep, keepSwipe string) {
	t.Helper()
	if strings.Contains(raw, legacyTraceSentinel) {
		t.Fatalf("raw state_json still carries legacy trace sentinel: %s", raw)
	}
	for _, want := range []string{mustKeep, "memory_store", "keepState", "保留", "9007199254740993", keepSwipe, "SLOT"} {
		if want == "" {
			continue
		}
		if !strings.Contains(raw, want) {
			t.Fatalf("raw state_json lost %q: %s", want, raw)
		}
	}
}

func rawTurnState(t *testing.T, st *Store, turnID int64) string {
	t.Helper()
	var raw string
	if err := st.db.QueryRow(`SELECT state_json FROM turns WHERE id=?`, turnID).Scan(&raw); err != nil {
		t.Fatalf("read raw state_json: %v", err)
	}
	return raw
}

func TestLegacyTraceProjectedOnFormalSwitchAndRegenerate(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "legacy_formal.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err = st.CreateSession(ctx, "s_switch", "card_1", "切换测试", "开场", "{}"); err != nil {
		t.Fatal(err)
	}
	sw, err := st.AppendTurn(ctx, "s_switch", "assistant", "旧剧情", legacyMultiCandidateState())
	if err != nil {
		t.Fatal(err)
	}
	legacy := legacyMultiCandidateState()
	if _, err = st.db.Exec(`UPDATE turns SET state_json=? WHERE id=?`, legacy, sw.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.SwitchTurnSwipeWithSession(ctx, sw.ID, 1); err != nil {
		t.Fatal(err)
	}
	assertProjectedStoredState(t, rawTurnState(t, st, sw.ID), "候选二", "keepSwipe")

	if _, err = st.CreateSession(ctx, "s_regen", "card_1", "再生成测试", "开场", "{}"); err != nil {
		t.Fatal(err)
	}
	re, err := st.AppendTurn(ctx, "s_regen", "assistant", "旧剧情", legacyMultiCandidateState())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.db.Exec(`UPDATE turns SET state_json=? WHERE id=?`, legacy, re.ID); err != nil {
		t.Fatal(err)
	}
	tx, err := st.BeginTurnTransaction(ctx, "s_regen", "regenerate", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{
		Content: "再生成正文", StateJSON: `{}`, Regenerate: true,
		TracesRaw:   []byte(`[{"toolName":"update_vars","title":"更新状态变量","detail":""}]`),
		PreVarsJSON: `{"hp":2}`, PreWIStateJSON: `{}`, PostVarsJSON: `{"hp":3}`, PostWIStateJSON: `{}`, VarsJSON: `{"hp":3}`,
	}); err != nil {
		t.Fatal(err)
	}
	assertProjectedStoredState(t, rawTurnState(t, st, re.ID), "再生成正文", "keepSwipe")
}

func TestLegacyTraceProjectedOnNormalSaveAndEphemeralPromote(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "legacy_ephemeral.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err = st.CreateSession(ctx, "s_save", "card_1", "正常存档", "开场", "{}"); err != nil {
		t.Fatal(err)
	}
	tx, err := st.BeginTurnTransaction(ctx, "s_save", "send", nil)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{
		Content: "正常剧情", StateJSON: legacyMultiCandidateState(), VarsJSON: `{"hp":1}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	assertProjectedStoredState(t, rawTurnState(t, st, saved.ID), "候选一", "keepSwipe")
	var savedContent string
	if err = st.db.QueryRow(`SELECT content FROM turns WHERE id=?`, saved.ID).Scan(&savedContent); err != nil || savedContent != "正常剧情" {
		t.Fatalf("normal save lost story content: %q %v", savedContent, err)
	}

	eph, err := st.CreateEphemeralSession(ctx, "eph_legacy", "card_1", "合成卡", "无痕测试", "开场", `{"hp":1}`, "")
	if err != nil {
		t.Fatal(err)
	}
	et, err := st.AppendTurn(ctx, eph.ID, "assistant", "旧剧情", legacyMultiCandidateState())
	if err != nil {
		t.Fatal(err)
	}
	etx, err := st.BeginTurnTransaction(ctx, eph.ID, "regenerate", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.CommitTurnTransaction(ctx, etx, TurnCommitPayload{
		Content: "无痕再生成", StateJSON: `{}`, Regenerate: true,
		TracesRaw: []byte(`[{"toolName":"memory_store","title":"` + legacyTraceSentinel + `"}]`),
		VarsJSON:  `{"hp":2}`,
	}); err != nil {
		t.Fatal(err)
	}
	turns, err := st.ListTurns(ctx, eph.ID)
	if err != nil {
		t.Fatal(err)
	}
	var ephRaw string
	for _, turn := range turns {
		if turn.ID == et.ID {
			ephRaw = turn.StateJSON
		}
	}
	if strings.Contains(ephRaw, legacyTraceSentinel) {
		t.Fatalf("ephemeral state still carries sentinel: %s", ephRaw)
	}
	if _, _, err = st.PromoteSession(ctx, eph.ID, "s_promoted", "转正"); err != nil {
		t.Fatal(err)
	}
	var permID int64
	var raw string
	if err = st.db.QueryRow(`SELECT id, state_json FROM turns WHERE session_id='s_promoted' AND role='assistant' ORDER BY id DESC LIMIT 1`).Scan(&permID, &raw); err != nil {
		t.Fatal(err)
	}
	assertProjectedStoredState(t, raw, "无痕再生成", "keepSwipe")
}

func TestLegacyTraceProjectionAcrossReorderAndFork(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, eph := range []bool{false, true} {
		sid := "legacy"
		if eph {
			sid = EphemeralPrefix + "legacy"
			_, err = s.CreateEphemeralSession(ctx, sid, "card", "test", "test", "", "{}", "")
		} else {
			_, err = s.CreateSession(ctx, sid, "card", "test", "", "{}")
		}
		if err != nil {
			t.Fatal(err)
		}
		old := strings.Replace(legacyMultiCandidateState(), `"postVarsJson":"{\"hp\":2}",`, "", 1)
		turn, err := s.AppendTurn(ctx, sid, "assistant", "候选一", old)
		if err != nil {
			t.Fatal(err)
		}
		if eph {
			s.ephMu.Lock()
			s.ephSessions[sid].turns[0].StateJSON = old
			s.ephMu.Unlock()
		} else if _, err = s.db.Exec("UPDATE turns SET state_json=? WHERE id=?", old, turn.ID); err != nil {
			t.Fatal(err)
		}
		child, err := s.ForkSession(ctx, sid+"_fork", sid, turn.ID)
		if err != nil {
			t.Fatal(err)
		}
		turns, err := s.ListTurns(ctx, child.ID)
		if err != nil || len(turns) != 1 || strings.Contains(turns[0].StateJSON, legacyTraceSentinel) {
			t.Errorf("fork carried raw diagnostics eph=%t", eph)
		}
		pages, err := s.MessagePages(ctx, sid, turn.ID)
		if err != nil || len(pages) != 2 {
			t.Fatal(err)
		}
		if err = s.ReorderMessagePages(ctx, sid, turn.ID, pages[0].SelectionEpoch, []string{pages[1].CandidateID, pages[0].CandidateID}); err != nil {
			t.Fatal(err)
		}
		turns, err = s.ListTurns(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		var x struct {
			Swipes []struct {
				KeepSwipe string `json:"keepSwipe"`
			}
		}
		if err = json.Unmarshal([]byte(turns[0].StateJSON), &x); err != nil || len(x.Swipes) != 2 || x.Swipes[0].KeepSwipe != "SLOT2" || x.Swipes[1].KeepSwipe != "SLOT" || strings.Contains(turns[0].StateJSON, legacyTraceSentinel) {
			t.Errorf("reorder lost extensions or copied traces eph=%t", eph)
		}
		changed, _, err := s.SwitchTurnSwipeWithSession(ctx, turn.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		var st TurnState
		if json.Unmarshal([]byte(changed.StateJSON), &st) != nil || st.PostVarsJSON != "" {
			t.Errorf("omitted snapshot inherited another candidate's value eph=%t", eph)
		}
	}
}
