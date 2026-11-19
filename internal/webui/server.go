package webui

import (
	"embed"
	"encoding/json"
	"hash/fnv"
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

//go:embed static/*
var embeddedStatic embed.FS

// RibbonPalette provides curated low-glare theatrical ribbon accents per character.
var ribbonPalette = []string{
	"#d9822b", // warm cue amber
	"#c4514b", // stage crimson
	"#4d9387", // oxidized verdigris
	"#c7983c", // antique brass
	"#6e84b3", // slate cobalt
	"#a96888", // dusty plum
	"#789461", // moss bookcloth
}

func deriveRibbonColor(name string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return ribbonPalette[int(h.Sum32())%len(ribbonPalette)]
}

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

	mux.HandleFunc("GET /api/cards/avatar", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			http.NotFound(w, r)
			return
		}
		filePath, err := st.GetCardPath(r.Context(), id)
		if err != nil || strings.ToLower(filepath.Ext(filePath)) != ".png" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=86400")
		http.ServeFile(w, r, filePath)
	})

	mux.HandleFunc("GET /api/cards/detail", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing id"})
			return
		}
		filePath, err := st.GetCardPath(r.Context(), id)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "card not found"})
			return
		}
		parsed, err := card.ParseFile(filePath)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		parsed.Summary.ID = id
		// Omit bulky rawJson on UI detail fetch to keep response sub-millisecond
		parsed.RawJSON = nil
		greetings := make([]string, 0, 1+len(parsed.AltGreetings))
		if strings.TrimSpace(parsed.FirstMessage) != "" {
			greetings = append(greetings, parsed.FirstMessage)
		}
		for _, g := range parsed.AltGreetings {
			if strings.TrimSpace(g) != "" {
				greetings = append(greetings, g)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"card":        parsed,
			"greetings":   greetings,
			"hasPortrait": strings.ToLower(filepath.Ext(filePath)) == ".png",
			"ribbonColor": deriveRibbonColor(parsed.Summary.Name),
		})
	})

	mux.HandleFunc("POST /api/cards/scan", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Dir string `json:"dir"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Dir) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing dir"})
			return
		}
		summaries, stats, err := card.ScanDirectory(r.Context(), strings.TrimSpace(req.Dir), 0)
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
