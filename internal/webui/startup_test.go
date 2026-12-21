package webui

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestStartupSettingsDeferProbeButKeepSelectedRuntime(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_TAVERN_PI_RUNTIME", filepath.Join(dir, "missing"))
	st, err := store.Open(filepath.Join(dir, "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	h := NewHandlerWithOptions(st, Options{DataDir: dir})
	for _, startup := range []bool{true, false} {
		path := "/api/settings"
		if startup {
			path += "?startup=1"
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		var out struct {
			EffectiveRuntimeMode string `json:"effectiveRuntimeMode"`
			Pi                   *struct {
				Available bool `json:"available"`
			} `json:"pi"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if w.Code != 200 || out.EffectiveRuntimeMode != "pi_rpc" {
			t.Fatalf("%s silently changed route: %s", path, out.EffectiveRuntimeMode)
		}
		if startup && out.Pi != nil {
			t.Error("startup settings waited for runtime status")
		}
		if !startup && (out.Pi == nil || out.Pi.Available) {
			t.Error("normal settings must report unavailable runtime")
		}
	}
}
