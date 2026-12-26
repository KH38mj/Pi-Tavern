package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/macros"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
	"github.com/pi-tavern/pi-tavern/internal/world"
	"github.com/pi-tavern/pi-tavern/internal/worldinfo"
)

func newTestAgentStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, dir
}

func sampleParsedCard() *card.ParsedCard {
	return &card.ParsedCard{
		Summary: card.CardSummary{
			ID:           "card_ws_test",
			Name:         "ArchiveKeeper",
			HasWorldbook: true,
		},
		Description: "Keeper of the old library.",
		LoreEntries: []card.LoreEntrySummary{
			{
				UID:      1,
				Comment:  "Silver Citadel",
				Keys:     []string{"citadel", "silver"},
				Content:  "The Silver Citadel stands atop the northern spire.",
				Enabled:  true,
				Constant: false,
			},
			{
				UID:      2,
				Comment:  "Unmigrated Secret",
				Keys:     []string{"unmigrated"},
				Content:  "Only exists in embedded card lore.",
				Enabled:  true,
				Constant: false,
			},
		},
	}
}

func TestWorkspaceModeLegacyRegressionAndFallback(t *testing.T) {
	ctx := context.Background()
	st, dataDir := newTestAgentStore(t)
	eng := NewEngine(st)
	eng.SetDataDir(dataDir)
	pc := sampleParsedCard()
	cfg := store.AppSettings{UserName: "Player"}
	macroEnv := &macros.Env{UserName: "Player", CharName: pc.Summary.Name}

	// 1. Default mode is legacy: zero workspace tools, identical prompt guidance
	wsLegacy := eng.resolveCardWorkspace(ctx, pc.Summary.ID)
	if wsLegacy.EffectiveMode != card.WorkspaceModeLegacy || wsLegacy.Active {
		t.Fatalf("expected default legacy inactive state, got %+v", wsLegacy)
	}
	promptBaseline := buildStableSystemPrompt(pc, cfg, worldinfo.Result{}, macroEnv, nil)
	promptLegacy := buildStableSystemPromptWithWorkspace(pc, cfg, worldinfo.Result{}, macroEnv, nil, wsLegacy)
	if promptBaseline != promptLegacy {
		t.Fatalf("legacy prompt drifted from baseline")
	}
	if strings.Contains(promptLegacy, "workspace_read") {
		t.Fatalf("legacy prompt must not mention workspace tools")
	}
	for _, td := range toolcontract.OpenAIToolDefsForMode(false) {
		fn := td["function"].(map[string]any)
		if toolcontract.IsWorkspaceToolName(fn["name"].(string)) {
			t.Fatalf("legacy OpenAIToolDefsForMode(false) must not include workspace tool %v", fn["name"])
		}
	}

	// 2. Opt into hybrid without workspace directory -> clean fallback to legacy + warning
	if err := st.SetCardWorkspaceMode(ctx, pc.Summary.ID, card.WorkspaceModeHybrid); err != nil {
		t.Fatalf("SetCardWorkspaceMode: %v", err)
	}
	wsMissing := eng.resolveCardWorkspace(ctx, pc.Summary.ID)
	if wsMissing.Active || wsMissing.EffectiveMode != card.WorkspaceModeLegacy || wsMissing.FallbackWarn == "" {
		t.Fatalf("expected fallback to legacy with warning when workspace dir missing, got %+v", wsMissing)
	}
}

