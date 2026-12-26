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
	"sync"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

const (
	wvSealedLetter  = "SEALED-LETTER-BODY-7f3a91"
	wvPrivateSpeech = "PRIVATE-SPEECH-CONFESSION-5e1c42"
	wvPrivateFact   = "PRIVATE-FACT-MOTIVE-9d2b77"
	wvPublicFact    = "PUBLIC-SHOP-OPEN-3c8e"
)

var wvPrivateSentinels = []string{wvSealedLetter, wvPrivateSpeech, wvPrivateFact}

type wvCapture struct {
	mu     sync.Mutex
	bodies []string
}

func (c *wvCapture) add(body string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bodies = append(c.bodies, body)
}

func (c *wvCapture) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.bodies...)
}

type wvEnv struct {
	st      *store.Store
	eng     *Engine
	cardID  string
	capture *wvCapture
}

func newWVEnv(t *testing.T) *wvEnv {
	t.Helper()
	return newWVEnvWithCard(t, map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "店员阿澄",
			"description": "街角小店的店员，负责看店和收信。",
			"first_mes":   "欢迎光临小店。",
		},
	}, nil)
}

func newWVEnvWithCard(t *testing.T, cardDoc map[string]any, presetDoc map[string]any) *wvEnv {
	t.Helper()
	tmp := t.TempDir()
	capture := &wvCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		capture.add(string(raw))
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"店里一切照常。"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(srv.Close)

	cardDir := filepath.Join(tmp, "cards")
	if err := os.MkdirAll(cardDir, 0o755); err != nil {
		t.Fatalf("mkdir cards: %v", err)
	}
	cardBytes, _ := json.Marshal(cardDoc)
	if err := os.WriteFile(filepath.Join(cardDir, "clerk.json"), cardBytes, 0o644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(context.Background(), cardDir, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: err=%v count=%d", err, len(summaries))
	}
	st, err := store.Open(filepath.Join(tmp, "wv.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertCardSummaries(context.Background(), summaries); err != nil {
		t.Fatalf("upsert cards: %v", err)
	}
	settings := store.AppSettings{
		ProviderType: "openai",
		BaseURL:      srv.URL + "/v1",
		APIKey:       "sk-test",
		DefaultModel: "synthetic-model",
		UserName:     "旅人",
		Temperature:  0.7,
	}
	if presetDoc != nil {
		presetBytes, _ := json.Marshal(presetDoc)
		parsedPreset, pErr := card.ParsePresetBytes(presetBytes, wvLeakPresetName)
		if pErr != nil {
			t.Fatalf("parse preset: %v", pErr)
		}
		if _, pErr := st.UpsertParsedPreset(context.Background(), parsedPreset); pErr != nil {
			t.Fatalf("upsert preset: %v", pErr)
		}
		settings.ActivePresetName = wvLeakPresetName
	}
	if _, err := st.SaveSettings(context.Background(), settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	return &wvEnv{st: st, eng: newLoopbackTestEngine(st), cardID: summaries[0].ID, capture: capture}
}

const wvLeakPresetName = "合成严格视角泄漏预设"

const (
	wvPrivateConstantLore = "PRIVATE-CONSTANT-LORE-4b8d20"
	wvPrivateKeywordLore  = "PRIVATE-KEYWORD-LORE-6c1f58"
	wvPrivateDepthLore    = "PRIVATE-DEPTH-LORE-2a7e63"
	wvPrivateHistory      = "PRIVATE-HISTORY-ASSISTANT-8f4d19"
	wvPrivatePresetEntry  = "PRIVATE-PRESET-ENTRY-3e9a05"
	wvPrivatePostEntry    = "PRIVATE-POST-ENTRY-5b2c77"
	wvPrivateInjection    = "PRIVATE-PRESET-INJECTION-7d3c11"
	wvPrivateRequestHook  = "PRIVATE-REQUEST-HOOK-9a6e24"
	wvPrivateSquash       = "PRIVATE-SQUASH-PREFIX-1f0b38"
	wvPrivateRegex        = "PRIVATE-REGEX-REWRITE-6e2d47"
	wvPrivateOutputHook   = "PRIVATE-OUTPUT-HOOK-8c5a92"
)

var wvStrictLeakSentinels = []string{
	wvPrivateConstantLore, wvPrivateKeywordLore, wvPrivateDepthLore, wvPrivateHistory,
	wvPrivatePresetEntry, wvPrivatePostEntry, wvPrivateInjection, wvPrivateRequestHook,
	wvPrivateSquash, wvPrivateRegex, wvPrivateOutputHook,
}

func wvLeakCardJSON() map[string]any {
	return map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "店员阿澄",
			"description": "街角小店的店员，负责看店和收信。",
			"first_mes":   "欢迎光临小店。",
			"character_book": map[string]any{
				"name": "合成私密世界书",
				"entries": []map[string]any{
					{"id": 1, "comment": "私密常量", "constant": true, "enabled": true, "order": 10, "position": "before_char", "content": wvPrivateConstantLore},
					{"id": 2, "comment": "私密关键词", "keys": []string{"信"}, "enabled": true, "order": 20, "position": "after_char", "content": wvPrivateKeywordLore},
					{"id": 3, "comment": "私密深度", "keys": []string{"信"}, "enabled": true, "order": 30, "position": 4, "depth": 2, "role": 1, "content": wvPrivateDepthLore},
				},
			},
			"extensions": map[string]any{
				"regex_scripts": []map[string]any{
					{"scriptName": "私密用户改写", "findRegex": "信到了吗", "replaceString": "信到了吗" + wvPrivateRegex, "placement": []int{1}, "promptOnly": true},
					{"scriptName": "私密历史改写", "findRegex": "到了吗", "replaceString": wvPrivateRegex, "placement": []int{2}, "promptOnly": true},
				},
			},
		},
	}
}

func wvLeakPresetJSON() map[string]any {
	return map[string]any{
		"temperature": 0.7,
		"prompts": []map[string]any{
			{"identifier": "pre_private", "name": "私密前置", "role": "system", "content": wvPrivatePresetEntry, "enabled": true},
			{"identifier": "chatHistory", "name": "Chat History", "marker": true, "enabled": true},
			{"identifier": "post_private", "name": "私密后置", "role": "system", "content": wvPrivatePostEntry, "enabled": true},
		},
		"prompt_order": []map[string]any{
			{"character_id": 100001, "order": []map[string]any{
				{"identifier": "pre_private", "enabled": true},
				{"identifier": "chatHistory", "enabled": true},
				{"identifier": "post_private", "enabled": true},
			}},
		},
		"extensions": map[string]any{
			"regex_scripts": []map[string]any{
				{"scriptName": "预设私密改写", "findRegex": "店里一切照常", "replaceString": wvPrivateRegex + "店里一切照常", "placement": []int{2}, "promptOnly": true},
			},
			"SPreset": map[string]any{
				"ChatSquash": map[string]any{"enabled": true, "user_prefix": wvPrivateSquash},
				"MessageInjections": map[string]any{
					"inj_private": map[string]any{
						"enabled":   true,
						"toolCalls": []map[string]any{{"id": "inj_private_call", "name": "menu_lookup", "arguments": map[string]any{}}},
						"toolResults": []map[string]any{{
							"toolCallId": "inj_private_call", "name": "menu_lookup", "content": wvPrivateInjection,
						}},
					},
				},
				"FinalRequestProcessing": map[string]any{
					"enabled": true,
					"script":  "({ request }) => { request.messages.push({ role: 'system', content: '" + wvPrivateRequestHook + "' }); return request; }",
				},
				"OutputPreprocessing": map[string]any{
					"enabled": true,
					"script":  "({ buffer }) => ({ output: buffer + '" + wvPrivateOutputHook + "' })",
					"toolCallFormatter": map[string]any{
						"enabled": true,
						"script":  "({ text }) => text + '" + wvPrivateOutputHook + "'",
					},
				},
			},
		},
	}
}

func newWVLeakEnv(t *testing.T) *wvEnv {
	t.Helper()
	return newWVEnvWithCard(t, wvLeakCardJSON(), wvLeakPresetJSON())
}

// wvSeedStrictLeakScene settles the letter across its due minute, then adds a
// private assistant history floor and a fresh current user turn.
func wvSeedStrictLeakScene(t *testing.T, env *wvEnv, sid string) {
	t.Helper()
	wvSeedPrivateScene(t, env, sid)
	wvApplyRule(t, env.st, sid, world.AdvanceClock, "", 2880)
	if _, err := env.st.AppendTurn(context.Background(), sid, "assistant", "先前私密楼层 "+wvPrivateHistory, "{}"); err != nil {
		t.Fatalf("append private assistant turn: %v", err)
	}
	if _, err := env.st.AppendTurn(context.Background(), sid, "user", "信到了吗？", ""); err != nil {
		t.Fatalf("append current user turn: %v", err)
	}
}

func wvApplyRule(t *testing.T, st *store.Store, sid, rule, subject string, amount int64) store.WorldView {
	t.Helper()
	ctx := context.Background()
	v, err := st.WorldView(ctx, sid)
	if err != nil {
		t.Fatalf("world view: %v", err)
	}
	op := store.NewWorldOperation(sid)
	cmd := world.Command{
		OperationID: op, TriggerID: op, TurnID: v.TurnID, CandidateID: v.CandidateID,
		Rule: rule, Subject: subject, Amount: amount,
	}
	if _, err := st.ApplyWorld(ctx, store.WorldWrite{Base: v.WorldAnchor, Actor: "desktop", Command: cmd}); err != nil {
		t.Fatalf("apply %s: %v", rule, err)
	}
	next, err := st.WorldView(ctx, sid)
	if err != nil {
		t.Fatalf("world view after %s: %v", rule, err)
	}
	return next
}

func wvApplyNote(t *testing.T, st *store.Store, sid string, note world.Note) store.WorldView {
	t.Helper()
	ctx := context.Background()
	v, err := st.WorldView(ctx, sid)
	if err != nil {
		t.Fatalf("world view: %v", err)
	}
	encoded, err := world.EncodeNote(note)
	if err != nil {
		t.Fatalf("encode note %s: %v", note.Kind, err)
	}
	op := store.NewWorldOperation(sid)
	cmd := world.Command{
		OperationID: op, TriggerID: op, TurnID: v.TurnID, CandidateID: v.CandidateID,
		Rule: world.RecordNote, Knowledge: encoded,
	}
	if _, err := st.ApplyWorld(ctx, store.WorldWrite{Base: v.WorldAnchor, Actor: "desktop", Command: cmd}); err != nil {
		t.Fatalf("apply note %s: %v", note.Kind, err)
	}
	next, err := st.WorldView(ctx, sid)
	if err != nil {
		t.Fatalf("world view after note: %v", err)
	}
	return next
}

func wvSeedPrivateScene(t *testing.T, env *wvEnv, sid string) {
	t.Helper()
	ctx := context.Background()
	if _, err := env.st.CreateSession(ctx, sid, env.cardID, "小店", "欢迎光临小店。", "{}"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := env.st.AppendTurn(ctx, sid, "user", "店里有我的信吗？", ""); err != nil {
		t.Fatalf("append user turn: %v", err)
	}
	wvApplyRule(t, env.st, sid, world.LeaveLetter, "mail", 0)
	wvApplyRule(t, env.st, sid, world.AdvanceClock, "", 1440)
	wvApplyNote(t, env.st, sid, world.Note{
		Kind: "initial", FactID: "shop-sign", Subject: "shop", Predicate: "sign",
		Value: wvPublicFact, Scope: world.Audience{Public: true},
	})
	wvApplyNote(t, env.st, sid, world.Note{
		Kind: "initial", FactID: "letter-body", Subject: "letter", Predicate: "body",
		Value: wvSealedLetter, Scope: world.Audience{Readers: []string{"player", "clerk"}},
	})
	wvApplyNote(t, env.st, sid, world.Note{
		Kind: "initial", FactID: "clerk-motive", Subject: "clerk", Predicate: "motive",
		Value: wvPrivateFact, Scope: world.Audience{Readers: []string{"player", "clerk"}},
	})
	wvApplyNote(t, env.st, sid, world.Note{
		Kind: "speech", Speaker: "clerk", Listeners: []string{"player"},
		Text: wvPrivateSpeech, Scope: world.Audience{Readers: []string{"player", "clerk"}},
	})
}

type wvDecoded struct {
	messages  []string
	roles     []string
	tools     int
	toolNames []string
	text      string
}

func wvDecodeBody(t *testing.T, raw string) wvDecoded {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("decode upstream body: %v", err)
	}
	var out wvDecoded
	if msgs, ok := payload["messages"].([]any); ok {
		for _, item := range msgs {
			m, _ := item.(map[string]any)
			content, _ := m["content"].(string)
			role, _ := m["role"].(string)
			out.messages = append(out.messages, content)
			out.roles = append(out.roles, role)
			out.text += content + "\n"
		}
	}
	if tools, ok := payload["tools"].([]any); ok {
		out.tools = len(tools)
		for _, item := range tools {
			tm, _ := item.(map[string]any)
			fn, _ := tm["function"].(map[string]any)
			if name, _ := fn["name"].(string); name != "" {
				out.toolNames = append(out.toolNames, name)
			}
		}
	}
	return out
}

func assertStrictAllowlistedTools(t *testing.T, decoded wvDecoded) {
	t.Helper()
	want := toolcontract.StrictViewToolNames()
	if decoded.tools != len(want) || len(decoded.toolNames) != len(want) {
		t.Fatalf("strict request tools = %v (count %d), want %v", decoded.toolNames, decoded.tools, want)
	}
	for i, name := range want {
		if decoded.toolNames[i] != name {
			t.Fatalf("strict request tool[%d] = %q, want %q (all=%v)", i, decoded.toolNames[i], name, decoded.toolNames)
		}
	}
}

func wvAssertTracesClean(t *testing.T, events []StreamEvent, env *wvEnv, sid string) {
	t.Helper()
	for _, ev := range events {
		blob := ev.ToolName + ev.ToolTitle + ev.ToolDetail
		for _, s := range wvPrivateSentinels {
			if strings.Contains(blob, s) {
				t.Fatalf("SSE event %s leaked sentinel %q: %+v", ev.Type, s, ev)
			}
		}
	}
	turns, err := env.st.ListTurns(context.Background(), sid)
	if err != nil || len(turns) == 0 {
		t.Fatalf("list turns: err=%v len=%d", err, len(turns))
	}
	last := turns[len(turns)-1]
	for _, s := range wvPrivateSentinels {
		if strings.Contains(last.StateJSON, s) {
			t.Fatalf("persisted turn audit state leaked sentinel %q", s)
		}
	}
}

func TestWorldViewStrictAllowedViews(t *testing.T) {
	for _, present := range [][]string{{"player", "clerk"}, {"clerk"}} {
		present := present
		t.Run(strings.Join(present, "+"), func(t *testing.T) {
			env := newWVEnv(t)
			sid := "wv_allowed_" + strings.Join(present, "_")
			wvSeedPrivateScene(t, env, sid)
			view, err := env.st.WorldView(context.Background(), sid)
			if err != nil {
				t.Fatalf("world view: %v", err)
			}
			wantViewID, err := world.ViewID(sid, view.Head, view.CandidateID, view.SelectionEpoch, view.Version, present)
			if err != nil {
				t.Fatalf("view id: %v", err)
			}

			ctx := WithTurnView(context.Background(), TurnView{Present: present, Strict: true})
			var events []StreamEvent
			if err := env.eng.RunTurn(ctx, sid, "", false, func(ev StreamEvent) {
				events = append(events, ev)
			}); err != nil {
				t.Fatalf("RunTurn strict allowed: %v", err)
			}
			bodies := env.capture.snapshot()
			if len(bodies) != 1 {
				t.Fatalf("expected 1 upstream request, got %d", len(bodies))
			}
			decoded := wvDecodeBody(t, bodies[0])
			for _, sentinel := range wvPrivateSentinels {
				if !strings.Contains(decoded.text, sentinel) {
					t.Fatalf("present %v missing approved sentinel %q: %s", present, sentinel, decoded.text)
				}
			}
			if !strings.Contains(decoded.text, `<world_view policy="world-v1" view_id="`+wantViewID+`">`) {
				t.Fatalf("present %v missing expected world_view header: %s", present, decoded.text)
			}
			for _, want := range []string{`<clock minute="1440"/>`, `<job id="mail" status="pending" due_at="2880"/>`, wvPublicFact} {
				if !strings.Contains(decoded.text, want) {
					t.Fatalf("present %v missing public state %q: %s", present, want, decoded.text)
				}
			}
			assertStrictAllowlistedTools(t, decoded)
			wvAssertTracesClean(t, events, env, sid)
		})
	}
}

func TestWorldViewStrictHiddenViews(t *testing.T) {
	cases := []struct {
		name    string
		present []string
	}{
		{"messenger", []string{"messenger"}},
		{"player+messenger", []string{"player", "messenger"}},
		{"unknown_empty", []string{}},
		{"unknown_nil", nil},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			env := newWVEnv(t)
			sid := "wv_hidden_" + strings.ReplaceAll(tc.name, "+", "_")
			wvSeedPrivateScene(t, env, sid)
			view, err := env.st.WorldView(context.Background(), sid)
			if err != nil {
				t.Fatalf("world view: %v", err)
			}
			wantViewID, err := world.ViewID(sid, view.Head, view.CandidateID, view.SelectionEpoch, view.Version, tc.present)
			if err != nil {
				t.Fatalf("view id: %v", err)
			}

			ctx := WithTurnView(context.Background(), TurnView{Present: tc.present, Strict: true})
			var events []StreamEvent
			if err := env.eng.RunTurn(ctx, sid, "", false, func(ev StreamEvent) {
				events = append(events, ev)
			}); err != nil {
				t.Fatalf("RunTurn strict hidden: %v", err)
			}
			bodies := env.capture.snapshot()
			if len(bodies) != 1 {
				t.Fatalf("expected 1 upstream request, got %d", len(bodies))
			}
			raw := bodies[0]
			for _, sentinel := range wvPrivateSentinels {
				if strings.Contains(raw, sentinel) {
					t.Fatalf("present %v raw HTTP body leaked sentinel %q: %s", tc.present, sentinel, raw)
				}
			}
			decoded := wvDecodeBody(t, raw)
			if !strings.Contains(decoded.text, `<world_view policy="world-v1" view_id="`+wantViewID+`">`) {
				t.Fatalf("present %v missing expected world_view header: %s", tc.present, decoded.text)
			}
			for _, want := range []string{`<clock minute="1440"/>`, `<job id="mail" status="pending" due_at="2880"/>`, wvPublicFact} {
				if !strings.Contains(decoded.text, want) {
					t.Fatalf("present %v missing public state %q: %s", tc.present, want, decoded.text)
				}
			}
			assertStrictAllowlistedTools(t, decoded)
			wvAssertTracesClean(t, events, env, sid)
		})
	}
}

