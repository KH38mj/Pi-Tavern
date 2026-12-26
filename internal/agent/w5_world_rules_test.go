package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

func w5CardDoc() map[string]any {
	return map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "钟表匠",
			"description": "当前时间={{getvar::stat_data.clock.minute}} 银币={{getvar::stat_data.inv.coins}} 心情={{getvar::stat_data.mood}}",
			"first_mes":   "欢迎来到钟表店。",
			"extensions": map[string]any{
				"pi_tavern_world": map[string]any{
					"version": 1,
					"rules": map[string]any{
						"letter.left": map[string]any{"deliveryDelay": 60},
					},
					"bindings": []map[string]any{
						{"path": "stat_data.clock.minute", "source": "clock.minute"},
						{"path": "stat_data.inv.coins", "source": "item", "subject": "coins"},
						{"path": "stat_data.mail.status", "source": "job.status", "subject": "mail"},
					},
				},
			},
		},
	}
}

func TestW5UpdateVarsRejectsWorldOwnedAndAllowsNonWorld(t *testing.T) {
	ctx := context.Background()
	env := newWVEnvWithCard(t, w5CardDoc(), nil)
	sid := "w5_update_vars"
	if _, err := env.st.CreateSession(ctx, sid, env.cardID, "钟表店", "开场。", `{"stat_data":{"mood":"calm"}}`); err != nil {
		t.Fatalf("create session: %v", err)
	}
	cardPath, err := env.st.GetCardPath(ctx, env.cardID)
	if err != nil {
		t.Fatalf("get card path: %v", err)
	}
	pc, err := card.ParseFile(cardPath)
	if err != nil {
		t.Fatalf("parse card: %v", err)
	}
	if pc.WorldSpec == nil {
		t.Fatal("expected parsed card WorldSpec")
	}

	// Attempting to write a world-owned path must fail closed with zero mutation.
	out, _, nextVars := env.eng.executeTool(ctx, sid, env.cardID, pc, nil, 0, `{"stat_data":{"mood":"calm"}}`, "hi", "旅人", toolCall{
		ID:   "call_owned",
		Type: "function",
		Function: toolFunction{
			Name:      "update_vars",
			Arguments: `{"patch":{"stat_data":{"clock":{"minute":9999}}}}`,
		},
	})
	if !strings.Contains(out, "被拒绝") || nextVars != "" {
		t.Fatalf("expected ownership rejection with empty nextVars, got out=%q nextVars=%q", out, nextVars)
	}

	// Updating a non-world path on the same card must succeed.
	outOK, _, nextOK := env.eng.executeTool(ctx, sid, env.cardID, pc, nil, 0, `{"stat_data":{"mood":"calm"}}`, "hi", "旅人", toolCall{
		ID:   "call_non_world",
		Type: "function",
		Function: toolFunction{
			Name:      "update_vars",
			Arguments: `{"patch":{"stat_data":{"mood":"happy"}}}`,
		},
	})
	if strings.Contains(outOK, "被拒绝") || !strings.Contains(nextOK, `"mood":"happy"`) {
		t.Fatalf("expected non-world update_vars to succeed, got out=%q nextVars=%q", outOK, nextOK)
	}
}