func TestWorkspaceHybridAndWorkspaceFirstDuplicateSuppression(t *testing.T) {
	ctx := context.Background()
	st, dataDir := newTestAgentStore(t)
	eng := NewEngine(st)
	eng.SetDataDir(dataDir)
	pc := sampleParsedCard()

	// Export only the first lore entry to workspace to test both suppression and coexistence
	exportCard := *pc
	exportCard.LoreEntries = pc.LoreEntries[:1]
	if _, err := card.ExportCardToWorkspace(card.ExportWorkspaceOptions{
		DataDir:    dataDir,
		CardID:     pc.Summary.ID,
		ParsedCard: &exportCard,
	}); err != nil {
		t.Fatalf("ExportCardToWorkspace: %v", err)
	}

	// Hybrid mode: both workspace tools and card_lore work
	if err := st.SetCardWorkspaceMode(ctx, pc.Summary.ID, card.WorkspaceModeHybrid); err != nil {
		t.Fatalf("SetCardWorkspaceMode(hybrid): %v", err)
	}
	wsHybrid := eng.resolveCardWorkspace(ctx, pc.Summary.ID)
	if !wsHybrid.Active || wsHybrid.EffectiveMode != card.WorkspaceModeHybrid {
		t.Fatalf("expected active hybrid workspace, got %+v", wsHybrid)
	}
	hybridCtx := withTurnWorkspaceState(ctx, wsHybrid)

	outLore, _, _ := eng.executeToolInner(hybridCtx, "s1", pc.Summary.ID, pc, nil, 0, "{}", "", "Player", toolCall{
		ID: "c1",
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: "card_lore", Arguments: `{"query":"citadel"}`},
	})
	if !strings.Contains(outLore, "Silver Citadel") {
		t.Fatalf("hybrid card_lore should still return Silver Citadel, got: %s", outLore)
	}

	outWS, _, _ := eng.executeToolInner(hybridCtx, "s1", pc.Summary.ID, pc, nil, 0, "{}", "", "Player", toolCall{
		ID: "c2",
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: "workspace_search", Arguments: `{"query":"northern spire"}`},
	})
	if !strings.Contains(outWS, "world/") {
		t.Fatalf("hybrid workspace_search expected hit under world/, got: %s", outWS)
	}

	// workspace_first mode: suppresses duplicate migrated card_lore hit, keeps unmigrated entry
	if err := st.SetCardWorkspaceMode(ctx, pc.Summary.ID, card.WorkspaceModeFirst); err != nil {
		t.Fatalf("SetCardWorkspaceMode(workspace_first): %v", err)
	}
	wsFirst := eng.resolveCardWorkspace(ctx, pc.Summary.ID)
	if !wsFirst.Active || wsFirst.EffectiveMode != card.WorkspaceModeFirst {
		t.Fatalf("expected active workspace_first, got %+v", wsFirst)
	}
	firstCtx := withTurnWorkspaceState(ctx, wsFirst)

	suppressedOut, _, _ := eng.executeToolInner(firstCtx, "s1", pc.Summary.ID, pc, nil, 0, "{}", "", "Player", toolCall{
		ID: "c3",
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: "card_lore", Arguments: `{"query":"citadel"}`},
	})
	if strings.Contains(suppressedOut, "Silver Citadel") {
		t.Fatalf("workspace_first should suppress migrated Silver Citadel from card_lore, got: %s", suppressedOut)
	}

	unmigratedOut, _, _ := eng.executeToolInner(firstCtx, "s1", pc.Summary.ID, pc, nil, 0, "{}", "", "Player", toolCall{
		ID: "c4",
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: "card_lore", Arguments: `{"query":"unmigrated"}`},
	})
	if !strings.Contains(unmigratedOut, "Unmigrated Secret") {
		t.Fatalf("workspace_first should still allow unmigrated card_lore entry, got: %s", unmigratedOut)
	}

	// Dynamic <agent_tools_guide> includes workspace instructions
	promptFirst := buildStableSystemPromptWithWorkspace(pc, store.AppSettings{UserName: "Player"}, worldinfo.Result{}, &macros.Env{UserName: "Player", CharName: pc.Summary.Name}, nil, wsFirst)
	if !strings.Contains(promptFirst, "workspace_first") || !strings.Contains(promptFirst, "workspace_read") {
		t.Fatalf("expected workspace_first guidance in system prompt")
	}
}

