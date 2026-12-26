package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

type geminiFixtureUpstream struct {
	mu     sync.Mutex
	bodies []map[string]any
	paths  []string
}

func (u *geminiFixtureUpstream) snapshot() ([]map[string]any, []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]map[string]any(nil), u.bodies...), append([]string(nil), u.paths...)
}

func writeGeminiFixtureSSE(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	chunk := map[string]any{
		"candidates": []any{map[string]any{
			"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": text}}},
			"finishReason": "STOP",
		}},
		"usageMetadata": map[string]any{"promptTokenCount": 12, "candidatesTokenCount": 3, "totalTokenCount": 15},
		"modelVersion":  "gemini-qa",
	}
	raw, _ := json.Marshal(chunk)
	fmt.Fprintf(w, "data: %s\n\n", raw)
	flusher.Flush()
}

func TestBundledPiGeminiPresetSamplingPayload(t *testing.T) {
	if strings.TrimSpace(os.Getenv(pirpc.EnvPiRuntimeDir)) == "" {
		t.Skip("PI_TAVERN_PI_RUNTIME not set")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "gemini_payload.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{"name": "双子卡", "description": "稳定角色设定", "first_mes": "你好"},
	})
	if err := os.WriteFile(filepath.Join(tmp, "gemini_card.json"), cardBytes, 0o644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}

	preset := &card.ParsedPreset{
		Name:        "双子采样预设",
		Temperature: 0.35,
		Entries: []card.PresetEntry{
			{Identifier: "pre1", Role: "system", Position: "pre", Enabled: true, Content: "GEMINI_PRE_SYSTEM"},
		},
		Sampling: card.PresetSampling{
			TopP: f64(0.82), TopK: iptr(40), MinP: f64(0.05), MaxTokens: iptr(231),
			FrequencyPenalty: f64(0.15), PresencePenalty: f64(0.25), RepetitionPenalty: f64(1.1),
			Stop: []string{"<END_A>", "STOP_A"}, Seed: i64(4242),
		},
	}
	if _, err := st.UpsertParsedPreset(ctx, preset); err != nil {
		t.Fatalf("UpsertParsedPreset: %v", err)
	}

	up := &geminiFixtureUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		up.mu.Lock()
		up.bodies = append(up.bodies, body)
		up.paths = append(up.paths, r.URL.RequestURI())
		up.mu.Unlock()
		writeGeminiFixtureSSE(w, "双子结算完成")
	}))
	defer srv.Close()

	settings := store.AppSettings{
		RuntimeMode: "direct", ProviderType: "gemini", BaseURL: srv.URL + "/v1beta", APIKey: "fixture-key",
		DefaultModel: "gemini-qa", ThinkingLevel: "high", UserName: "玩家", Temperature: 0.7, ActivePresetName: preset.Name,
	}
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings direct: %v", err)
	}
	eng := newLoopbackTestEngine(st)
	makeSession := func(id string) *store.Session {
		s, err := st.CreateSession(ctx, id, summaries[0].ID, "双子载荷对照", "你好", `{}`)
		if err != nil {
			t.Fatalf("CreateSession %s: %v", id, err)
		}
		if _, err := st.AppendTurn(ctx, s.ID, "user", "请开始双子结算", "{}"); err != nil {
			t.Fatalf("AppendTurn %s: %v", id, err)
		}
		return s
	}

	directSess := makeSession("s_gemini_direct")
	if err := eng.RunTurn(ctx, directSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("direct RunTurn: %v", err)
	}

	piClientDir := filepath.Join(tmp, "pirpc-data")
	agentDir := filepath.Join(piClientDir, "pi")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatalf("mkdir agentDir: %v", err)
	}
	// Deliberately no samplingParams: Gemini sampling must come from tavern preset/settings.
	models := map[string]any{
		"providers": map[string]any{
			"qa": map[string]any{
				"baseUrl": srv.URL + "/v1beta",
				"api":     "google-generative-ai",
				"apiKey":  "fixture-key",
				"models":  []map[string]any{{"id": "gemini-qa", "name": "Gemini QA", "input": []string{"text"}}},
			},
		},
	}
	modelsRaw, _ := json.Marshal(models)
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), modelsRaw, 0o644); err != nil {
		t.Fatalf("write models.json: %v", err)
	}
	settings.RuntimeMode = "pi_rpc"
	settings.DefaultModel = "qa/gemini-qa"
	if _, err := st.SaveSettings(ctx, settings); err != nil {
		t.Fatalf("SaveSettings pi: %v", err)
	}
	cli, err := pirpc.NewClient(piClientDir)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer cli.Close()
	eng.SetPiClient(cli)
	piCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	piSess := makeSession("s_gemini_pi")
	if err := eng.RunTurn(piCtx, piSess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("pi gemini RunTurn: %v", err)
	}

	bodies, paths := up.snapshot()
	if len(bodies) != 2 {
		t.Fatalf("expected direct + pi requests, got %d paths=%v", len(bodies), paths)
	}
	for i, label := range []string{"direct", "pi"} {
		body := bodies[i]
		gen, ok := body["generationConfig"].(map[string]any)
		if !ok {
			t.Fatalf("%s missing HTTP generationConfig shape: body=%v", label, body)
		}
		checkNum := func(key string, want float64) {
			t.Helper()
			got, ok := gen[key].(float64)
			if !ok || got != want {
				t.Fatalf("%s generationConfig.%s=%v want %v (gen=%v)", label, key, gen[key], want, gen)
			}
		}
		if thinking, _ := gen["thinkingConfig"].(map[string]any); thinking["thinkingLevel"] != "HIGH" || body["reasoning_effort"] != nil {
			t.Errorf("%s missing or misplaced thinking level: %v", label, thinking)
		}
		checkNum("temperature", 0.35)
		checkNum("topP", 0.82)
		checkNum("topK", 40)
		checkNum("maxOutputTokens", 231)
		checkNum("frequencyPenalty", 0.15)
		checkNum("presencePenalty", 0.25)
		checkNum("seed", 4242)
		stop, _ := gen["stopSequences"].([]any)
		if len(stop) != 2 || stop[0] != "<END_A>" || stop[1] != "STOP_A" {
			t.Fatalf("%s generationConfig.stopSequences=%v", label, gen["stopSequences"])
		}
		for _, forbidden := range []string{"temperature", "top_p", "top_k", "max_tokens", "frequency_penalty", "presence_penalty", "stop", "seed"} {
			if _, leaked := body[forbidden]; leaked {
				t.Fatalf("%s leaked Chat Completions field %q at top level: body=%v", label, forbidden, body)
			}
		}
	}
	if paths[0] == paths[1] {
		t.Logf("direct path=%s pi path=%s", paths[0], paths[1])
	}
}