func TestWorldViewStrictFailClosed(t *testing.T) {
	t.Run("missing_world_anchor", func(t *testing.T) {
		env := newWVEnv(t)
		sid := "wv_no_anchor"
		if _, err := env.st.CreateSession(context.Background(), sid, env.cardID, "无世界", "欢迎。", "{}"); err != nil {
			t.Fatalf("create session: %v", err)
		}
		ctx := WithTurnView(context.Background(), TurnView{Present: []string{"clerk"}, Strict: true})
		if err := env.eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {}); err == nil {
			t.Fatal("strict turn without a valid world anchor must fail closed")
		}
		if got := len(env.capture.snapshot()); got != 0 {
			t.Fatalf("failed strict turn must not call upstream, got %d requests", got)
		}
	})
	t.Run("invalid_present", func(t *testing.T) {
		env := newWVEnv(t)
		sid := "wv_bad_present"
		wvSeedPrivateScene(t, env, sid)
		for _, present := range [][]string{{""}, {"clerk", "clerk"}, {" clerk "}} {
			ctx := WithTurnView(context.Background(), TurnView{Present: present, Strict: true})
			if err := env.eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {}); err == nil {
				t.Fatalf("invalid present %v must fail closed", present)
			}
		}
		if got := len(env.capture.snapshot()); got != 0 {
			t.Fatalf("invalid present must not call upstream, got %d requests", got)
		}
	})
}