func TestWorkspaceEnabledTurnPreservesD03MemoryStoreTransactions(t *testing.T) {
	ctx := context.Background()
	st, dataDir := newTestAgentStore(t)
	eng := NewEngine(st)
	eng.SetDataDir(dataDir)
	pc := sampleParsedCard()

	if _, err := card.ExportCardToWorkspace(card.ExportWorkspaceOptions{
		DataDir:    dataDir,
		CardID:     pc.Summary.ID,
		ParsedCard: pc,
	}); err != nil {
		t.Fatalf("export workspace: %v", err)
	}
	if err := st.SetCardWorkspaceMode(ctx, pc.Summary.ID, card.WorkspaceModeFirst); err != nil {
		t.Fatalf("set mode: %v", err)
	}
	ws := eng.resolveCardWorkspace(ctx, pc.Summary.ID)

	sess, err := st.CreateSession(ctx, "sess_d03_1", pc.Summary.ID, "D03 Session", "Hello!", "{}")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	tx, err := st.BeginTurnTransaction(ctx, sess.ID, "send", turnTxAllowedToolsWithWorkspace(nil, true))
	if err != nil {
		t.Fatalf("BeginTurnTransaction: %v", err)
	}
	txCtx := withTurnWorkspaceState(store.WithTurnTransaction(ctx, tx), ws)

	// Stage a memory_store save during a workspace-enabled turn
	saveOut, _, _ := eng.executeTool(txCtx, sess.ID, pc.Summary.ID, pc, nil, 0, "{}", "", "Player", toolCall{
		ID: "mem_1",
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: "memory_store", Arguments: `{"action":"save","category":"promise","content":"Promised to return the silver key."}`},
	})
	if !strings.Contains(saveOut, "已暂存") {
		t.Fatalf("expected staged memory_store save, got: %s", saveOut)
	}

	// Revoke transaction (simulating aborted/rolled-back swipe or turn) -> SQLite must have 0 committed memories
	if err := st.RevokeTurnTransaction(ctx, tx.RunID, "turn aborted before commit"); err != nil {
		t.Fatalf("RevokeTurnTransaction: %v", err)
	}
	mems, err := st.SearchMemoriesVisible(ctx, pc.Summary.ID, sess.ID, "silver key", 10)
	if err != nil {
		t.Fatalf("SearchMemoriesVisible: %v", err)
	}
	if len(mems) != 0 {
		t.Fatalf("D03 violation: revoked turn leaked memory into SQLite: %+v", mems)
	}

	// Ephemeral session isolation: memory_store save is skipped and never touches disk workspace
	ephID := "tmp_test_session_1"
	ephOut, _, _ := eng.executeToolInner(withTurnWorkspaceState(ctx, ws), ephID, pc.Summary.ID, pc, nil, 0, "{}", "", "Player", toolCall{
		ID: "mem_eph",
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: "memory_store", Arguments: `{"action":"save","category":"fact","content":"Ephemeral secret."}`},
	})
	if !strings.Contains(ephOut, "无痕") {
		t.Fatalf("expected ephemeral isolation message, got: %s", ephOut)
	}
	if _, err := os.Stat(filepath.Join(ws.Root, "memories")); !os.IsNotExist(err) {
		t.Fatalf("D03 violation: turn execution must never write memories into workspace/")
	}
}

func TestUpdateVarsRejectsWorldOwnedStatDataField(t *testing.T) {
	ctx := context.Background()
	st, dataDir := newTestAgentStore(t)
	eng := NewEngine(st)
	eng.SetDataDir(dataDir)
	pc := sampleParsedCard()

	manifestJSON := []byte(`{
		"version": 1,
		"rules": [{"id": "coins", "kind": "item", "subject": "coins", "initialAmount": 50}],
		"mirrors": [{"statPath": "stat_data.items.coins", "primitive": "item", "subject": "coins", "field": "count"}]
	}`)
	if _, _, err := world.SaveSidecarManifest(dataDir, pc.Summary.ID, manifestJSON); err != nil {
		t.Fatalf("SaveSidecarManifest: %v", err)
	}
	if _, err := st.CreateSession(ctx, "s1", pc.Summary.ID, "OwnTest", "hi", `{"stat_data":{"mood":"calm"}}`); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Attempt to mutate owned path via update_vars -> deterministic rejection
	out, _, nextVars := eng.executeToolInner(ctx, "s1", pc.Summary.ID, pc, nil, 0, `{"stat_data":{"mood":"calm"}}`, "", "Player", toolCall{
		ID: "uv1",
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: "update_vars", Arguments: `{"patch":{"stat_data":{"items":{"coins":9999}}}}`},
	})
	if !strings.Contains(out, "工具调用被拒绝") || !strings.Contains(out, "stat_data.items.coins") || nextVars != "" {
		t.Fatalf("expected deterministic rejection on world-owned field, got out=%q nextVars=%q", out, nextVars)
	}

	// Mutating unowned path still succeeds
	okOut, _, okNext := eng.executeToolInner(ctx, "s1", pc.Summary.ID, pc, nil, 0, `{"stat_data":{"mood":"calm"}}`, "", "Player", toolCall{
		ID: "uv2",
		Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: "update_vars", Arguments: `{"patch":{"stat_data":{"mood":"brave"}}}`},
	})
	if !strings.Contains(okOut, "brave") || !strings.Contains(okNext, "brave") {
		t.Fatalf("expected unowned update_vars to succeed, got out=%q next=%q", okOut, okNext)
	}
}
