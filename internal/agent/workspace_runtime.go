package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

type turnWorkspaceKey struct{}

// turnWorkspaceState captures the resolved per-card workspace mode for one turn.
// Phase 1 workspaces are strictly read-only; SQLite memory_store remains the sole
// transactional source of truth for mutable story memory (DECISIONS.md D03).
type turnWorkspaceState struct {
	ConfiguredMode string
	EffectiveMode  string
	Root           string
	Active         bool
	FallbackWarn   string
	MigratedTitles map[string]bool
}

func withTurnWorkspaceState(ctx context.Context, st turnWorkspaceState) context.Context {
	return context.WithValue(ctx, turnWorkspaceKey{}, st)
}

func turnWorkspaceStateFromContext(ctx context.Context) turnWorkspaceState {
	if st, ok := ctx.Value(turnWorkspaceKey{}).(turnWorkspaceState); ok {
		return st
	}
	return turnWorkspaceState{
		ConfiguredMode: card.WorkspaceModeLegacy,
		EffectiveMode:  card.WorkspaceModeLegacy,
	}
}

// resolveCardWorkspace resolves the effective per-card workspace overlay mode.
// Default mode is "legacy" (zero workspace tools, zero TTFT hops).
// If hybrid/workspace_first is configured but the workspace directory is missing or
// empty on disk, it logs a warning and falls back cleanly to "legacy" (card_lore).
func (e *Engine) resolveCardWorkspace(ctx context.Context, cardID string) turnWorkspaceState {
	st := turnWorkspaceState{
		ConfiguredMode: card.WorkspaceModeLegacy,
		EffectiveMode:  card.WorkspaceModeLegacy,
	}
	if e == nil || e.store == nil || strings.TrimSpace(cardID) == "" {
		return st
	}
	mode, err := e.store.GetCardWorkspaceMode(ctx, cardID)
	if err != nil {
		return st
	}
	mode = card.NormalizeWorkspaceMode(mode)
	st.ConfiguredMode = mode
	if mode == card.WorkspaceModeLegacy {
		return st
	}
	if strings.TrimSpace(e.dataDir) == "" || !card.HasValidWorkspace(e.dataDir, cardID) {
		st.FallbackWarn = fmt.Sprintf("workspace mode %q requested for card %s, but workspace directory is missing or empty; falling back to legacy card_lore", mode, cardID)
		log.Printf("[workspace] %s", st.FallbackWarn)
		return st
	}
	root, err := card.WorkspaceDir(e.dataDir, cardID)
	if err != nil {
		st.FallbackWarn = fmt.Sprintf("workspace path invalid for card %s; falling back to legacy card_lore", cardID)
		log.Printf("[workspace] %s", st.FallbackWarn)
		return st
	}
	st.EffectiveMode = mode
	st.Root = root
	st.Active = true
	if mode == card.WorkspaceModeFirst {
		st.MigratedTitles = loadMigratedWorkspaceLoreTitles(root)
	}
	return st
}

// loadMigratedWorkspaceLoreTitles reads world/entries.json inside a card's read-only
// workspace (if present) so workspace_first mode can suppress duplicate card_lore hits.
func loadMigratedWorkspaceLoreTitles(root string) map[string]bool {
	raw, err := card.WorkspaceRead(root, "world/entries.json", 1<<20)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var entries []card.LoreEntrySummary
	if json.Unmarshal([]byte(raw), &entries) != nil || len(entries) == 0 {
		return nil
	}
	out := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if k := strings.ToLower(strings.TrimSpace(entry.Comment)); k != "" {
			out[k] = true
		}
		if entry.UID != nil {
			out[fmt.Sprintf("uid:%v", entry.UID)] = true
		}
	}
	return out
}

func (ws turnWorkspaceState) suppressesLoreEntry(entry card.LoreEntrySummary) bool {
	if !ws.Active || ws.EffectiveMode != card.WorkspaceModeFirst || len(ws.MigratedTitles) == 0 {
		return false
	}
	if k := strings.ToLower(strings.TrimSpace(entry.Comment)); k != "" && ws.MigratedTitles[k] {
		return true
	}
	if entry.UID != nil && ws.MigratedTitles[fmt.Sprintf("uid:%v", entry.UID)] {
		return true
	}
	return false
}

// checkSidecarStatDataOwnership rejects update_vars patches that attempt to mutate
// any stat_data.* path owned by a card's W5 declarative sidecar manifest.
func (e *Engine) checkSidecarStatDataOwnership(cardID string, patch map[string]any) (string, error) {
	if e == nil || strings.TrimSpace(e.dataDir) == "" || strings.TrimSpace(cardID) == "" || len(patch) == 0 {
		return "", nil
	}
	manifest, err := world.LoadSidecarManifest(e.dataDir, cardID)
	if err != nil || manifest == nil {
		return "", nil
	}
	return manifest.CheckStatDataPatch(patch)
}

// projectSidecarWorldMirror overlays the latest committed world state onto a cloned
// copy of vars for read-only stat_data compatibility display (never mutating vars_json).
func (e *Engine) projectSidecarWorldMirror(ctx context.Context, cardID, sessionID string, vars map[string]any) map[string]any {
	if e == nil || e.store == nil || strings.TrimSpace(e.dataDir) == "" || strings.TrimSpace(cardID) == "" || strings.TrimSpace(sessionID) == "" {
		return vars
	}
	manifest, err := world.LoadSidecarManifest(e.dataDir, cardID)
	if err != nil || manifest == nil || len(manifest.Mirrors) == 0 {
		return vars
	}
	wv, err := e.store.WorldView(ctx, sessionID)
	if err != nil {
		return vars
	}
	proj := world.Projection{
		Minute: wv.Minute,
		Jobs:   wv.Jobs,
		Items:  wv.Items,
	}
	return manifest.ProjectStatDataMirror(proj, nil, vars)
}
