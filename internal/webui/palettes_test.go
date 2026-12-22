package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

const paletteHarborJSON = `{"apiVersion":1,"id":"harbor","name":"港湾","version":"1.0.0","resources":{"dark":"#81C4EA","light":"#225785"}}`
const paletteHarbor2JSON = `{"apiVersion":1,"id":"harbor2","name":"港口 A-1","version":"1.2.3","resources":{"dark":"#81C4EA","light":"#225785"}}`

type paletteAPIRequest struct {
	method string
	body   string
	origin string
	site   string
}

func doPaletteRequest(t *testing.T, handler http.Handler, req paletteAPIRequest, wantCode int) string {
	t.Helper()
	r := httptest.NewRequest(req.method, "/api/settings/palettes", strings.NewReader(req.body))
	r.Header.Set("Content-Type", "application/json")
	if req.origin != "" {
		r.Header.Set("Origin", req.origin)
	}
	if req.site != "" {
		r.Header.Set("Sec-Fetch-Site", req.site)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != wantCode {
		t.Fatalf("%s want %d got %d: %s", req.method, wantCode, w.Code, w.Body.String())
	}
	return strings.TrimSpace(w.Body.String())
}

func decodePaletteState(t *testing.T, raw string) store.PaletteState {
	t.Helper()
	var state store.PaletteState
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		t.Fatalf("state json: %v: %s", err, raw)
	}
	return state
}

func TestPaletteSettingsLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "palettes.db")
	open := func() *store.Store {
		st, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	st := open()
	handler := NewHandlerWithOptions(st, Options{})
	req := func(method, body string, wantCode int) string {
		t.Helper()
		return doPaletteRequest(t, handler, paletteAPIRequest{method: method, body: body}, wantCode)
	}

	if got := req("GET", "", 200); got != `{"revision":0,"active":"","packs":[]}` {
		t.Fatalf("default state: %s", got)
	}

	// Preview validates without writing or requiring revision.
	preview := req("POST", `{"action":"preview","pack":`+paletteHarborJSON+`}`, 200)
	var previewResp struct {
		Pack store.Palette `json:"pack"`
	}
	if err := json.Unmarshal([]byte(preview), &previewResp); err != nil || previewResp.Pack.ID != "harbor" ||
		previewResp.Pack.Name != "港湾" || previewResp.Pack.Resources.Dark != "#81C4EA" || previewResp.Pack.APIVersion != 1 {
		t.Fatalf("preview response: %s err=%v", preview, err)
	}
	if got := req("GET", "", 200); got != `{"revision":0,"active":"","packs":[]}` {
		t.Fatalf("preview mutated state: %s", got)
	}

	// Strict envelope and pack rejections must not leak raw input.
	marker := `LEAKMARKER<script>C:\Users\secret`
	maliciousPack := `{"apiVersion":1,"id":"harbor","name":"` + marker + `","version":"1.0.0","resources":{"dark":"#81C4EA","light":"#225785"}}`
	oversized := `{"action":"preview","pack":` + paletteHarborJSON + `}` + strings.Repeat(" ", 8192)
	paddedPack := strings.Replace(paletteHarborJSON, "{", "{"+strings.Repeat(" ", 4096), 1)
	invalidBodies := []string{
		`{"action":"preview","pack":` + paddedPack + `}`,
		`{"action":"install","revision":0,"pack":` + paddedPack + `}`,
		``,
		`null`,
		`[]`,
		`{}`,
		`{"action":"unknown"}`,
		`{"action":"preview"}`,
		`{"action":"preview","pack":null}`,
		`{"action":"preview","pack":[]}`,
		`{"action":"preview","pack":"` + paletteHarborJSON + `"}`,
		`{"action":"preview","pack":` + paletteHarborJSON + `,"extra":1}`,
		`{"action":"preview","action":"preview","pack":` + paletteHarborJSON + `}`,
		`{"action":"Preview","pack":` + paletteHarborJSON + `}`,
		`{"action":"preview","pack":` + paletteHarborJSON + `}{}`,
		`{"action":"preview","pack":` + maliciousPack + `}`,
		`{"action":"preview","pack":{"apiVersion":1,"apiVersion":1,"id":"harbor","name":"港湾","version":"1.0.0","resources":{"dark":"#81C4EA","light":"#225785"}}}`,
		`{"action":"preview","pack":{"apiVersion":1,"id":"harbor","name":"港湾","version":"1.0.0","resources":{"dark":"#81C4EA","light":"#225785"},"pad":"` + strings.Repeat("x", 4100) + `"}}`,
		`{"action":"install","revision":"0","pack":` + paletteHarborJSON + `}`,
		`{"action":"install","revision":-1,"pack":` + paletteHarborJSON + `}`,
		`{"action":"install","revision":0.0,"pack":` + paletteHarborJSON + `}`,
		`{"action":"install","revision":null,"pack":` + paletteHarborJSON + `}`,
		`{"action":"install","revision":0,"pack":` + paletteHarborJSON + `,"extra":true}`,
		`{"action":"select","revision":0,"id":null}`,
		`{"action":"select","revision":0,"ID":""}`,
		`{"action":"remove","revision":0,"id":""}`,
	}
	for _, body := range invalidBodies {
		got := req("POST", body, 400)
		if strings.Contains(got, "LEAKMARKER") || strings.Contains(got, "<script>") || strings.Contains(got, `C:\Users`) {
			t.Fatalf("error leaked input: %s", got)
		}
		if strings.Contains(got, "#81C4EA") && body != `` {
			t.Fatalf("error echoed pack content: %s", got)
		}
	}
	got := req("POST", oversized, 400)
	if strings.Contains(got, "LEAKMARKER") {
		t.Fatalf("oversized error leaked input: %s", got)
	}
	// Also reject over 8192 bytes exactly, and a raw invalid UTF-8 byte sequence.
	if got := req("POST", strings.Repeat("x", 8193), 400); strings.Contains(got, "LEAKMARKER") {
		t.Fatalf("oversized error leaked input: %s", got)
	}

	// Install does not auto-activate; duplicate id and stale revision are conflicts.
	state := decodePaletteState(t, req("POST", `{"action":"install","revision":0,"pack":`+paletteHarborJSON+`}`, 200))
	if state.Revision != 1 || state.Active != "" || len(state.Packs) != 1 || state.Packs[0].ID != "harbor" {
		t.Fatalf("install state: %+v", state)
	}
	if got := req("POST", `{"action":"install","revision":1,"pack":`+paletteHarborJSON+`}`, 409); strings.Contains(got, "harbor") {
		t.Fatalf("duplicate error leaked id: %s", got)
	}
	if got := req("GET", "", 200); decodePaletteState(t, got).Revision != 1 || len(decodePaletteState(t, got).Packs) != 1 {
		t.Fatalf("duplicate install mutated state: %s", got)
	}
	state = decodePaletteState(t, req("POST", `{"action":"install","revision":1,"pack":`+paletteHarbor2JSON+`}`, 200))
	if state.Revision != 2 || state.Active != "" || len(state.Packs) != 2 || state.Packs[1].ID != "harbor2" {
		t.Fatalf("second install state: %+v", state)
	}
	if got := req("POST", `{"action":"install","revision":1,"pack":`+`{"apiVersion":1,"id":"third","name":"港湾","version":"1.0.0","resources":{"dark":"#81C4EA","light":"#225785"}}`+`}`, 409); !strings.Contains(got, "revision") {
		t.Fatalf("stale error: %s", got)
	}

	// Select, reset to default, unknown id, and remove active.
	state = decodePaletteState(t, req("POST", `{"action":"select","revision":2,"id":"harbor"}`, 200))
	if state.Revision != 3 || state.Active != "harbor" {
		t.Fatalf("select state: %+v", state)
	}
	state = decodePaletteState(t, req("POST", `{"action":"select","revision":3,"id":""}`, 200))
	if state.Revision != 4 || state.Active != "" {
		t.Fatalf("reset active state: %+v", state)
	}
	req("POST", `{"action":"select","revision":4,"id":"harbor"}`, 200)
	if got := req("POST", `{"action":"select","revision":5,"id":"ghost"}`, 404); strings.Contains(got, "ghost") {
		t.Fatalf("unknown id error leaked id: %s", got)
	}
	state = decodePaletteState(t, req("GET", "", 200))
	if state.Revision != 5 || state.Active != "harbor" {
		t.Fatalf("404 mutated state: %+v", state)
	}
	state = decodePaletteState(t, req("POST", `{"action":"remove","revision":5,"id":"harbor"}`, 200))
	if state.Revision != 6 || state.Active != "" || len(state.Packs) != 1 || state.Packs[0].ID != "harbor2" {
		t.Fatalf("remove active state: %+v", state)
	}
	req("POST", `{"action":"remove","revision":6,"id":"ghost"}`, 404)

	// Restart persistence.
	st.Close()
	st = open()
	handler = NewHandlerWithOptions(st, Options{})
	defer st.Close()
	state = decodePaletteState(t, req("GET", "", 200))
	if state.Revision != 6 || state.Active != "" || len(state.Packs) != 1 || state.Packs[0].Name != "港口 A-1" || state.Packs[0].Version != "1.2.3" {
		t.Fatalf("reopened state: %+v", state)
	}
	state = decodePaletteState(t, req("POST", `{"action":"remove","revision":6,"id":"harbor2"}`, 200))
	if state.Revision != 7 || state.Active != "" || len(state.Packs) != 0 {
		t.Fatalf("final remove state: %+v", state)
	}
	if raw := req("GET", "", 200); !strings.Contains(raw, `"packs":[]`) {
		t.Fatalf("empty packs encoding: %s", raw)
	}
}

