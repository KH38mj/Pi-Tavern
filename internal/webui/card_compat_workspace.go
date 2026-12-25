package webui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

// uploadRejection reports a structured reason why an uploaded file was not imported.
type uploadRejection struct {
	Filename string `json:"filename"`
	Code     string `json:"code"`
	Reason   string `json:"reason"`
}

// scanCardReport summarizes parse-time compatibility diagnostics returned by POST /api/cards/scan.
type scanCardReport struct {
	ID            string                        `json:"id"`
	Name          string                        `json:"name"`
	Compatibility *card.CardCompatibilityReport `json:"compatibility,omitempty"`
}

func parseSingleSummaryWithReason(filePath string) (card.CardSummary, string, string, bool) {
	info, err := os.Stat(filePath)
	if err != nil || info.IsDir() {
		return card.CardSummary{}, "unreadable", "无法读取已上传的文件", false
	}
	parsed, err := card.ParseFile(filePath)
	if err != nil {
		return card.CardSummary{}, "parse_error", err.Error(), false
	}
	if parsed.Summary.Kind != card.KindCharacterCard {
		return card.CardSummary{}, "not_character_card", "文件解析为 " + string(parsed.Summary.Kind) + " 而非角色卡", false
	}
	abs, err := filepath.Abs(filePath)
	if err != nil {
		abs = filePath
	}
	sum := parsed.Summary
	sum.ID = cardStableID(abs)
	sum.FilePath = abs
	sum.FileSize = info.Size()
	sum.ModTimeUnixNano = info.ModTime().UnixNano()
	return sum, "", "", true
}

func verifyWorldOwnedValue(ctx context.Context, st *store.Store, dataDir, sessionID string, rawVal json.RawMessage) (string, error) {
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(sessionID) == "" || len(rawVal) == 0 {
		return "", nil
	}
	sess, err := st.GetSession(ctx, sessionID)
	if err != nil || sess == nil || sess.CardID == "" || sess.CardID == store.ScratchCardID {
		return "", nil
	}
	manifest, err := world.LoadSidecarManifest(dataDir, sess.CardID)
	if err != nil || manifest == nil || len(manifest.Mirrors) == 0 {
		return "", nil
	}
	var candidate map[string]any
	if err := json.Unmarshal(rawVal, &candidate); err != nil || len(candidate) == 0 {
		return "", nil
	}
	var expectedMirror map[string]any
	if wv, wErr := st.WorldView(ctx, sessionID); wErr == nil {
		proj := world.Projection{
			Minute: wv.Minute,
			Jobs:   wv.Jobs,
			Items:  wv.Items,
		}
		expectedMirror = manifest.ProjectStatDataMirror(proj, nil, nil)
	}
	return manifest.CheckStatDataReplacement(candidate, expectedMirror)
}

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
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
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
		status := http.StatusBadRequest
		if !errors.Is(err, world.ErrManifestInvalid) && !errors.Is(err, world.ErrManifestTooBig) {
			status = http.StatusInternalServerError
		}
		writeJSON(w, status, map[string]any{
			"error":       err.Error(),
			"fieldErrors": fieldErrs,
		})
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
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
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
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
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
	id := strings.TrimSpace(req.CardID)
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

	var sidecarRaw []byte
	if sp, spErr := world.SidecarManifestPath(dataDir, id); spErr == nil {
		if raw, rErr := os.ReadFile(sp); rErr == nil {
			sidecarRaw = raw
		}
	}

	var memSnapshots []card.ExportMemorySnapshot
	if req.IncludeMemories && strings.TrimSpace(req.SessionID) != "" {
		if items, mErr := st.SearchMemoriesVisible(r.Context(), id, strings.TrimSpace(req.SessionID), "", 200); mErr == nil {
			for _, it := range items {
				memSnapshots = append(memSnapshots, card.ExportMemorySnapshot{
					ID:         it.ID,
					Category:   it.Category,
					Content:    it.Content,
					Importance: it.Importance,
					Confidence: it.Confidence,
				})
			}
		}
	}

	res, err := card.ExportCardToWorkspace(card.ExportWorkspaceOptions{
		DataDir:          dataDir,
		CardID:           id,
		ParsedCard:       parsed,
		SourceCardPath:   filePath,
		SidecarRulesJSON: sidecarRaw,
		Memories:         memSnapshots,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"cardId":   id,
		"readOnly": true,
		"export":   res,
	})
}
