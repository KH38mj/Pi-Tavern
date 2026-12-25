package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestReviewFirstUseGETDoesNotProvisionAndManagedUpdates(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.SaveSettings(context.Background(), store.AppSettings{RuntimeMode: "direct"}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: tmp}))
	defer srv.Close()
	modelsPath := filepath.Join(tmp, "pi", "models.json")

	res, err := http.Get(srv.URL + "/api/pi/models")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if _, err := os.Stat(modelsPath); !os.IsNotExist(err) {
		t.Fatalf("first-use GET must not create isolated models.json, stat err=%v", err)
	}

	post := func(baseURL, key, model string) map[string]any {
		body, _ := json.Marshal(store.AppSettings{
			RuntimeMode: "pi_rpc", ProviderType: "openai", BaseURL: baseURL,
			APIKey: key, DefaultModel: model, Models: []string{model},
		})
		r, err := http.Post(srv.URL+"/api/settings", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(r.Body).Decode(&out)
		return out
	}
	first := post("https://one.example/v1", "sk-one", "one/m1")
	if first["piModelsConfig"] != "managed" || first["piModelsUpdated"] != true {
		t.Fatalf("first save should create managed config: %v", first)
	}
	raw, _ := os.ReadFile(modelsPath)
	if !strings.Contains(string(raw), "one.example") || !strings.Contains(string(raw), "sk-one") {
		t.Fatalf("managed config missing first endpoint: %s", raw)
	}

	second := post("https://two.example/v1", "sk-two", "two/m2")
	if second["piModelsConfig"] != "managed" || second["piModelsUpdated"] != true {
		t.Fatalf("endpoint change should update managed config: %v", second)
	}
	raw, _ = os.ReadFile(modelsPath)
	if !strings.Contains(string(raw), "two.example") || !strings.Contains(string(raw), "sk-two") || strings.Contains(string(raw), "one.example") || strings.Contains(string(raw), "sk-one") {
		t.Fatalf("managed config did not replace old endpoint/key: %s", raw)
	}

	// Changing the endpoint without re-entering a key must never carry sk-two to the new host.
	blankKey := post("https://three.example/v1", "", "three/m3")
	if blankKey["piModelsConfig"] != "managed" || blankKey["piModelsUpdated"] != true {
		t.Fatalf("endpoint-only change should update managed config: %v", blankKey)
	}
	raw, _ = os.ReadFile(modelsPath)
	if !strings.Contains(string(raw), "three.example") || strings.Contains(string(raw), "sk-two") || strings.Contains(string(raw), "two.example") {
		t.Fatalf("old key/endpoint leaked to new endpoint: %s", raw)
	}
	gotSettings, err := st.GetSettings(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if gotSettings.APIKey != "" {
		t.Fatalf("old API key should be cleared when endpoint changes, got %q", gotSettings.APIKey)
	}

	manual := `{"providers":{"hand":{"baseUrl":"https://manual.example/v1","api":"openai-completions","apiKey":"sk-manual","models":[]}}}`
	if err := os.WriteFile(modelsPath, []byte(manual), 0o600); err != nil {
		t.Fatal(err)
	}
	third := post("https://three.example/v1", "sk-three", "three/m3")
	if third["piModelsConfig"] != "manual" || third["piModelsUpdated"] != false || third["piModelsNotice"] == "" {
		t.Fatalf("manual config must be preserved with notice: %v", third)
	}
	raw, _ = os.ReadFile(modelsPath)
	if string(raw) != manual {
		t.Fatalf("manual config overwritten: %s", raw)
	}
}

func TestReviewMemorySessionIsolationAndDeletePermission(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "mem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	cardID := "card_mem_perm"
	if _, err := st.SaveSettings(ctx, store.AppSettings{RuntimeMode: "direct"}); err != nil {
		t.Fatal(err)
	}
	sessA, err := st.CreateSession(ctx, "sess_mem_a", cardID, "A", "", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	sessB, err := st.CreateSession(ctx, "sess_mem_b", cardID, "B", "", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	turnA, _ := st.AppendTurn(ctx, sessA.ID, "assistant", "a", "")
	memA, err := st.AddMemoryWithMeta(ctx, cardID, "fact", "only-in-A", sessA.ID, turnA.ID, 50, 0.8)
	if err != nil {
		t.Fatal(err)
	}
	shared, err := st.AddMemoryWithMeta(ctx, cardID, "fact", "shared-card-fact", "legacy", 0, 50, 0.8)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: tmp}))
	defer srv.Close()

	getMemories := func(sessionID string) map[string]any {
		r, err := http.Get(srv.URL + "/api/memories?sessionId=" + sessionID)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	contentSet := func(out map[string]any) map[string]bool {
		res := map[string]bool{}
		items, _ := out["memories"].([]any)
		for _, it := range items {
			if m, ok := it.(map[string]any); ok {
				if c, ok := m["content"].(string); ok {
					res[c] = true
				}
			}
		}
		return res
	}
	setA := contentSet(getMemories(sessA.ID))
	setB := contentSet(getMemories(sessB.ID))
	if !setA["only-in-A"] || !setA["shared-card-fact"] {
		t.Fatalf("session A should see own floor and shared fact: %v", setA)
	}
	if setB["only-in-A"] || !setB["shared-card-fact"] {
		t.Fatalf("session B leaked A memory or missed shared fact: %v", setB)
	}
	// Session B cannot delete A's floor-owned memory through the UI API.
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/memories?sessionId="+sessB.ID+"&id="+strconv.FormatInt(memA.ID, 10), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var del map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&del)
	if del["deleted"] != false {
		t.Fatalf("cross-session delete must be refused: %v", del)
	}
	stillA, err := st.SearchMemoriesVisible(ctx, cardID, sessA.ID, "", 20)
	if err != nil {
		t.Fatal(err)
	}
	foundA := false
	for _, m := range stillA {
		if m.ID == memA.ID {
			foundA = true
		}
	}
	if !foundA {
		t.Fatalf("cross-session delete removed A's memory: %+v", stillA)
	}
	// Session B can delete the explicitly shared card-level fact.
	req, _ = http.NewRequest(http.MethodDelete, srv.URL+"/api/memories?sessionId="+sessB.ID+"&id="+strconv.FormatInt(shared.ID, 10), nil)
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var del2 map[string]any
	_ = json.NewDecoder(resp2.Body).Decode(&del2)
	if del2["deleted"] != true {
		t.Fatalf("shared fact deletion should succeed: %v", del2)
	}
}

func TestReviewFetchModelsCredentialScopeAndNoPersist(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "fetch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode: "pi_rpc", ProviderType: "openai", BaseURL: "https://a.example/v1",
		APIKey: "SYNTHETIC-MARKER-A", DefaultModel: "model-a", Models: []string{"model-a"},
	}); err != nil {
		t.Fatal(err)
	}
	var bAuth, aAuth, geminiKey string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a/v1/models":
			aAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"model-a"}]}`)
		case "/b/v1/models":
			bAuth = r.Header.Get("Authorization")
			if bAuth == "Bearer SYNTHETIC-MARKER-A" {
				t.Errorf("B endpoint received A credential: %q", bAuth)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"model-b"}]}`)
		case "/b/v1beta/models":
			geminiKey = r.Header.Get("x-goog-api-key")
			if geminiKey == "SYNTHETIC-MARKER-A" {
				t.Errorf("gemini protocol on B received A credential: %q", geminiKey)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"models":[{"name":"models/gemini-b"}]}`)
		case "/fail/v1/models":
			http.Error(w, "synthetic upstream down", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	// Replace saved endpoint with the local server while preserving strict scope checks.
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode: "pi_rpc", ProviderType: "openai", BaseURL: upstream.URL + "/a/v1",
		APIKey: "SYNTHETIC-MARKER-A", DefaultModel: "model-a", Models: []string{"model-a"},
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: tmp, AllowLoopbackUpstream: true}))
	defer srv.Close()
	postModels := func(baseURL, key, provider string) (int, map[string]any) {
		body, _ := json.Marshal(store.AppSettings{
			RuntimeMode: "pi_rpc", ProviderType: provider, BaseURL: baseURL, APIKey: key,
			DefaultModel: "model-a", Models: []string{"model-a"},
		})
		r, err := http.Post(srv.URL+"/api/settings/models", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(r.Body).Decode(&out)
		return r.StatusCode, out
	}
	modelsOf := func(out map[string]any) []string {
		var res []string
		arr, _ := out["models"].([]any)
		for _, x := range arr {
			if s, ok := x.(string); ok {
				res = append(res, s)
			}
		}
		return res
	}
	// 1) Pulling from a new endpoint with a blank key must not reuse stored A key.
	status, out := postModels(upstream.URL+"/b/v1", "", "openai")
	if status != 200 || strings.Join(modelsOf(out), ",") != "model-b" {
		t.Fatalf("B pull failed or returned wrong list: status=%d out=%v", status, out)
	}
	if strings.Contains(bAuth, "SYNTHETIC-MARKER-A") || bAuth != "" {
		t.Fatalf("B received stale credential %q", bAuth)
	}
	// Must not persist probed list/default into the saved settings.
	saved, err := st.GetSettings(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if saved.BaseURL != upstream.URL+"/a/v1" || saved.DefaultModel != "model-a" || len(saved.Models) != 1 || saved.Models[0] != "model-a" || saved.APIKey != "SYNTHETIC-MARKER-A" {
		t.Fatalf("pull polluted persisted settings: %+v", saved)
	}
	// 2) Same endpoint + same protocol may reuse stored credential when key is blank.
	status, out = postModels(upstream.URL+"/a/v1", "", "openai")
	if status != 200 || strings.Join(modelsOf(out), ",") != "model-a" {
		t.Fatalf("A pull failed: status=%d out=%v", status, out)
	}
	if aAuth != "Bearer SYNTHETIC-MARKER-A" {
		t.Fatalf("same-endpoint pull should reuse A key, got %q", aAuth)
	}
	// 3) Same host but different protocol must not carry stored credential.
	status, out = postModels(upstream.URL+"/b", "", "gemini")
	if status != 200 || strings.Join(modelsOf(out), ",") != "gemini-b" {
		t.Fatalf("gemini pull failed: status=%d out=%v", status, out)
	}
	if strings.Contains(geminiKey, "SYNTHETIC-MARKER-A") || geminiKey != "" {
		t.Fatalf("gemini protocol received stale credential %q", geminiKey)
	}
	// 4) Failed pull returns explicit error and does not mutate saved model config.
	status, out = postModels(upstream.URL+"/fail/v1", "", "openai")
	if status == 200 || out["error"] == nil || out["error"] == "" {
		t.Fatalf("failed pull should return explicit error: status=%d out=%v", status, out)
	}
	saved2, _ := st.GetSettings(ctx, true)
	if saved2.DefaultModel != "model-a" || len(saved2.Models) != 1 || saved2.Models[0] != "model-a" {
		t.Fatalf("failed pull polluted saved models: %+v", saved2)
	}
}

func TestReviewManagedPiModelsSyncScopeAndManualBoundary(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "managed-pi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: tmp}))
	defer srv.Close()
	save := func(cfg store.AppSettings) map[string]any {
		cfg.RuntimeMode = "pi_rpc"
		body, _ := json.Marshal(cfg)
		res, err := http.Post(srv.URL+"/api/settings", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		if res.StatusCode != 200 {
			t.Fatalf("save status=%d out=%v", res.StatusCode, out)
		}
		return out
	}
	modelsPath := filepath.Join(tmp, "pi", "models.json")
	read := func() string {
		raw, err := os.ReadFile(modelsPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	save(store.AppSettings{ProviderType: "openai", BaseURL: "https://a.example/v1", APIKey: "SYNTH-A", DefaultModel: "model-a", Models: []string{"model-a"}})
	if got := read(); !strings.Contains(got, "SYNTH-A") || !strings.Contains(got, "https://a.example/v1") || !strings.Contains(got, "model-a") {
		t.Fatalf("A managed config missing A key/model: %s", got)
	}
	// Switching address with blank key (frontend cleared stale input) must not carry A key.
	out := save(store.AppSettings{ProviderType: "openai", BaseURL: "https://b.example/v1", APIKey: "", DefaultModel: "model-b", Models: []string{"model-b"}})
	if strings.Contains(read(), "SYNTH-A") || !strings.Contains(read(), "https://b.example/v1") || !strings.Contains(read(), "model-b") {
		t.Fatalf("B managed config leaked A key or missed B endpoint: %s out=%v", read(), out)
	}
	// Refilling B key updates managed config; restart will see new fingerprint.
	save(store.AppSettings{ProviderType: "openai", BaseURL: "https://b.example/v1", APIKey: "SYNTH-B", DefaultModel: "model-b", Models: []string{"model-b"}})
	if got := read(); !strings.Contains(got, "SYNTH-B") || strings.Contains(got, "SYNTH-A") {
		t.Fatalf("B refill key not synced cleanly: %s", got)
	}
	// Hand-authored file must remain untouched.
	manual := `{"providers":{"manual":{"baseUrl":"https://manual.example/v1","apiKey":"MANUAL-KEY","models":[{"id":"manual-model"}]}}}`
	if err := os.WriteFile(modelsPath, []byte(manual), 0600); err != nil {
		t.Fatal(err)
	}
	out = save(store.AppSettings{ProviderType: "openai", BaseURL: "https://c.example/v1", APIKey: "SYNTH-C", DefaultModel: "model-c", Models: []string{"model-c"}})
	if read() != manual {
		t.Fatalf("manual models.json was overwritten: %s", read())
	}
	if out["piModelsConfig"] != "manual" || out["piModelsNotice"] == "" {
		t.Fatalf("expected manual notice boundary: %v", out)
	}
}

func TestReviewManagedPiOpaqueModelNamespace(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "opaque-models.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: tmp}))
	defer srv.Close()
	postSettings := func(cfg map[string]any) map[string]any {
		body, _ := json.Marshal(cfg)
		res, err := http.Post(srv.URL+"/api/settings", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		if res.StatusCode != 200 {
			t.Fatalf("save status=%d out=%v", res.StatusCode, out)
		}
		return out
	}
	modelsPath := filepath.Join(tmp, "pi", "models.json")
	type providerDoc struct {
		BaseURL string `json:"baseUrl"`
		APIKey  string `json:"apiKey"`
		Models  []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	readProviders := func() map[string]providerDoc {
		raw, err := os.ReadFile(modelsPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Providers map[string]providerDoc `json:"providers"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		return doc.Providers
	}

	postSettings(map[string]any{
		"runtimeMode": "pi_rpc", "providerType": "openai", "baseUrl": "https://ns.example/v1",
		"apiKey": "SYNTH-NS", "defaultModel": "team-qa/model-a",
		"models": []string{"team-qa/model-a", "other/ns/model-b"}, "modelsSource": "upstream",
	})
	providers := readProviders()
	if len(providers) != 1 || providers["tavern"].APIKey != "SYNTH-NS" {
		t.Fatalf("opaque models must stay under managed tavern provider: %+v", providers)
	}
	ids := make([]string, 0, len(providers["tavern"].Models))
	for _, m := range providers["tavern"].Models {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, ",") != "team-qa/model-a,other/ns/model-b" {
		t.Fatalf("opaque model IDs changed: %v", ids)
	}
	if _, split := providers["team-qa"]; split {
		t.Fatalf("opaque namespace was split into a separate provider: %+v", providers)
	}
	saved, err := st.GetSettings(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if saved.ModelsSource != "upstream" || saved.DefaultModel != "team-qa/model-a" {
		t.Fatalf("opaque source not persisted: %+v", saved)
	}
	postSettings(map[string]any{
		"runtimeMode": "pi_rpc", "providerType": "openai", "baseUrl": "https://ns.example/v1",
		"apiKey": "SYNTH-NS", "defaultModel": "other/ns/model-b",
		"models": []string{"team-qa/model-a", "other/ns/model-b"}, "modelsSource": "upstream",
	})
	providers = readProviders()
	if _, split := providers["other"]; split {
		t.Fatalf("multi-namespace opaque ID was split on re-save: %+v", providers)
	}
	gotIDs := map[string]bool{}
	for _, m := range providers["tavern"].Models {
		gotIDs[m.ID] = true
	}
	if len(providers["tavern"].Models) != 2 || !gotIDs["team-qa/model-a"] || !gotIDs["other/ns/model-b"] {
		t.Fatalf("opaque IDs after re-save: %+v", providers)
	}

	postSettings(map[string]any{
		"runtimeMode": "pi_rpc", "providerType": "openai", "baseUrl": "https://legacy.example/v1",
		"apiKey": "SYNTH-LEGACY", "defaultModel": "qa/sample", "models": []string{"qa/sample"},
	})
	legacy := readProviders()
	if len(legacy["qa"].Models) != 1 || legacy["qa"].Models[0].ID != "sample" {
		t.Fatalf("legacy explicit provider/model format broke: %+v", legacy)
	}
}