func TestPaletteSettingsLimitAndConcurrency(t *testing.T) {
	path := filepath.Join(t.TempDir(), "palettes.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	handler := NewHandlerWithOptions(st, Options{})
	ctx := context.Background()
	rev := int64(0)
	for i := 0; i < 12; i++ {
		id := "pack-" + string(rune('a'+i))
		p, err := store.ParsePalette([]byte(strings.Replace(paletteHarborJSON, `"harbor"`, `"`+id+`"`, 1)))
		if err != nil {
			t.Fatal(err)
		}
		state, err := st.InstallPalette(ctx, rev, p)
		if err != nil {
			t.Fatal(err)
		}
		rev = state.Revision
	}
	thirteenth := strings.Replace(paletteHarborJSON, `"harbor"`, `"pack-m"`, 1)
	conflict := doPaletteRequest(t, handler, paletteAPIRequest{method: "POST", body: `{"action":"install","revision":12,"pack":` + thirteenth + `}`}, 400)
	if !strings.Contains(conflict, "limit") || strings.Contains(conflict, "pack-m") {
		t.Fatalf("limit error: %s", conflict)
	}

	// Concurrent CAS at the same revision: exactly one winner.
	const workers = 10
	codes := make(chan int, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		go func() {
			<-start
			r := httptest.NewRequest("POST", "/api/settings/palettes", strings.NewReader(`{"action":"select","revision":12,"id":"pack-a"}`))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			codes <- w.Code
		}()
	}
	close(start)
	ok, conflicts := 0, 0
	for i := 0; i < workers; i++ {
		switch <-codes {
		case 200:
			ok++
		case 409:
			conflicts++
		default:
			t.Fatalf("unexpected concurrent status: %d", <-codes)
		}
	}
	if ok != 1 || conflicts != workers-1 {
		t.Fatalf("concurrent ok=%d conflicts=%d", ok, conflicts)
	}
	state, err := st.Palettes(ctx)
	if err != nil || state.Revision != 13 || state.Active != "pack-a" {
		t.Fatalf("after concurrent state=%+v err=%v", state, err)
	}
}

func TestPaletteSettingsRejectsCrossOrigin(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "palettes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	handler := NewHandlerWithOptions(st, Options{})
	body := `{"action":"install","revision":0,"pack":` + paletteHarborJSON + `}`
	for _, req := range []paletteAPIRequest{
		{method: "POST", body: body, origin: "null"},
		{method: "POST", body: body, origin: "http://evil.example"},
		{method: "POST", body: body, site: "cross-site"},
		{method: "POST", body: body, site: "same-site"},
		{method: "GET", origin: "null"},
	} {
		doPaletteRequest(t, handler, req, 403)
	}
	got := doPaletteRequest(t, handler, paletteAPIRequest{method: "GET"}, 200)
	if got != `{"revision":0,"active":"","packs":[]}` {
		t.Fatalf("cross-origin mutated state: %s", got)
	}
	// Same-origin browser request is accepted.
	same := doPaletteRequest(t, handler, paletteAPIRequest{method: "POST", body: body, origin: "http://example.com"}, 200)
	if decodePaletteState(t, same).Revision != 1 {
		t.Fatalf("same-origin install failed: %s", same)
	}
}
