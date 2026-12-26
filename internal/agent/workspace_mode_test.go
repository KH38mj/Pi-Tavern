package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/macros"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
	"github.com/pi-tavern/pi-tavern/internal/workspace"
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

	// Fork old session & create ephemeral session BEFORE sidecar changes coins -> gems.
	forkS1, err := st.ForkSession(ctx, "s1_fork", "s1", 0)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	ephS, err := st.CreateEphemeralSession(ctx, store.EphemeralPrefix+"own_1", pc.Summary.ID, pc.Summary.Name, "EphOwn", "hi", `{}`, "")
	if err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}

	// Update card-level sidecar: replace coins with gems.
	manifestV2 := []byte(`{
		"version": 1,
		"rules": [{"id": "gems", "kind": "item", "subject": "gems", "initialAmount": 5}],
		"mirrors": [{"statPath": "stat_data.items.gems", "primitive": "item", "subject": "gems", "field": "count"}]
	}`)
	if _, _, err := world.SaveSidecarManifest(dataDir, pc.Summary.ID, manifestV2); err != nil {
		t.Fatalf("SaveSidecarManifest v2: %v", err)
	}

	// Promote ephemeral session after sidecar update -> promoted session must retain coins ownership, not gems.
	promoted, _, err := st.PromoteSession(ctx, ephS.ID, "s_promoted", "PromotedOwn")
	if err != nil {
		t.Fatalf("PromoteSession: %v", err)
	}
	// New session created after sidecar update pins gems, not coins.
	if _, err := st.CreateSession(ctx, "s2_new", pc.Summary.ID, "NewOwnTest", "hi", `{}`); err != nil {
		t.Fatalf("CreateSession s2_new: %v", err)
	}

	// Close & reopen store to simulate restart.
	dbPath := filepath.Join(dataDir, "test.db")
	if err := st.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	eng2 := NewEngine(st2)
	eng2.SetDataDir(dataDir)

	callUpdateVars := func(sid, patchJSON string) (string, string) {
		out, _, next := eng2.executeToolInner(ctx, sid, pc.Summary.ID, pc, nil, 0, `{"stat_data":{"mood":"calm"}}`, "", "Player", toolCall{
			ID: "uv_check",
			Function: struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}{Name: "update_vars", Arguments: patchJSON},
		})
		return out, next
	}

	// Old session, its fork, and promoted ephemeral session STILL reject coins and allow gems after restart.
	for _, sid := range []string{"s1", forkS1.ID, promoted.ID} {
		out, next := callUpdateVars(sid, `{"patch":{"stat_data":{"items":{"coins":999}}}}`)
		if !strings.Contains(out, "工具调用被拒绝") || !strings.Contains(out, "stat_data.items.coins") || next != "" {
			t.Fatalf("session %s must still reject coins after sidecar update & restart: out=%q next=%q", sid, out, next)
		}
		okOut, okNext := callUpdateVars(sid, `{"patch":{"stat_data":{"items":{"gems":7}}}}`)
		if strings.Contains(okOut, "工具调用被拒绝") || !strings.Contains(okNext, `"gems":7`) {
			t.Fatalf("session %s should allow unowned gems: out=%q next=%q", sid, okOut, okNext)
		}
	}

	// New session rejects gems and allows coins after restart.
	if out, next := callUpdateVars("s2_new", `{"patch":{"stat_data":{"items":{"gems":999}}}}`); !strings.Contains(out, "工具调用被拒绝") || !strings.Contains(out, "stat_data.items.gems") || next != "" {
		t.Fatalf("new session s2_new must reject gems: out=%q next=%q", out, next)
	}
	if okOut, okNext := callUpdateVars("s2_new", `{"patch":{"stat_data":{"items":{"coins":123}}}}`); strings.Contains(okOut, "工具调用被拒绝") || !strings.Contains(okNext, `"coins":123`) {
		t.Fatalf("new session s2_new should allow unowned coins: out=%q next=%q", okOut, okNext)
	}
}

