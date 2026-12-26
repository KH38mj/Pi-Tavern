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
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

func newWorldSpecWebUI(t *testing.T) (*store.Store, http.Handler, string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	cardsDir := filepath.Join(tmp, "cards")
	if err := os.MkdirAll(cardsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cardDoc := `{
		"spec":"chara_card_v3","spec_version":"3.0",
		"data":{
			"name":"钟表匠","first_mes":"开场。",
			"character_book":{"name":"设定","entries":[
				{"id":1,"comment":"[InitVar]","keys":["init"],"enabled":false,
				 "content":"@@initial_variables\nstat_data:\n  hp: 80\n  world:\n    minute: 5\n"}
			]},
			"extensions":{"pi_tavern_world":{
				"version":1,
				"bindings":[{"path":"stat_data.world.minute","source":"clock.minute"}]
			}}
		}
	}`
	if err := os.WriteFile(filepath.Join(cardsDir, "clock.json"), []byte(cardDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	summaries, _, err := card.ScanDirectory(ctx, cardsDir, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan: err=%v count=%d", err, len(summaries))
	}
	st, err := store.Open(filepath.Join(tmp, "webui_w5.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatal(err)
	}
	h := NewHandlerWithOptions(st, Options{DataDir: tmp})
	return st, h, summaries[0].ID
}

func worldSpecDecodeVars(t *testing.T, raw string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode vars %q: %v", raw, err)
	}
	return out
}

func TestWorldSpecDetailHydrationAndBranchResponsesProjectStatData(t *testing.T) {
	ctx := context.Background()
	st, h, cardID := newWorldSpecWebUI(t)

	sid := "s_webui_w5"
	if _, err := st.CreateSessionWithSwipes(ctx, sid, cardID, "钟表店", []string{"候选A", "候选B"}, 0, "{}"); err != nil {
		t.Fatal(err)
	}
	// Detail must hydrate [InitVar] without failing on world-owned paths, and project stat_data.
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/detail?id="+sid, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	var detail struct {
		Session store.Session `json:"session"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	stored, err := st.GetSession(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	storedVars := worldSpecDecodeVars(t, stored.VarsJSON)
	storedSD := storedVars["stat_data"].(map[string]any)
	if storedSD["hp"].(float64) != 80 {
		t.Fatalf("hydrated non-world InitVar field lost: %s", stored.VarsJSON)
	}
	if _, ok := storedSD["world"]; ok {
		t.Fatalf("world-owned InitVar path must not be persisted: %s", stored.VarsJSON)
	}
	viewVars := worldSpecDecodeVars(t, detail.Session.VarsJSON)
	viewSD := viewVars["stat_data"].(map[string]any)
	if viewSD["world"].(map[string]any)["minute"].(float64) != 0 {
		t.Fatalf("detail projection expected world.minute=0, got %s", detail.Session.VarsJSON)
	}

	// Advance world time and verify fork response projects stat_data and persists no world-owned fields.
	v0, err := st.WorldView(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyWorld(ctx, store.WorldWrite{
		Base:  v0.WorldAnchor,
		Actor: "desktop",
		Command: world.Command{
			OperationID: store.NewWorldOperation(sid),
			TriggerID:   "tr_advance",
			TurnID:      v0.TurnID,
			CandidateID: v0.CandidateID,
			Rule:        world.AdvanceClock,
			Amount:      30,
		},
	}); err != nil {
		t.Fatal(err)
	}

	forkReq := httptest.NewRequest(http.MethodPost, "/api/sessions/fork", bytes.NewBufferString(`{"sessionId":"`+sid+`"}`))
	recFork := httptest.NewRecorder()
	h.ServeHTTP(recFork, forkReq)
	if recFork.Code != http.StatusOK {
		t.Fatalf("fork status=%d body=%s", recFork.Code, recFork.Body.String())
	}
	var forkResp struct {
		Session store.Session `json:"session"`
	}
	if err := json.Unmarshal(recFork.Body.Bytes(), &forkResp); err != nil {
		t.Fatal(err)
	}
	forkView := worldSpecDecodeVars(t, forkResp.Session.VarsJSON)
	forkSD := forkView["stat_data"].(map[string]any)
	if forkSD["world"].(map[string]any)["minute"].(float64) != 30 {
		t.Fatalf("fork response must project world.minute=30, got %s", forkResp.Session.VarsJSON)
	}
	forkStored, err := st.GetSession(ctx, forkResp.Session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains([]byte(forkStored.VarsJSON), []byte(`"world"`)) {
		t.Fatalf("fork persisted world-owned field: %s", forkStored.VarsJSON)
	}

	// Swipe response must also project the active candidate's stat_data.
	turns, err := st.ListTurns(ctx, sid)
	if err != nil || len(turns) == 0 {
		t.Fatalf("turns: %v", err)
	}
	swipeReq := httptest.NewRequest(http.MethodPost, "/api/turns/swipe", bytes.NewBufferString(`{"id":`+strconv.FormatInt(turns[0].ID, 10)+`,"index":1}`))
	recSwipe := httptest.NewRecorder()
	h.ServeHTTP(recSwipe, swipeReq)
	if recSwipe.Code != http.StatusOK {
		t.Fatalf("swipe status=%d body=%s", recSwipe.Code, recSwipe.Body.String())
	}
	var swipeResp struct {
		Session store.Session `json:"session"`
	}
	if err := json.Unmarshal(recSwipe.Body.Bytes(), &swipeResp); err != nil {
		t.Fatal(err)
	}
	swipeVars := worldSpecDecodeVars(t, swipeResp.Session.VarsJSON)
	if _, ok := swipeVars["stat_data"].(map[string]any)["world"]; !ok {
		t.Fatalf("swipe response must include projected world fields, got %s", swipeResp.Session.VarsJSON)
	}
}
