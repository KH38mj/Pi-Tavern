package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestResolveRequestedModelFactoryPlaceholder(t *testing.T) {
	managed := store.AppSettings{DefaultModel: "qa/sample", Models: []string{"qa/sample"}, ModelsSource: ""}
	legacy := store.AppSettings{DefaultModel: "gemini-4-carbon", Models: []string{"gemini-4-carbon", "gemini-3-pro"}, ModelsSource: ""}
	upstream := store.AppSettings{DefaultModel: "team/model-a", Models: []string{"team/model-a"}, ModelsSource: "upstream"}
	cases := []struct {
		name     string
		cfg      store.AppSettings
		override string
		usePi    bool
		want     string
	}{
		{"explicit placeholder over real default reaches Pi", managed, "gemini-4-carbon", true, "gemini-4-carbon"},
		{"legacy default placeholder unselected stays active model", legacy, "", true, ""},
		{"UI auto-sent legacy default placeholder stays active model", legacy, "gemini-4-carbon", true, ""},
		{"explicit default sentinel with legacy placeholder stays active model", legacy, "default", true, ""},
		{"real model passes through", managed, "qa/sample", true, "qa/sample"},
		{"direct mode keeps explicit placeholder", managed, "gemini-4-carbon", false, "gemini-4-carbon"},
		{"direct mode empty override falls back to placeholder", store.AppSettings{}, "", false, "gemini-4-carbon"},
		{"upstream maps configured model", upstream, "team/model-a", true, "tavern/team/model-a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveRequestedModel(tc.cfg, tc.override, tc.usePi); got != tc.want {
				t.Fatalf("resolveRequestedModel(%q) = %q, want %q", tc.override, got, tc.want)
			}
		})
	}
}

func setupPlaceholderEngine(t *testing.T, defaultModel string) (*store.Store, *Engine, string, *[]string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "placeholder.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{"name": "模型卡", "description": "测试用角色", "first_mes": "你好"},
	})
	if err := os.WriteFile(filepath.Join(tmp, "modelcard.json"), cardBytes, 0644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode: "pi_rpc", ModelsSource: "", ProviderType: "openai",
		BaseURL: "http://127.0.0.1:1/v1", APIKey: "fixture-only",
		DefaultModel: defaultModel, Models: []string{"qa/sample"}, UserName: "玩家", Temperature: 0.7,
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	sess, err := st.CreateSession(ctx, "s_placeholder_"+defaultModel, summaries[0].ID, "模型占位", "你好", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "测试", ""); err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	recorded := &[]string{}
	var mu sync.Mutex
	fake := pirpc.NewFakeRuntime()
	fake.RunTurnFn = func(turnCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
		mu.Lock()
		*recorded = append(*recorded, req.Model)
		mu.Unlock()
		return pirpc.TurnResult{FinalText: "模型响应", ActiveModel: "qa/sample"}, nil
	}
	eng := newLoopbackTestEngine(st)
	eng.SetRuntime(fake)
	return st, eng, sess.ID, recorded
}

func TestPiExplicitFactoryPlaceholderIsNotSilentlySentToActiveSample(t *testing.T) {
	ctx := context.Background()
	_, eng, sid, recorded := setupPlaceholderEngine(t, "qa/sample")
	if err := eng.RunTurn(ctx, sid, "gemini-4-carbon", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if _, err := eng.GenerateRaw(ctx, GenerateRawRequest{
		Model: "gemini-4-carbon", SystemPrompt: "sys", UserInput: "hi",
	}); err != nil {
		t.Fatalf("GenerateRaw: %v", err)
	}
	if len(*recorded) != 2 {
		t.Fatalf("expected 2 runtime calls, got %d (%v)", len(*recorded), *recorded)
	}
	for i, got := range *recorded {
		if got != "gemini-4-carbon" {
			t.Fatalf("call %d: explicit placeholder was rewritten to %q; Pi would silently use qa/sample", i, got)
		}
	}
}

func TestPiLegacyFactoryPlaceholderDefaultStillLetsPiUseActiveModel(t *testing.T) {
	ctx := context.Background()
	_, eng, sid, recorded := setupPlaceholderEngine(t, "gemini-4-carbon")
	// Unselected turn, UI auto-sent default value, and raw default must all keep
	// the legacy behaviour of letting the active Pi model serve the request.
	if err := eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn empty override: %v", err)
	}
	if err := eng.RunTurn(ctx, sid, "gemini-4-carbon", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn UI auto placeholder: %v", err)
	}
	if _, err := eng.GenerateRaw(ctx, GenerateRawRequest{
		Model: "gemini-4-carbon", SystemPrompt: "sys", UserInput: "hi",
	}); err != nil {
		t.Fatalf("GenerateRaw: %v", err)
	}
	if len(*recorded) != 3 {
		t.Fatalf("expected 3 runtime calls, got %d (%v)", len(*recorded), *recorded)
	}
	for i, got := range *recorded {
		if got != "" {
			t.Fatalf("call %d: legacy placeholder default should resolve to active model (\"\"), got %q", i, got)
		}
	}
}
