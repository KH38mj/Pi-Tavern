package webui

import (
	"bytes"
	"context"
	"encoding/json"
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