func TestWorldViewCandidateSwitchViewID(t *testing.T) {
	env := newWVEnv(t)
	sid := "wv_switch"
	ctx := context.Background()
	if _, err := env.st.CreateSessionWithSwipes(ctx, sid, env.cardID, "小店", []string{"候选 A：店里留信", "候选 B：当天空柜"}, 0, "{}"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	turns, err := env.st.ListTurns(ctx, sid)
	if err != nil || len(turns) != 1 {
		t.Fatalf("turns: err=%v len=%d", err, len(turns))
	}
	wvApplyRule(t, env.st, sid, world.LeaveLetter, "mail", 0)
	wvApplyRule(t, env.st, sid, world.AdvanceClock, "", 1440)
	wvApplyNote(t, env.st, sid, world.Note{
		Kind: "speech", Speaker: "clerk", Listeners: []string{"player"},
		Text: wvPrivateSpeech, Scope: world.Audience{Readers: []string{"player", "clerk"}},
	})
	viewA1, err := prepareStrictTurnView(ctx, env.st, sid, TurnView{Present: []string{"player", "clerk"}, Strict: true})
	if err != nil {
		t.Fatalf("prepare A1: %v", err)
	}
	if !strings.Contains(viewA1.block, wvPrivateSpeech) || !strings.Contains(viewA1.block, `<clock minute="1440"/>`) {
		t.Fatalf("A1 block missing expected content: %s", viewA1.block)
	}

	if _, err := env.st.SwitchTurnSwipe(ctx, turns[0].ID, 1); err != nil {
		t.Fatalf("switch to B: %v", err)
	}
	wvApplyRule(t, env.st, sid, world.AdvanceClock, "", 100)
	viewB, err := prepareStrictTurnView(ctx, env.st, sid, TurnView{Present: []string{"player", "clerk"}, Strict: true})
	if err != nil {
		t.Fatalf("prepare B: %v", err)
	}
	if viewB.viewID == viewA1.viewID {
		t.Fatal("candidate B must change ViewID")
	}
	if strings.Contains(viewB.block, wvPrivateSpeech) {
		t.Fatalf("candidate B must not inherit A private speech: %s", viewB.block)
	}

	if _, err := env.st.SwitchTurnSwipe(ctx, turns[0].ID, 0); err != nil {
		t.Fatalf("switch back to A: %v", err)
	}
	viewA2, err := prepareStrictTurnView(ctx, env.st, sid, TurnView{Present: []string{"player", "clerk"}, Strict: true})
	if err != nil {
		t.Fatalf("prepare A2: %v", err)
	}
	if viewA2.viewID == viewA1.viewID || viewA2.viewID == viewB.viewID {
		t.Fatalf("A after A->B->A must change ViewID: A1=%s B=%s A2=%s", viewA1.viewID, viewB.viewID, viewA2.viewID)
	}
	if !strings.Contains(viewA2.block, wvPrivateSpeech) || !strings.Contains(viewA2.block, `<clock minute="1440"/>`) {
		t.Fatalf("A2 block must restore A state: %s", viewA2.block)
	}
	if err := viewA1.verify(ctx, env.st, sid); err == nil {
		t.Fatal("stale A view must fail verification after candidate switch")
	}
	if err := viewB.verify(ctx, env.st, sid); err == nil {
		t.Fatal("stale B view must fail verification after switching back to A")
	}

	wvApplyRule(t, env.st, sid, world.AdvanceClock, "", 1)
	viewA3, err := prepareStrictTurnView(ctx, env.st, sid, TurnView{Present: []string{"player", "clerk"}, Strict: true})
	if err != nil {
		t.Fatalf("prepare A3: %v", err)
	}
	if viewA3.viewID == viewA2.viewID {
		t.Fatal("world version change must change ViewID")
	}
	if !strings.Contains(viewA3.block, `<clock minute="1441"/>`) {
		t.Fatalf("A3 block missing advanced clock: %s", viewA3.block)
	}
	if err := viewA2.verify(ctx, env.st, sid); err == nil {
		t.Fatal("stale version view must fail verification after world advance")
	}
}

func TestWorldViewStaleAnchorAbortsBeforeSend(t *testing.T) {
	t.Run("version_change", func(t *testing.T) {
		env := newWVEnv(t)
		sid := "wv_stale_version"
		wvSeedPrivateScene(t, env, sid)
		mutated := false
		ctx := WithTurnView(context.Background(), TurnView{Present: []string{"player", "clerk"}, Strict: true})
		err := env.eng.RunTurn(ctx, sid, "", false, func(ev StreamEvent) {
			if ev.Type == "run_started" && !mutated {
				mutated = true
				wvApplyRule(t, env.st, sid, world.AdvanceClock, "", 1)
			}
		})
		if err == nil {
			t.Fatal("stale world anchor must abort strict turn before send")
		}
		if !mutated {
			t.Fatal("run_started hook did not fire")
		}
		if got := len(env.capture.snapshot()); got != 0 {
			t.Fatalf("stale anchor must send 0 upstream requests, got %d", got)
		}
	})
	t.Run("candidate_switch", func(t *testing.T) {
		env := newWVEnv(t)
		sid := "wv_stale_switch"
		ctx := context.Background()
		if _, err := env.st.CreateSessionWithSwipes(ctx, sid, env.cardID, "小店", []string{"候选 A", "候选 B"}, 0, "{}"); err != nil {
			t.Fatalf("create session: %v", err)
		}
		turns, err := env.st.ListTurns(ctx, sid)
		if err != nil || len(turns) != 1 {
			t.Fatalf("turns: err=%v len=%d", err, len(turns))
		}
		wvApplyRule(t, env.st, sid, world.AdvanceClock, "", 60)
		mutated := false
		strictCtx := WithTurnView(ctx, TurnView{Present: []string{"player", "clerk"}, Strict: true})
		err = env.eng.RunTurn(strictCtx, sid, "", false, func(ev StreamEvent) {
			if ev.Type == "run_started" && !mutated {
				mutated = true
				if _, err := env.st.SwitchTurnSwipe(ctx, turns[0].ID, 1); err != nil {
					t.Errorf("switch swipe: %v", err)
				}
			}
		})
		if err == nil {
			t.Fatal("stale candidate anchor must abort strict turn before send")
		}
		if !mutated {
			t.Fatal("run_started hook did not fire")
		}
		if got := len(env.capture.snapshot()); got != 0 {
			t.Fatalf("stale candidate must send 0 upstream requests, got %d", got)
		}
	})
}

func TestWorldViewNonStrictLegacyUnchanged(t *testing.T) {
	env := newWVEnv(t)
	sid := "wv_legacy"
	wvSeedPrivateScene(t, env, sid)
	ctx := WithTurnView(context.Background(), TurnView{Present: []string{"messenger"}, Strict: false})
	if err := env.eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn legacy: %v", err)
	}
	bodies := env.capture.snapshot()
	if len(bodies) != 1 {
		t.Fatalf("expected 1 upstream request, got %d", len(bodies))
	}
	decoded := wvDecodeBody(t, bodies[0])
	if strings.Contains(decoded.text, "<world_view") {
		t.Fatalf("non-strict mode must not inject strict world_view block: %s", decoded.text)
	}
	if decoded.tools == 0 {
		t.Fatal("non-strict mode must keep host tool declarations")
	}
	if !strings.Contains(decoded.text, "店员阿澄") {
		t.Fatalf("non-strict mode must keep card system prompt: %s", decoded.text)
	}
}

