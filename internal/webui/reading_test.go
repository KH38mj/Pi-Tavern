package webui

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestReadingPreferences(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reading.db")
	open := func() *store.Store {
		st, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	st := open()
	handler := NewHandlerWithOptions(st, Options{})
	request := func(method, body, origin string, code int) string {
		t.Helper()
		r := httptest.NewRequest(method, "/api/settings/reading", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("want %d, got %d: %s", code, w.Code, w.Body.String())
		}
		return strings.TrimSpace(w.Body.String())
	}
	defaults := request("GET", "", "", 200)
	if !strings.Contains(defaults, `"width":0,`) {
		t.Fatal(defaults)
	}
	manual := `{"width":40,"fontSize":21,"lineHeight":1.85,"paragraphGap":0,"panelWidth":95}`
	request("POST", manual, "", 200)
	for _, invalid := range []string{
		"{}", manual + "{}",
		strings.Replace(manual, "40", "39", 1),
		strings.Replace(manual, "21", "200", 1),
		strings.Replace(manual, "1.85", "-1", 1),
		strings.Replace(manual, ":0,", ":41,", 1),
		strings.Replace(manual, "95", "101", 1),
	} {
		request("POST", invalid, "", 400)
	}
	request("POST", defaults, "null", 403)
	if _, err := st.SaveSettings(context.Background(), store.AppSettings{RuntimeMode: "direct", DefaultModel: "reading-probe"}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st = open()
	handler = NewHandlerWithOptions(st, Options{})
	defer st.Close()
	if got := request("GET", "", "", 200); got != manual {
		t.Fatal(got)
	}
	request("POST", defaults, "", 200)
	if cfg, err := st.GetSettings(context.Background(), false); err != nil || cfg.DefaultModel != "reading-probe" {
		t.Fatal("reading preference changed model", err)
	}
}
