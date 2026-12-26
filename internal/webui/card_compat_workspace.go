package webui

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

func handleCardSidecarGet(w http.ResponseWriter, r *http.Request, st *store.Store, dataDir string) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing id"})
		return
	}
	if _, err := st.GetCardPath(r.Context(), id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "card not found"})
		return
	}
	manifest, err := world.LoadSidecarManifest(dataDir, id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to load sidecar manifest"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"cardId":   id,
		"manifest": manifest,
		"exists":   manifest != nil,
	})
}

func handleCardSidecarPut(w http.ResponseWriter, r *http.Request, st *store.Store, dataDir string) {
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, world.MaxDeclarativeManifestBytes+4096))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unable to read body"})
		return
	}
	var envelope struct {
		CardID   string          `json:"cardId"`
		Manifest json.RawMessage `json:"manifest"`
	}
	if err := json.Unmarshal(rawBody, &envelope); err != nil || strings.TrimSpace(envelope.CardID) == "" || len(envelope.Manifest) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing cardId or manifest"})
		return
	}
	id := strings.TrimSpace(envelope.CardID)
	if _, err := st.GetCardPath(r.Context(), id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "card not found"})
		return
	}
	saved, fieldErrs, err := world.SaveSidecarManifest(dataDir, id, envelope.Manifest)
	if err != nil {
		switch {
		case errors.Is(err, world.ErrManifestTooBig):
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":       "declarative manifest exceeds size limit",
				"fieldErrors": fieldErrs,
			})
		case errors.Is(err, world.ErrManifestInvalid):
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":       "invalid declarative manifest",
				"fieldErrors": fieldErrs,
			})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": "failed to save sidecar manifest",
			})
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"cardId":   id,
		"manifest": saved,
	})
}

func handleCardWorkspaceGet(w http.ResponseWriter, r *http.Request, st *store.Store, dataDir string) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing id"})
		return
	}
	if _, err := st.GetCardPath(r.Context(), id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "card not found"})
		return
	}
	mode, err := st.GetCardWorkspaceMode(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to load workspace mode"})
		return
	}
	available := card.HasValidWorkspace(dataDir, id)
	var files []card.WorkspaceFileInfo
	if available {
		if root, rErr := card.WorkspaceDir(dataDir, id); rErr == nil {
			files, _ = card.WorkspaceList(root, "")
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"cardId":    id,
		"mode":      mode,
		"available": available,
		"readOnly":  true,
		"files":     files,
	})
}

func handleCardWorkspaceModePut(w http.ResponseWriter, r *http.Request, st *store.Store, dataDir string) {
	var req struct {
		CardID string `json:"cardId"`
		Mode   string `json:"mode"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil || strings.TrimSpace(req.CardID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing cardId"})
		return
	}
	id := strings.TrimSpace(req.CardID)
	if _, err := st.GetCardPath(r.Context(), id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "card not found"})
		return
	}
	if !card.ValidWorkspaceMode(req.Mode) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid mode: must be legacy, hybrid, or workspace_first"})
		return
	}
	if err := st.SetCardWorkspaceMode(r.Context(), id, req.Mode); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to update workspace mode"})
		return
	}
	available := card.HasValidWorkspace(dataDir, id)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"cardId":    id,
		"mode":      req.Mode,
		"available": available,
		"readOnly":  true,
	})
}

func handleCardWorkspaceExportPost(w http.ResponseWriter, r *http.Request, st *store.Store, dataDir string) {
	var req struct {
		CardID          string `json:"cardId"`
		IncludeMemories bool   `json:"includeMemories"`
		SessionID       string `json:"sessionId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil || strings.TrimSpace(req.CardID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing cardId"})
		return
	}
	if req.IncludeMemories {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "memory snapshot export into shared card workspace is disabled to prevent cross-session memory leakage",
		})
		return
	}
	id := strings.TrimSpace(req.CardID)
	filePath, err := st.GetCardPath(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "card not found"})
		return
	}
	parsed, err := card.ParseFile(filePath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to parse card file"})
		return
	}
	parsed.Summary.ID = id

	var sidecarRaw []byte
	if sp, spErr := world.SidecarManifestPath(dataDir, id); spErr == nil {
		if raw, rErr := os.ReadFile(sp); rErr == nil {
			sidecarRaw = raw
		}
	}

	res, err := card.ExportCardToWorkspace(card.ExportWorkspaceOptions{
		DataDir:          dataDir,
		CardID:           id,
		ParsedCard:       parsed,
		SourceCardPath:   filePath,
		SidecarRulesJSON: sidecarRaw,
	})
	if err != nil {
		var conflictErr *card.WorkspaceExportConflictError
		if errors.As(err, &conflictErr) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":     "workspace_export_conflict",
				"conflicts": conflictErr.Conflicts,
			})
			return
		}
		if errors.Is(err, card.ErrWorkspacePathForbidden) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid card workspace path"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to export card workspace"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"cardId":   id,
		"readOnly": true,
		"export":   res,
	})
}