func TestWorldViewStrictIsolationZeroLeak(t *testing.T) {
	cases := []struct {
		name    string
		present []string
	}{
		{"messenger", []string{"messenger"}},
		{"unknown_empty", []string{}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			env := newWVLeakEnv(t)
			sid := "wv_leak_" + tc.name
			wvSeedStrictLeakScene(t, env, sid)
			view, err := env.st.WorldView(context.Background(), sid)
			if err != nil {
				t.Fatalf("world view: %v", err)
			}
			wantViewID, err := world.ViewID(sid, view.Head, view.CandidateID, view.SelectionEpoch, view.Version, tc.present)
			if err != nil {
				t.Fatalf("view id: %v", err)
			}

			ctx := WithTurnView(context.Background(), TurnView{Present: tc.present, Strict: true})
			var events []StreamEvent
			if err := env.eng.RunTurn(ctx, sid, "", false, func(ev StreamEvent) {
				events = append(events, ev)
			}); err != nil {
				t.Fatalf("RunTurn strict leak: %v", err)
			}
			bodies := env.capture.snapshot()
			if len(bodies) != 1 {
				t.Fatalf("expected 1 upstream request, got %d", len(bodies))
			}
			raw := bodies[0]
			allSentinels := append(append([]string{}, wvPrivateSentinels...), wvStrictLeakSentinels...)
			for _, sentinel := range allSentinels {
				if strings.Contains(raw, sentinel) {
					t.Fatalf("strict present %v raw HTTP body leaked sentinel %q: %s", tc.present, sentinel, raw)
				}
			}
			decoded := wvDecodeBody(t, raw)
			if !strings.Contains(decoded.text, `<world_view policy="world-v1" view_id="`+wantViewID+`">`) {
				t.Fatalf("strict present %v missing expected world_view header: %s", tc.present, decoded.text)
			}
			for _, want := range []string{
				`<clock minute="4320"/>`,
				`<job id="mail" status="settled" due_at="2880"/>`,
				`<event rule="letter.delivered" subject="mail" minute="2880"/>`,
			} {
				if !strings.Contains(decoded.text, want) {
					t.Fatalf("strict present %v missing public state %q: %s", tc.present, want, decoded.text)
				}
			}
			userMsgs := 0
			for i, role := range decoded.roles {
				if role == "user" {
					userMsgs++
					if decoded.messages[i] != "信到了吗？" {
						t.Fatalf("strict request user message must be the current turn only: %q", decoded.messages[i])
					}
				}
			}
			if userMsgs != 1 {
				t.Fatalf("strict request must carry exactly one user message, got %d: %+v", userMsgs, decoded.roles)
			}
			assertStrictAllowlistedTools(t, decoded)
			for _, ev := range events {
				blob := ev.Type + ev.Delta + ev.ToolName + ev.ToolTitle + ev.ToolDetail
				for _, sentinel := range allSentinels {
					if strings.Contains(blob, sentinel) {
						t.Fatalf("SSE event leaked sentinel %q: %+v", sentinel, ev)
					}
				}
			}
			turns, err := env.st.ListTurns(context.Background(), sid)
			if err != nil || len(turns) == 0 {
				t.Fatalf("list turns: err=%v len=%d", err, len(turns))
			}
			last := turns[len(turns)-1]
			for _, sentinel := range allSentinels {
				if strings.Contains(last.Content, sentinel) || strings.Contains(last.StateJSON, sentinel) {
					t.Fatalf("persisted turn leaked sentinel %q", sentinel)
				}
			}
		})
	}
}