func TestW5UpdateVariableBlockRejectsWorldOwnedPath(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"剧情正文。<UpdateVariable><Analysis>test</Analysis><JSONPatch>[{\"op\":\"replace\",\"path\":\"/stat_data/clock/minute\",\"value\":9999}]</JSONPatch></UpdateVariable>"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
	}))
	defer srv.Close()

	cardDir := filepath.Join(tmp, "cards")
	if err := os.MkdirAll(cardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cardBytes, _ := json.Marshal(w5CardDoc())
	if err := os.WriteFile(filepath.Join(cardDir, "clock.json"), cardBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	summaries, _, err := card.ScanDirectory(ctx, cardDir, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan: err=%v count=%d", err, len(summaries))
	}
	st, err := store.Open(filepath.Join(tmp, "w5.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai",
		BaseURL:      srv.URL + "/v1",
		APIKey:       "sk-test",
		DefaultModel: "synthetic",
		UserName:     "旅人",
	}); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(st)
	eng.SetAllowLoopbackUpstream(true) // Isolated httptest server.
	sid := "w5_mvu_reject"
	if _, err := st.CreateSession(ctx, sid, summaries[0].ID, "钟表店", "开场。", `{"stat_data":{"mood":"calm"}}`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendTurn(ctx, sid, "user", "查看状态", ""); err != nil {
		t.Fatal(err)
	}

	var events []StreamEvent
	if err := eng.RunTurn(ctx, sid, "", false, func(ev StreamEvent) {
		events = append(events, ev)
	}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	sess, err := st.GetSession(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sess.VarsJSON, "9999") {
		t.Fatalf("world-owned <UpdateVariable> mutation leaked into sessions.vars_json: %s", sess.VarsJSON)
	}
}

func TestW5ReadTimeProjectionInPromptAcrossCandidateSwitches(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	capture := &wvCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		capture.add(string(raw))
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"收到。"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
	}))
	defer srv.Close()

	cardDir := filepath.Join(tmp, "cards")
	if err := os.MkdirAll(cardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cardBytes, _ := json.Marshal(w5CardDoc())
	if err := os.WriteFile(filepath.Join(cardDir, "clock.json"), cardBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	summaries, _, err := card.ScanDirectory(ctx, cardDir, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan: err=%v count=%d", err, len(summaries))
	}
	st, err := store.Open(filepath.Join(tmp, "w5_proj.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai",
		BaseURL:      srv.URL + "/v1",
		APIKey:       "sk-test",
		DefaultModel: "synthetic",
		UserName:     "旅人",
	}); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(st)
	eng.SetAllowLoopbackUpstream(true) // Isolated httptest server.
	sid := "w5_prompt_proj"
	if _, err := st.CreateSessionWithSwipes(ctx, sid, summaries[0].ID, "钟表店", []string{"候选A", "候选B"}, 0, `{"stat_data":{"mood":"calm"}}`); err != nil {
		t.Fatal(err)
	}
	turns, err := st.ListTurns(ctx, sid)
	if err != nil || len(turns) != 1 {
		t.Fatalf("turns: err=%v len=%d", err, len(turns))
	}
	// Advance clock & add coins on candidate A.
	wvApplyRule(t, st, sid, world.AdvanceClock, "", 120)
	wvApplyRule(t, st, sid, world.ChangeItem, "coins", 7)

	if _, err := st.AppendTurn(ctx, sid, "user", "报时", ""); err != nil {
		t.Fatal(err)
	}
	if err := eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn A: %v", err)
	}
	bodies := capture.snapshot()
	if len(bodies) != 1 || !strings.Contains(bodies[0], "当前时间=120 银币=7 心情=calm") {
		t.Fatalf("prompt did not receive read-time projected stat_data: %v", bodies)
	}
	// Verify persisted sessions.vars_json still does NOT contain mirrored clock/inv fields.
	sess, err := st.GetSession(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sess.VarsJSON, "clock") || strings.Contains(sess.VarsJSON, "coins") {
		t.Fatalf("mirrored world fields must not be persisted into sessions.vars_json: %s", sess.VarsJSON)
	}
}

func TestW5PromptMacroWriteBackDoesNotPersistProjectedWorldFields(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"收到。"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
	}))
	defer srv.Close()

	doc := w5CardDoc()
	data := doc["data"].(map[string]any)
	data["description"] = "{{setvar::mood::happy}} 时间={{getvar::stat_data.clock.minute}} 银币={{getvar::stat_data.inv.coins}}"

	cardDir := filepath.Join(tmp, "cards")
	if err := os.MkdirAll(cardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cardBytes, _ := json.Marshal(doc)
	if err := os.WriteFile(filepath.Join(cardDir, "clock.json"), cardBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	summaries, _, err := card.ScanDirectory(ctx, cardDir, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan: err=%v count=%d", err, len(summaries))
	}
	st, err := store.Open(filepath.Join(tmp, "w5_macro_writeback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai",
		BaseURL:      srv.URL + "/v1",
		APIKey:       "sk-test",
		DefaultModel: "synthetic",
		UserName:     "旅人",
	}); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(st)
	eng.SetAllowLoopbackUpstream(true) // Isolated httptest server.
	sid := "w5_macro_writeback"
	if _, err := st.CreateSession(ctx, sid, summaries[0].ID, "钟表店", "开场。", `{"stat_data":{"mood":"calm"}}`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendTurn(ctx, sid, "user", "查看状态", ""); err != nil {
		t.Fatal(err)
	}
	if err := eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn must not persist read-time projected world fields: %v", err)
	}
	sess, err := st.GetSession(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sess.VarsJSON, `"mood":"happy"`) {
		t.Fatalf("expected macro setvar mood=happy persisted, got %s", sess.VarsJSON)
	}
	if strings.Contains(sess.VarsJSON, "clock") || strings.Contains(sess.VarsJSON, "coins") {
		t.Fatalf("projected world fields leaked into persisted vars_json: %s", sess.VarsJSON)
	}
}

func TestW5EngineUsesSessionSnapshotAfterCardFileRescan(t *testing.T) {
	ctx := context.Background()
	env := newWVEnvWithCard(t, w5CardDoc(), nil)
	sid := "w5_engine_snapshot"
	if _, err := env.st.CreateSession(ctx, sid, env.cardID, "钟表店", "开场。", `{"stat_data":{"mood":"calm"}}`); err != nil {
		t.Fatalf("create session: %v", err)
	}
	wvApplyRule(t, env.st, sid, world.AdvanceClock, "", 120)

	cardPath, err := env.st.GetCardPath(ctx, env.cardID)
	if err != nil {
		t.Fatalf("get card path: %v", err)
	}
	doc := w5CardDoc()
	delete(doc["data"].(map[string]any), "extensions")
	cardBytes, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cardPath, cardBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	summaries, _, err := card.ScanDirectory(ctx, filepath.Dir(cardPath), 2)
	if err != nil || len(summaries) != 1 || summaries[0].ID != env.cardID {
		t.Fatalf("rescan after rewrite: err=%v summaries=%+v", err, summaries)
	}
	if err := env.st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatal(err)
	}
	updatedCard, err := card.ParseFile(cardPath)
	if err != nil {
		t.Fatalf("parse updated card: %v", err)
	}
	if updatedCard.WorldSpec != nil {
		t.Fatal("rewritten card should have no live WorldSpec")
	}
	// Writes must still be guarded by the session's captured declaration snapshot.
	out, _, nextVars := env.eng.executeTool(ctx, sid, env.cardID, updatedCard, nil, 0, `{"stat_data":{"mood":"calm"}}`, "hi", "旅人", toolCall{
		ID:   "call_snapshot_owned",
		Type: "function",
		Function: toolFunction{
			Name:      "update_vars",
			Arguments: `{"patch":{"stat_data":{"clock":{"minute":9999}}}}`,
		},
	})
	if !strings.Contains(out, "被拒绝") || nextVars != "" {
		t.Fatalf("expected snapshot ownership rejection after card rescan, got out=%q nextVars=%q", out, nextVars)
	}
	// Prompt projection must also continue to come from the session snapshot.
	if _, err := env.st.AppendTurn(ctx, sid, "user", "报时", ""); err != nil {
		t.Fatal(err)
	}
	if err := env.eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	bodies := env.capture.snapshot()
	if len(bodies) == 0 || !strings.Contains(bodies[len(bodies)-1], "当前时间=120") {
		t.Fatalf("prompt must still project session snapshot clock=120, got %v", bodies)
	}
}
