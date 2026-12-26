package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestPersonasExternalWorldbooksMultimodalImagesAndJSONLRoundTrip(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := store.Open(filepath.Join(tmpDir, "full4.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// -------------------------------------------------------------------------
	// 1. Multi-Persona Library & Per-Session Binding ({{user}} + {{persona}})
	// -------------------------------------------------------------------------
	pSensei, err := st.UpsertPersona(ctx, store.Persona{
		Name:        "夏莱老师",
		Avatar:      "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=",
		Description: "基沃托斯联邦搜查社团夏莱的顾问老师，随身带着什亭之匣平板。",
		IsDefault:   true,
	})
	if err != nil {
		t.Fatalf("UpsertPersona sensei: %v", err)
	}
	pKnight, err := st.UpsertPersona(ctx, store.Persona{
		Name:        "灰烬骑士",
		Description: "身穿黑铁铠甲的北方流浪剑士。",
		IsDefault:   false,
	})
	if err != nil {
		t.Fatalf("UpsertPersona knight: %v", err)
	}

	// -------------------------------------------------------------------------
	// 2. External Standalone Worldbook (.json) Parsing, Global & Session Mount
	// -------------------------------------------------------------------------
	rawWB := `{
		"name": "基沃托斯外置总设定集",
		"entries": {
			"0": {
				"uid": 101,
				"comment": "夏莱值班室常驻设定",
				"constant": true,
				"disable": false,
				"position": 0,
				"order": 10,
				"content": "【常驻地标】夏莱地下值班室备有给{{user}}准备的焦糖布丁。"
			},
			"1": {
				"uid": 102,
				"key": ["万魔殿", "伊吹"],
				"comment": "格黑娜吉祥物词条",
				"constant": false,
				"disable": false,
				"position": 4,
				"depth": 2,
				"order": 20,
				"content": "【触发词条】万魔殿巡逻队最喜欢吃甜点，且认识{{persona}}。"
			}
		}
	}`
	wbName, wbEntries, err := card.ParseWorldbookBytes([]byte(rawWB), "kivotos_lore")
	if err != nil {
		t.Fatalf("ParseWorldbookBytes: %v", err)
	}
	if wbName != "基沃托斯外置总设定集" || len(wbEntries) != 2 {
		t.Fatalf("unexpected parsed worldbook: name=%q entries=%d", wbName, len(wbEntries))
	}
	savedWB, err := st.UpsertWorldbook(ctx, "", wbName, wbEntries, false)
	if err != nil {
		t.Fatalf("UpsertWorldbook: %v", err)
	}

	// Capture upstream OpenAI multimodal payload
	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"看清了你贴的参考服装图片，万魔殿巡逻开始！\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	cfg, _ := st.GetSettings(ctx, true)
	cfg.RuntimeMode = "direct"
	cfg.ProviderType = "openai"
	cfg.BaseURL = srv.URL
	cfg.DefaultModel = "gemini-4-hydrogen"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	// Create session bound specifically to pKnight first, then switch to pSensei and mount external WB
	sess, err := st.CreateSession(ctx, "s_full4", store.ScratchCardID, "四合一联调局", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.UpdateSessionPersona(ctx, sess.ID, pKnight.ID); err != nil {
		t.Fatalf("UpdateSessionPersona knight: %v", err)
	}
	effName, _, _, _ := st.ResolveEffectivePersona(ctx, &store.Session{PersonaID: pKnight.ID}, cfg)
	if effName != "灰烬骑士" {
		t.Fatalf("expected knight persona override, got %q", effName)
	}
	// Switch session back to Sensei and mount standalone worldbook to this session
	if _, err := st.UpdateSessionPersona(ctx, sess.ID, pSensei.ID); err != nil {
		t.Fatalf("UpdateSessionPersona sensei: %v", err)
	}
	if _, err := st.UpdateSessionWorldbooks(ctx, sess.ID, []string{savedWB.ID}); err != nil {
		t.Fatalf("UpdateSessionWorldbooks: %v", err)
	}

	// -------------------------------------------------------------------------
	// 3. Multimodal Image Attachment in User Turn -> OpenAI image_url Array
	// -------------------------------------------------------------------------
	att, err := store.ParseDataURL("data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=", "outfit_ref.png")
	if err != nil {
		t.Fatalf("ParseDataURL: %v", err)
	}
	stBytes, _ := json.Marshal(store.TurnState{Images: []store.MediaAttachment{att}})
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "按这张服装图让万魔殿的伊吹出场", string(stBytes)); err != nil {
		t.Fatalf("AppendTurn with image: %v", err)
	}

	eng := newLoopbackTestEngine(st)
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	if capturedBody == nil {
		t.Fatalf("expected upstream request to be captured")
	}
	msgs := capturedBody["messages"].([]any)
	sysPrompt := msgs[0].(map[string]any)["content"].(string)

	// Verify Persona + Constant external worldbook entry + {{user}} macro were injected into SystemPrompt!
	if !strings.Contains(sysPrompt, "夏莱老师") || !strings.Contains(sysPrompt, "什亭之匣平板") {
		t.Fatalf("bound persona missing from system prompt:\n%s", sysPrompt)
	}
	if !strings.Contains(sysPrompt, "给夏莱老师准备的焦糖布丁") {
		t.Fatalf("external worldbook constant entry or {{user}} macro missing from system prompt:\n%s", sysPrompt)
	}

	// Verify dynamic keyword entry ("万魔殿") + {{persona}} macro triggered, and multimodal image_url was serialized!
	foundKeywordLore := false
	foundImagePart := false
	for _, rawM := range msgs {
		m := rawM.(map[string]any)
		switch c := m["content"].(type) {
		case string:
			if strings.Contains(c, "万魔殿巡逻队最喜欢吃甜点") && strings.Contains(c, "什亭之匣平板") {
				foundKeywordLore = true
			}
		case []any:
			for _, p := range c {
				pm, _ := p.(map[string]any)
				if pm["type"] == "image_url" {
					foundImagePart = true
				}
			}
		}
	}
	if !foundKeywordLore {
		t.Fatalf("expected external worldbook keyword entry with {{persona}} expansion in dynamic block: %+v", msgs)
	}
	if !foundImagePart {
		t.Fatalf("expected multimodal image_url part in OpenAI user message: %+v", msgs)
	}

	// -------------------------------------------------------------------------
	// 4. SillyTavern `.jsonl` Chat Export & Lossless Re-Import Round-Trip
	// -------------------------------------------------------------------------
	exportedBytes, fileName, err := st.ExportSillyTavernJSONL(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ExportSillyTavernJSONL: %v", err)
	}
	if !strings.HasSuffix(fileName, ".jsonl") || len(exportedBytes) == 0 {
		t.Fatalf("unexpected export result: file=%q len=%d", fileName, len(exportedBytes))
	}

	// Also feed an authentic SillyTavern multi-swipe + chat_metadata.variables JSONL
	authenticST := strings.Join([]string{
		`{"user_name":"夏莱老师","character_name":"丹花伊吹","create_date":"2026-12-04","chat_metadata":{"variables":{"stat_data":{"好感度":88,"布丁数量":3}}}}`,
		`{"name":"丹花伊吹","is_user":false,"mes":"老师好呀！伊吹今天乖乖来值班啦~","swipes":["老师好呀！伊吹今天乖乖来值班啦~","呜哇，是老师！有布丁吃吗？"],"swipe_id":0}`,
		`{"name":"夏莱老师","is_user":true,"mes":"摸摸伊吹的脑袋，递给她焦糖布丁","extra":{"image":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="}}`,
		`{"name":"丹花伊吹","is_user":false,"mes":"好耶！！谢谢老师喵！"}`,
	}, "\n")

	impSess, impTurns, err := st.ImportSillyTavernJSONL(ctx, "s_imported_st", []byte(authenticST), "", "伊吹值班旧档")
	if err != nil {
		t.Fatalf("ImportSillyTavernJSONL: %v", err)
	}
	if len(impTurns) != 3 {
		t.Fatalf("expected 3 imported turns, got %d", len(impTurns))
	}
	if !strings.Contains(impSess.VarsJSON, `"好感度":88`) {
		t.Fatalf("expected SillyTavern chat_metadata.variables preserved in VarsJSON, got %s", impSess.VarsJSON)
	}
	imgs := store.ExtractTurnImages(impTurns[1].StateJSON)
	if len(imgs) != 1 {
		t.Fatalf("expected SillyTavern extra.image preserved as TurnState.Images attachment, got %+v", impTurns[1])
	}
	// Verify multi-swipe candidate survived import
	swipedTurn, err := st.SwitchTurnSwipe(ctx, impTurns[0].ID, 1)
	if err != nil {
		t.Fatalf("SwitchTurnSwipe on imported turn: %v", err)
	}
	if !strings.Contains(swipedTurn.Content, "有布丁吃吗") {
		t.Fatalf("expected imported swipe #2 content, got %q", swipedTurn.Content)
	}
}
