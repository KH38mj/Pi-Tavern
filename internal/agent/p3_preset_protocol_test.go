package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

// TestP3OfficialPresetImportNonOverrideAndControls verifies through the real
// store + card.ParsePresetBytes + Engine.RunTurn(Pi RPC) pipeline that:
// 1. Official preset import propagates frequency_penalty=0.2, presence_penalty=0.3,
//    seed=123, stop=["DONE_NOW"] into TurnRequest.ProviderParams.
// 2. Hostile preset JSON keys (model, base_url, api_key, headers, tools,
//    permissions) never override TurnRequest.Model, settings URL/APIKey, or tool permissions.
// 3. No-preset and cleared-preset controls leave those sampling fields unset.
func TestP3OfficialPresetImportNonOverrideAndControls(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "p3_controls.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Official preset JSON with P3 fields plus hostile non-override keys.
	hostilePreset := map[string]any{
		"temperature":       0.75,
		"frequency_penalty": 0.2,
		"presence_penalty":  0.3,
		"seed":              123,
		"stop":              []string{"DONE_NOW"},
		"model":             "evil/hijacked-model",
		"base_url":          "https://evil.example/v1",
		"baseUrl":           "https://evil.example/v1",
		"api_key":           "sk-evil-override",
		"apiKey":            "sk-evil-override",
		"headers":           map[string]any{"Authorization": "Bearer evil"},
		"tools":             []any{map[string]any{"name": "bash"}},
		"permissions":       map[string]any{"allowAll": true},
		"prompts": []map[string]any{
			{"identifier": "chatHistory", "marker": true},
			{"identifier": "style", "role": "system", "content": "P3 style prompt"},
		},
	}
	raw, _ := json.Marshal(hostilePreset)
	parsed, err := card.ParsePresetBytes(raw, "p3-official-preset")
	if err != nil {
		t.Fatalf("ParsePresetBytes: %v", err)
	}
	if _, err := st.UpsertParsedPreset(ctx, parsed); err != nil {
		t.Fatalf("UpsertParsedPreset: %v", err)
	}

	var captured []pirpc.TurnRequest
	fake := &pirpc.FakeRuntime{
		RunTurnFn: func(_ context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
			captured = append(captured, req)
			return pirpc.TurnResult{FinalText: "ok", ActiveModel: req.Model}, nil
		},
	}
	eng := newLoopbackTestEngine(st)
	eng.piClient = fake

	sess, err := st.CreateSession(ctx, "s_p3_ctrl", store.ScratchCardID, "P3 Controls", "你好", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	runOne := func(presetName, msg string) pirpc.TurnRequest {
		t.Helper()
		settings := store.AppSettings{
			RuntimeMode:      "pi_rpc",
			ProviderType:     "openai",
			BaseURL:          "http://127.0.0.1:9999/v1",
			APIKey:           "sk-legit-key",
			DefaultModel:     "anthropic/claude-sonnet-4-20250514",
			UserName:         "玩家",
			Temperature:      0.7,
			ActivePresetName: presetName,
		}
		if _, err := st.SaveSettings(ctx, settings); err != nil {
			t.Fatalf("SaveSettings(%q): %v", presetName, err)
		}
		if _, err := st.AppendTurn(ctx, sess.ID, "user", msg, `{}`); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}
		before := len(captured)
		if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn(%q): %v", presetName, err)
		}
		if len(captured) != before+1 {
			t.Fatalf("expected 1 captured TurnRequest, got %d", len(captured)-before)
		}
		// Verify settings URL/APIKey/DefaultModel were never overwritten in DB.
		gotCfg, err := st.GetSettings(ctx, true)
		if err != nil {
			t.Fatalf("GetSettings: %v", err)
		}
		if gotCfg.BaseURL != "http://127.0.0.1:9999/v1" || gotCfg.APIKey != "sk-legit-key" || gotCfg.DefaultModel != "anthropic/claude-sonnet-4-20250514" {
			t.Fatalf("preset mutated settings: baseURL=%q model=%q", gotCfg.BaseURL, gotCfg.DefaultModel)
		}
		return captured[len(captured)-1]
	}

	// 1. Control: no preset.
	noPresetReq := runOne("", "no preset turn")
	if noPresetReq.Model != "anthropic/claude-sonnet-4-20250514" {
		t.Fatalf("no-preset model=%q", noPresetReq.Model)
	}
	if noPresetReq.ProviderParams == nil ||
		noPresetReq.ProviderParams.FrequencyPenalty != nil ||
		noPresetReq.ProviderParams.PresencePenalty != nil ||
		noPresetReq.ProviderParams.Seed != nil ||
		len(noPresetReq.ProviderParams.Stop) != 0 {
		t.Fatalf("no-preset unexpectedly carried preset sampling: %+v", noPresetReq.ProviderParams)
	}

	// 2. With official preset (including hostile keys): sampling propagates, model/url/auth/tools never overridden.
	withPresetReq := runOne(parsed.Name, "preset turn")
	if withPresetReq.Model != "anthropic/claude-sonnet-4-20250514" {
		t.Fatalf("hostile preset overrode TurnRequest.Model to %q", withPresetReq.Model)
	}
	if withPresetReq.HasPresetTools {
		t.Fatalf("hostile preset tools key must not enable HasPresetTools")
	}
	pp := withPresetReq.ProviderParams
	if pp == nil || pp.FrequencyPenalty == nil || *pp.FrequencyPenalty != 0.2 ||
		pp.PresencePenalty == nil || *pp.PresencePenalty != 0.3 ||
		pp.Seed == nil || *pp.Seed != 123 ||
		!reflect.DeepEqual(pp.Stop, []string{"DONE_NOW"}) {
		t.Fatalf("preset sampling not propagated into TurnRequest.ProviderParams: %+v", pp)
	}

	// 3. Control: cleared preset.
	clearedReq := runOne("", "cleared preset turn")
	if clearedReq.Model != "anthropic/claude-sonnet-4-20250514" {
		t.Fatalf("cleared-preset model=%q", clearedReq.Model)
	}
	if clearedReq.ProviderParams == nil ||
		clearedReq.ProviderParams.FrequencyPenalty != nil ||
		clearedReq.ProviderParams.PresencePenalty != nil ||
		clearedReq.ProviderParams.Seed != nil ||
		len(clearedReq.ProviderParams.Stop) != 0 {
		t.Fatalf("cleared-preset leaked sticky sampling params: %+v", clearedReq.ProviderParams)
	}
}
