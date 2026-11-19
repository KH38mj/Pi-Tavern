package webui

import (
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

//go:embed static/*
var embeddedStatic embed.FS

func newShortID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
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
			"card":      parsed,
			"greetings": greetings,
			"hasAvatar": strings.ToLower(filepath.Ext(filePath)) == ".png",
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

	// Sessions (Codex/CC Desktop "Threads" under each Card project)
	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		sessions, err := st.ListSessions(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
	})

	mux.HandleFunc("POST /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			CardID        string `json:"cardId"`
			Title         string `json:"title"`
			GreetingIndex int    `json:"greetingIndex"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.CardID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing cardId"})
			return
		}
		filePath, err := st.GetCardPath(r.Context(), req.CardID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "card not found"})
			return
		}
		parsed, err := card.ParseFile(filePath)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		greetings := make([]string, 0, 1+len(parsed.AltGreetings))
		if strings.TrimSpace(parsed.FirstMessage) != "" {
			greetings = append(greetings, parsed.FirstMessage)
		}
		for _, g := range parsed.AltGreetings {
			if strings.TrimSpace(g) != "" {
				greetings = append(greetings, g)
			}
		}
		opening := ""
		if len(greetings) > 0 {
			idx := req.GreetingIndex
			if idx < 0 || idx >= len(greetings) {
				idx = 0
			}
			opening = greetings[idx]
		}
		title := strings.TrimSpace(req.Title)
		if title == "" {
			title = fmt.Sprintf("开场白 #%d", req.GreetingIndex+1)
		}
		sess, err := st.CreateSession(r.Context(), newShortID(), req.CardID, title, opening, "{}")
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		turns, _ := st.ListTurns(r.Context(), sess.ID)
		writeJSON(w, http.StatusOK, map[string]any{"session": sess, "turns": turns})
	})

	mux.HandleFunc("GET /api/sessions/detail", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing id"})
			return
		}
		sess, err := st.GetSession(r.Context(), id)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "session not found"})
			return
		}
		turns, err := st.ListTurns(r.Context(), id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"session": sess, "turns": turns})
	})

	mux.HandleFunc("POST /api/sessions/turn", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"sessionId"`
			Role      string `json:"role"`
			Content   string `json:"content"`
			StateJSON string `json:"stateJson"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SessionID == "" || strings.TrimSpace(req.Content) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid payload"})
			return
		}
		role := req.Role
		if role == "" {
			role = "user"
		}
		turn, err := st.AppendTurn(r.Context(), req.SessionID, role, req.Content, req.StateJSON)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"turn": turn})
	})

	mux.HandleFunc("POST /api/sessions/vars", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"sessionId"`
			VarsJSON  string `json:"varsJson"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SessionID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid payload"})
			return
		}
		if err := st.UpdateSessionVars(r.Context(), req.SessionID, req.VarsJSON); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("DELETE /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing id"})
			return
		}
		if err := st.DeleteSession(r.Context(), id); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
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
