package webui

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

//go:embed static/*
var embeddedStatic embed.FS

// NewHandler wires embedded static UI + JSON API endpoints for both MyGo desktop & LAN browser modes.
func NewHandler(st *store.Store) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "engine": "pi-tavern"})
	})

	mux.HandleFunc("GET /api/cards", func(w http.ResponseWriter, r *http.Request) {
		cards, err := st.ListCards(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"cards": cards})
	})

	mux.HandleFunc("POST /api/cards/scan", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Dir string `json:"dir"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Dir == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing dir"})
			return
		}
		summaries, stats, err := card.ScanDirectory(r.Context(), req.Dir, 0)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if err := st.UpsertCardSummaries(r.Context(), summaries); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"stats": stats, "indexed": len(summaries)})
	})

	subFS, _ := fs.Sub(embeddedStatic, "static")
	mux.Handle("/", http.FileServer(http.FS(subFS)))
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