func TestSameCardCrossSessionNoMemoryLeakAcrossToolsHooksDirectAndPiRPC(t *testing.T) {
	ctx := context.Background()
	st, dataDir := newTestAgentStore(t)

	// Write an immutable source card on disk and index it in SQLite.
	cardsDir := filepath.Join(dataDir, "source_cards")
	if err := os.MkdirAll(cardsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cardJSON := []byte(`{
		"spec": "chara_card_v2",
		"spec_version": "2.0",
		"data": {
			"name": "ArchiveKeeper",
			"description": "Keeper of the old library.",
			"first_mes": "Welcome to the archive.",
			"character_book": {
				"entries": [
					{
						"uid": 1,
						"comment": "Silver Citadel",
						"keys": ["citadel", "silver"],
						"content": "The Silver Citadel stands atop the northern spire.",
						"constant": false,
						"enabled": true
					}
				]
			}
		}
	}`)
	cardPath := filepath.Join(cardsDir, "archive_keeper.json")
	if err := os.WriteFile(cardPath, cardJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	origHash := sha256.Sum256(cardJSON)

	summaries, _, err := card.ScanDirectory(ctx, cardsDir, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("ScanDirectory: err=%v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatal(err)
	}
	cardID := summaries[0].ID
	pc, err := card.ParseFile(cardPath)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	pc.Summary.ID = cardID

	// Export card static workspace and opt into hybrid mode.
	expRes, err := card.ExportCardToWorkspace(card.ExportWorkspaceOptions{
		DataDir:        dataDir,
		CardID:         cardID,
		ParsedCard:     pc,
		SourceCardPath: cardPath,
	})
	if err != nil {
		t.Fatalf("ExportCardToWorkspace: %v", err)
	}
	if err := st.SetCardWorkspaceMode(ctx, cardID, card.WorkspaceModeHybrid); err != nil {
		t.Fatalf("SetCardWorkspaceMode: %v", err)
	}

	// Same card, two independent sessions A and B.
	sessA, err := st.CreateSession(ctx, "sess_cross_A", cardID, "Save A", "Welcome to the archive.", "{}")
	if err != nil {
		t.Fatalf("CreateSession A: %v", err)
	}
	sessB, err := st.CreateSession(ctx, "sess_cross_B", cardID, "Save B", "Welcome to the archive.", "{}")
	if err != nil {
		t.Fatalf("CreateSession B: %v", err)
	}

	const markerA = "SESSION_A_EXCLUSIVE_MARKER_9921"
	turnA, err := st.AppendTurn(ctx, sessA.ID, "user", "Lock the vault with the secret marker.", "")
	if err != nil {
		t.Fatalf("AppendTurn A: %v", err)
	}
	if _, err := st.AddMemoryWithMeta(ctx, cardID, "fact", "Secret vault phrase: "+markerA, sessA.ID, turnA.ID, 95, 0.99); err != nil {
		t.Fatalf("AddMemoryWithMeta A: %v", err)
	}
	// Verify SQLite ledger boundary: A sees 1, B sees 0.
	visA, err := st.SearchMemoriesVisible(ctx, cardID, sessA.ID, "", 50)
	if err != nil || len(visA) != 1 || !strings.Contains(visA[0].Content, markerA) {
		t.Fatalf("expected session A to see its own memory, got err=%v items=%+v", err, visA)
	}
	visB, err := st.SearchMemoriesVisible(ctx, cardID, sessB.ID, "", 50)
	if err != nil || len(visB) != 0 {
		t.Fatalf("expected session B SearchMemoriesVisible=0, got err=%v items=%+v", err, visB)
	}

	// Plant a historical already-exported memory snapshot (or same-named user files) on disk
	// AND verify that a repeated static export preserves them byte-for-byte while keeping them
	// completely invisible across list, read, search, Hooks, Direct HTTP, and Pi RPC.
	if filepath.IsAbs(expRes.WorkspaceDir) || strings.Contains(expRes.WorkspaceDir, dataDir) {
		t.Fatalf("expected sanitized relative WorkspaceDir, got %q", expRes.WorkspaceDir)
	}
	wsRoot, err := card.WorkspaceDir(dataDir, cardID)
	if err != nil {
		t.Fatalf("WorkspaceDir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(wsRoot, "memories"), 0o755); err != nil {
		t.Fatal(err)
	}
	plantedSnapshotMD := []byte("# Snapshot\n- " + markerA + "\n")
	plantedSnapshotJSON := []byte(`[{"content":"` + markerA + `"}]`)
	if err := os.WriteFile(filepath.Join(wsRoot, "memories", "snapshot.md"), plantedSnapshotMD, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "memories", "snapshot.json"), plantedSnapshotJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := card.ExportCardToWorkspace(card.ExportWorkspaceOptions{
		DataDir:        dataDir,
		CardID:         cardID,
		ParsedCard:     pc,
		SourceCardPath: cardPath,
	}); err != nil {
		t.Fatalf("repeated ExportCardToWorkspace: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(wsRoot, "memories", "snapshot.md")); err != nil || string(got) != string(plantedSnapshotMD) {
		t.Fatalf("repeated ExportCardToWorkspace must preserve memories/snapshot.md byte-for-byte, err=%v got=%q", err, got)
	}
	if got, err := os.ReadFile(filepath.Join(wsRoot, "memories", "snapshot.json")); err != nil || string(got) != string(plantedSnapshotJSON) {
		t.Fatalf("repeated ExportCardToWorkspace must preserve memories/snapshot.json byte-for-byte, err=%v got=%q", err, got)
	}
	// A hooks.json attempting to inject memories/snapshot.md must be rejected at parse time.
	maliciousHooksJSON := `{
		"version": 1,
		"sessionStart": {
			"injectFiles": ["memories/snapshot.md"],
			"injectTailLines": [{"path": "memories/snapshot.md", "lines": 10}]
		}
	}`
	if err := os.WriteFile(filepath.Join(wsRoot, "hooks.json"), []byte(maliciousHooksJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, cfgBad, badErr := loadCardWorkspaceHooks(dataDir, cardID); badErr == nil || cfgBad != nil {
		t.Fatalf("expected hooks.json referencing memories/snapshot.md to be rejected at load time, got cfg=%+v err=%v", cfgBad, badErr)
	}
	// Replace with a valid hooks.json referencing only allowed world/ lore so RunTurn hooks also execute cleanly.
	validHooksJSON := `{
		"version": 1,
		"sessionStart": {
			"injectFiles": ["world/001-Silver_Citadel.md"]
		}
	}`
	if err := os.WriteFile(filepath.Join(wsRoot, "hooks.json"), []byte(validHooksJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1-3. Direct tool-level verification for Session B: list, read, search must never expose memories/ or markerA.
	eng := newLoopbackTestEngine(st)
	eng.SetDataDir(dataDir)
	wsState := eng.resolveCardWorkspace(ctx, cardID)
	txB, err := st.BeginTurnTransaction(ctx, sessB.ID, "send", turnTxAllowedToolsWithWorkspace(nil, true))
	if err != nil {
		t.Fatalf("BeginTurnTransaction B: %v", err)
	}
	ctxB := withTurnWorkspaceState(store.WithTurnTransaction(ctx, txB), wsState)

	listOut, _, _ := eng.executeTool(ctxB, sessB.ID, cardID, pc, nil, 0, "{}", "", "Player", toolCall{
		ID: "b_list", Type: "function", Function: toolFunction{Name: toolWorkspaceList, Arguments: `{"scope":"workspace"}`},
	})
	if strings.Contains(listOut, "memories") || strings.Contains(listOut, markerA) {
		t.Fatalf("workspace_list leaked memories/ to session B: %s", listOut)
	}
	listMemOut, _, _ := eng.executeTool(ctxB, sessB.ID, cardID, pc, nil, 0, "{}", "", "Player", toolCall{
		ID: "b_list_mem", Type: "function", Function: toolFunction{Name: toolWorkspaceList, Arguments: `{"scope":"workspace","subdir":"memories"}`},
	})
	if !strings.Contains(listMemOut, "工作区工具失败") || strings.Contains(listMemOut, markerA) {
		t.Fatalf("workspace_list(subdir=memories) must be denied, got: %s", listMemOut)
	}

	for i, deniedPath := range []string{"memories/snapshot.md", "memories/snapshot.json"} {
		readOut, _, _ := eng.executeTool(ctxB, sessB.ID, cardID, pc, nil, 0, "{}", "", "Player", toolCall{
			ID: fmt.Sprintf("b_read_%d", i), Type: "function", Function: toolFunction{Name: toolWorkspaceRead, Arguments: fmt.Sprintf(`{"scope":"workspace","path":%q}`, deniedPath)},
		})
		if !strings.Contains(readOut, "工作区工具失败") || strings.Contains(readOut, markerA) {
			t.Fatalf("workspace_read(%q) must be denied for session B, got: %s", deniedPath, readOut)
		}
	}

	searchOut, _, _ := eng.executeTool(ctxB, sessB.ID, cardID, pc, nil, 0, "{}", "", "Player", toolCall{
		ID: "b_search", Type: "function", Function: toolFunction{Name: toolWorkspaceSearch, Arguments: fmt.Sprintf(`{"scope":"workspace","query":%q}`, markerA)},
	})
	if strings.Contains(searchOut, markerA) {
		var sr workspace.SearchResult
		if err := json.Unmarshal([]byte(searchOut), &sr); err != nil || len(sr.Matches) != 0 {
			t.Fatalf("workspace_search leaked historical memory snapshot to session B: %s", searchOut)
		}
	}
	_ = st.RevokeTurnTransaction(ctx, txB.RunID, "direct tool check done")

	// 4. Hooks verification for Session B: hooks.json referencing memories/snapshot.md must not inject markerA.
	wsDirLoaded, wsHooks, hookErr := loadCardWorkspaceHooks(dataDir, cardID)
	if hookErr != nil || wsHooks == nil {
		t.Fatalf("loadCardWorkspaceHooks: err=%v cfg=%+v", hookErr, wsHooks)
	}
	hookEval := evaluatePreSendHooks(hookEvalInput{
		SessionID:    sessB.ID,
		CardID:       cardID,
		WorkspaceDir: wsDirLoaded,
		RuntimeMode:  "direct",
		LastUserMsg:  "Check the archive.",
		MacroEnv:     &macros.Env{UserName: "Player", CharName: pc.Summary.Name},
	}, wsHooks, nil)
	joinedHooks := strings.Join(hookEval.TailRequired, "\n")
	if strings.Contains(joinedHooks, markerA) {
		t.Fatalf("Hooks leaked historical memories/snapshot.md into TailRequired: %s", joinedHooks)
	}

	// 5. Direct HTTP end-to-end loopback upstream for Session B:
	// Request 1 returns tool_calls attempting workspace_read(memories/snapshot.md) + workspace_search(markerA).
	// Neither Request 1 nor Request 2 (after tool return) may contain markerA.
	var mu sync.Mutex
	var directRequests []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		directRequests = append(directRequests, string(raw))
		n := len(directRequests)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if n == 1 {
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-cross-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_ws_read\",\"type\":\"function\",\"function\":{\"name\":\"workspace_read\",\"arguments\":\"{\\\"scope\\\":\\\"workspace\\\",\\\"path\\\":\\\"memories/snapshot.md\\\"}\"}}]},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-cross-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
		} else {
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-cross-2\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Archive checked safely.\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-cross-2\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer upstream.Close()

	if _, err := st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai",
		BaseURL:      upstream.URL + "/v1",
		APIKey:       "sk-fixture",
		DefaultModel: "qa-model",
		UserName:     "Player",
		Temperature:  0.7,
		RuntimeMode:  "direct",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendTurn(ctx, sessB.ID, "user", "Check the silver citadel and any snapshots.", ""); err != nil {
		t.Fatal(err)
	}
	if err := eng.RunTurn(ctx, sessB.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("Direct RunTurn(sessB): %v", err)
	}
	mu.Lock()
	if len(directRequests) < 2 {
		mu.Unlock()
		t.Fatalf("expected at least 2 upstream requests on Direct HTTP, got %d", len(directRequests))
	}
	for i, reqBody := range directRequests {
		if strings.Contains(reqBody, markerA) {
			mu.Unlock()
			t.Fatalf("Direct HTTP request #%d leaked Session A marker %q: %s", i+1, markerA, reqBody)
		}
	}
	mu.Unlock()

	// 6. Pi RPC path for Session B: verify prompt, messages, and OnWorkspace*Call handlers never leak markerA.
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai",
		BaseURL:      upstream.URL + "/v1",
		APIKey:       "sk-fixture",
		DefaultModel: "qa/qa-model",
		UserName:     "Player",
		Temperature:  0.7,
		RuntimeMode:  "pi_rpc",
	}); err != nil {
		t.Fatal(err)
	}
	fakePi := pirpc.NewFakeRuntime()
	var piReadErr error
	var piListOut, piSearchOut string
	fakePi.RunTurnFn = func(ctx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
		if strings.Contains(req.SystemPrompt, markerA) || strings.Contains(req.UserMessage, markerA) || strings.Contains(req.TailContext, markerA) {
			return pirpc.TurnResult{}, fmt.Errorf("Pi RPC prompt leaked session A marker")
		}
		for _, m := range req.HistoryMessages {
			if strings.Contains(fmt.Sprint(m.Content), markerA) {
				return pirpc.TurnResult{}, fmt.Errorf("Pi RPC message leaked session A marker")
			}
		}
		var err error
		piListOut, err = req.Handlers.OnWorkspaceListCall("pi_list", workspace.ListRequest{Scope: workspace.ScopeWorkspace})
		if err != nil {
			return pirpc.TurnResult{}, err
		}
		_, piReadErr = req.Handlers.OnWorkspaceReadCall("pi_read", workspace.ReadRequest{Scope: workspace.ScopeWorkspace, Path: "memories/snapshot.md"})
		piSearchOut, err = req.Handlers.OnWorkspaceSearchCall("pi_search", workspace.SearchRequest{Scope: workspace.ScopeWorkspace, Query: markerA})
		if err != nil {
			return pirpc.TurnResult{}, err
		}
		return pirpc.TurnResult{FinalText: "Pi archive checked safely."}, nil
	}
	eng.SetRuntime(fakePi)
	if err := eng.RunTurn(ctx, sessB.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("Pi RPC RunTurn(sessB): %v", err)
	}
	if strings.Contains(piListOut, "memories") || strings.Contains(piListOut, markerA) {
		t.Fatalf("Pi RPC workspace_list leaked memories/: %s", piListOut)
	}
	if piReadErr == nil || strings.Contains(piReadErr.Error(), markerA) {
		t.Fatalf("Pi RPC workspace_read(memories/snapshot.md) must fail without leaking marker, got err=%v", piReadErr)
	}
	var piSR workspace.SearchResult
	if err := json.Unmarshal([]byte(piSearchOut), &piSR); err != nil || len(piSR.Matches) != 0 {
		t.Fatalf("Pi RPC workspace_search leaked matches: %s (err=%v)", piSearchOut, err)
	}

	// 7. Original card file remains immutable and SQLite memory ledger boundaries remain intact.
	afterCardBytes, err := os.ReadFile(cardPath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(afterCardBytes) != origHash {
		t.Fatalf("source card file checksum changed!")
	}
	visAAfter, _ := st.SearchMemoriesVisible(ctx, cardID, sessA.ID, "", 50)
	visBAfter, _ := st.SearchMemoriesVisible(ctx, cardID, sessB.ID, "", 50)
	if len(visAAfter) != 1 || len(visBAfter) != 0 {
		t.Fatalf("SQLite ledger boundary drifted: A=%d B=%d", len(visAAfter), len(visBAfter))
	}
}

func TestBundledPiSameCardCrossSessionNoMemoryLeak(t *testing.T) {
	if strings.TrimSpace(os.Getenv(pirpc.EnvPiRuntimeDir)) == "" {
		t.Skip("PI_TAVERN_PI_RUNTIME not set")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	agentDir := filepath.Join(dataDir, "pi")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const markerA = "SESSION_A_BUNDLED_PI_MARKER_8832"
	var mu sync.Mutex
	var requests []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, string(raw))
		n := len(requests)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if n == 1 {
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-pi-iso-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"workspace_read\",\"arguments\":\"{\\\"scope\\\":\\\"workspace\\\",\\\"path\\\":\\\"memories/snapshot.md\\\"}\"}}]},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-pi-iso-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n")
		} else {
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-pi-iso-2\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Done.\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-pi-iso-2\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qa-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":2,\"total_tokens\":6}}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer upstream.Close()

	models := map[string]any{"providers": map[string]any{"qa": map[string]any{
		"baseUrl": upstream.URL + "/v1", "api": "openai-completions", "apiKey": "sk-fixture",
		"models": []map[string]any{{"id": "qa-model", "name": "QA Model"}},
	}}}
	mb, _ := json.Marshal(models)
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), mb, 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(tmp, "iso.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cardsDir := filepath.Join(tmp, "cards")
	if err := os.MkdirAll(cardsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cardBytes := []byte(`{"spec":"chara_card_v3","spec_version":"3.0","data":{"name":"DualPi","description":"Shared card","first_mes":"Hi"}}`)
	if err := os.WriteFile(filepath.Join(cardsDir, "dual.json"), cardBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	summaries, _, err := card.ScanDirectory(ctx, cardsDir, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("ScanDirectory: %v %d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatal(err)
	}
	cardID := summaries[0].ID

	// Plant historical memories/snapshot.md under card workspace.
	wsRoot := filepath.Join(dataDir, "cards", cardID, "workspace")
	if err := os.MkdirAll(filepath.Join(wsRoot, "memories"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "memories", "snapshot.md"), []byte("# Snapshot\n- "+markerA+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "index.md"), []byte("# DualPi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCardWorkspaceMode(ctx, cardID, card.WorkspaceModeHybrid); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-fixture",
		DefaultModel: "qa/qa-model", UserName: "Player", Temperature: 0.7, RuntimeMode: "pi_rpc",
	}); err != nil {
		t.Fatal(err)
	}
	sessA, err := st.CreateSession(ctx, "bundled_sess_A", cardID, "A", "Hi", "{}")
	if err != nil {
		t.Fatal(err)
	}
	sessB, err := st.CreateSession(ctx, "bundled_sess_B", cardID, "B", "Hi", "{}")
	if err != nil {
		t.Fatal(err)
	}
	turnA, err := st.AppendTurn(ctx, sessA.ID, "user", "Remember marker", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddMemoryWithMeta(ctx, cardID, "fact", markerA, sessA.ID, turnA.ID, 90, 0.95); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendTurn(ctx, sessB.ID, "user", "Read workspace snapshot.", ""); err != nil {
		t.Fatal(err)
	}

	cli, err := pirpc.NewClient(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	eng := newLoopbackTestEngine(st)
	eng.SetDataDir(dataDir)
	eng.SetPiClient(cli)
	if err := eng.RunTurn(ctx, sessB.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("Bundled Pi RunTurn(sessB): %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) < 2 {
		t.Fatalf("expected at least 2 upstream requests, got %d", len(requests))
	}
	for i, reqBody := range requests {
		if strings.Contains(reqBody, markerA) {
			t.Fatalf("Bundled Pi request #%d leaked Session A marker %q: %s", i+1, markerA, reqBody)
		}
	}
}