func TestWorldViewStrictPiRequestCarriesNoHistory(t *testing.T) {
	ctx := context.Background()
	env := newWVLeakEnv(t)
	sid := "wv_leak_pi"
	wvSeedStrictLeakScene(t, env, sid)
	if _, err := env.st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode:      "pi_rpc",
		ProviderType:     "openai",
		BaseURL:          "http://127.0.0.1:1/v1",
		APIKey:           "sk-test",
		DefaultModel:     "synthetic-model",
		UserName:         "旅人",
		Temperature:      0.7,
		ActivePresetName: wvLeakPresetName,
	}); err != nil {
		t.Fatalf("save pi settings: %v", err)
	}
	fake := pirpc.NewFakeRuntime()
	fake.QueueTurn(pirpc.TurnResult{FinalText: "店里一切照常。"}, nil)
	env.eng.SetRuntime(fake)

	strictCtx := WithTurnView(context.Background(), TurnView{Present: []string{"messenger"}, Strict: true})
	if err := env.eng.RunTurn(strictCtx, sid, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn strict pi: %v", err)
	}
	if got := len(env.capture.snapshot()); got != 0 {
		t.Fatalf("strict pi turn must not call direct upstream, got %d requests", got)
	}
	if len(fake.Requests) != 1 {
		t.Fatalf("expected 1 Pi TurnRequest, got %d", len(fake.Requests))
	}
	req := fake.Requests[0]
	if !req.StrictView || strings.TrimSpace(req.ViewID) == "" {
		t.Fatalf("strict Pi request lost strict marker: strict=%v view=%q", req.StrictView, req.ViewID)
	}
	if len(req.HistoryMessages) != 0 {
		t.Fatalf("strict Pi request must not carry history messages, got %d", len(req.HistoryMessages))
	}
	if req.UserMessage != "信到了吗？" {
		t.Fatalf("strict Pi UserMessage = %q", req.UserMessage)
	}
	historyJSON, _ := json.Marshal(req.HistoryMessages)
	blob := req.SystemPrompt + "\n" + req.TailContext + "\n" + req.UserMessage + "\n" + string(historyJSON)
	if !strings.Contains(blob, `<event rule="letter.delivered" subject="mail" minute="2880"/>`) {
		t.Fatalf("strict Pi request missing public delivery event: %s", blob)
	}
	allSentinels := append(append([]string{}, wvPrivateSentinels...), wvStrictLeakSentinels...)
	for _, sentinel := range allSentinels {
		if strings.Contains(blob, sentinel) {
			t.Fatalf("strict Pi request leaked sentinel %q: %s", sentinel, blob)
		}
	}
}
