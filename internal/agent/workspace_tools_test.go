package agent

import (
	"archive/zip"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/workspace"
)

func TestWorkspaceToolsDirectAndPiRPCParityAndGuards(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	eng := NewEngine(st)
	eng.SetDataDir(dataDir)

	// Prepare per-card workspace for card_alpha.
	wsDir := filepath.Join(dataDir, "cards", "card_alpha", "workspace")
	if err := os.MkdirAll(filepath.Join(wsDir, "world"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsDir, "private"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "world", "lore.md"), []byte("The lighthouse keeper holds the bronze key.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "private", "gm.md"), []byte("GM secret plot.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Prepare a .charx card with bundled text file.
	charxPath := filepath.Join(dataDir, "cards", "alpha.charx")
	cf, err := os.Create(charxPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(cf)
	for name, body := range map[string]string{
		"card.json":          `{"spec":"chara_card_v3","spec_version":"3.0","data":{"name":"Alpha","character_version":"1.0","description":"desc","first_mes":"hi"}}`,
		"docs/charx_note.md": "Bundled charx note: silver compass.\n",
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = cf.Close()

	pc, err := card.ParseFile(charxPath)
	if err != nil {
		t.Fatalf("ParseFile(.charx): %v", err)
	}

	ctx := context.Background()
	sessWS, err := st.CreateSession(ctx, "sess_ws", "card_alpha", "Alpha WS", "hi", "{}")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	tx, err := st.BeginTurnTransaction(ctx, sessWS.ID, "send", turnTxAllowedTools(nil))
	if err != nil {
		t.Fatalf("BeginTurnTransaction: %v", err)
	}
	txCtx := store.WithTurnTransaction(ctx, tx)

	// 1. Direct execution: workspace_list, workspace_read, workspace_search on per-card workspace.
	listOut, listTr, _ := eng.executeTool(txCtx, sessWS.ID, "card_alpha", pc, nil, 0, `{}`, "", "Player", toolCall{
		ID: "c1", Type: "function", Function: toolFunction{Name: toolWorkspaceList, Arguments: `{"scope":"workspace"}`},
	})
	if !strings.Contains(listOut, "world/lore.md") || strings.Contains(listOut, "private") {
		t.Fatalf("unexpected workspace_list output: %s", listOut)
	}
	if listTr.ToolName != toolWorkspaceList || strings.Contains(listTr.Detail, dataDir) {
		t.Fatalf("invalid workspace_list trace: %+v", listTr)
	}

	readOut, readTr, _ := eng.executeTool(txCtx, sessWS.ID, "card_alpha", pc, nil, 0, `{}`, "", "Player", toolCall{
		ID: "c2", Type: "function", Function: toolFunction{Name: toolWorkspaceRead, Arguments: `{"scope":"workspace","path":"world/lore.md"}`},
	})
	if !strings.Contains(readOut, "bronze key") {
		t.Fatalf("unexpected workspace_read output: %s", readOut)
	}
	if readTr.ToolName != toolWorkspaceRead || strings.Contains(readTr.Detail, dataDir) {
		t.Fatalf("invalid workspace_read trace: %+v", readTr)
	}

	searchOut, searchTr, _ := eng.executeTool(txCtx, sessWS.ID, "card_alpha", pc, nil, 0, `{}`, "", "Player", toolCall{
		ID: "c3", Type: "function", Function: toolFunction{Name: toolWorkspaceSearch, Arguments: `{"scope":"workspace","query":"bronze"}`},
	})
	if !strings.Contains(searchOut, "world/lore.md") || searchTr.ToolName != toolWorkspaceSearch {
		t.Fatalf("unexpected workspace_search output: %s trace=%+v", searchOut, searchTr)
	}

	// 2. .charx virtual root read (scope="card") without extracting files to disk.
	charxOut, _, _ := eng.executeTool(txCtx, sessWS.ID, "card_alpha", pc, nil, 0, `{}`, "", "Player", toolCall{
		ID: "c4", Type: "function", Function: toolFunction{Name: toolWorkspaceRead, Arguments: `{"scope":"card","path":"docs/charx_note.md"}`},
	})
	if !strings.Contains(charxOut, "silver compass") {
		t.Fatalf("unexpected charx workspace_read output: %s", charxOut)
	}

	// 3. strictView blocks all workspace tools fail-closed.
	strictCtx := context.WithValue(txCtx, strictTurnViewKey{}, &strictTurnView{viewID: "v1"})
	deniedOut, _, _ := eng.executeTool(strictCtx, sessWS.ID, "card_alpha", pc, nil, 0, `{}`, "", "Player", toolCall{
		ID: "c5", Type: "function", Function: toolFunction{Name: toolWorkspaceRead, Arguments: `{"scope":"workspace","path":"world/lore.md"}`},
	})
	if !strings.Contains(deniedOut, "严格视角模式禁用所有工具") {
		t.Fatalf("expected strictView denial, got: %s", deniedOut)
	}

	// 4. Mid-turn revocation blocks both workspace tools and post-revocation writes (update_vars).
	revoked := false
	revCtx := withTurnApprovalCheck(txCtx, func() error {
		if revoked {
			return os.ErrPermission
		}
		return nil
	})
	revoked = true
	revOut, _, nextVars := eng.executeTool(revCtx, sessWS.ID, "card_alpha", pc, nil, 0, `{"gold":10}`, "", "Player", toolCall{
		ID: "c6", Type: "function", Function: toolFunction{Name: toolUpdateVars, Arguments: `{"patch":{"gold":999}}`},
	})
	if !strings.Contains(revOut, "工具调用被拒绝") || nextVars != "" {
		t.Fatalf("expected post-revocation update_vars denial, got out=%q nextVars=%q", revOut, nextVars)
	}

	// 5. Pi RPC runner wires OnWorkspace*Call handlers and passes CardID/CardVersion/SessionID.
	fake := pirpc.NewFakeRuntime()
	var piReadResult string
	var piCardID, piCardVer, piSessionID string
	var emittedTraces []StreamEvent
	fake.RunTurnFn = func(ctx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
		piCardID = req.CardID
		piCardVer = req.CardVersion
		piSessionID = req.SessionID
		out, err := req.Handlers.OnWorkspaceReadCall("pi_c1", workspace.ReadRequest{
			Scope: workspace.ScopeCard,
			Path:  "docs/charx_note.md",
		})
		if err != nil {
			return pirpc.TurnResult{}, err
		}
		piReadResult = out
		return pirpc.TurnResult{FinalText: "Read complete."}, nil
	}
	eng.SetRuntime(fake)
	sess, err := st.CreateSession(ctx, "sess_pi", "card_alpha", "Alpha Pi", "hi", "{}")
	if err != nil {
		t.Fatalf("CreateSession(pi): %v", err)
	}
	txPi, err := st.BeginTurnTransaction(ctx, sess.ID, "send", turnTxAllowedTools(nil))
	if err != nil {
		t.Fatal(err)
	}
	varsJSON := `{}`
	varsDirty := false
	var traces []TraceRecord
	var finalBuf strings.Builder
	_, err = eng.runTurnViaPiRPC(
		store.WithTurnTransaction(ctx, txPi),
		store.AppSettings{UserName: "Player"},
		"test/model",
		sess,
		false,
		pc,
		nil,
		0,
		"sys",
		"",
		[]chatMsg{{Role: "system", Content: "sys"}, {Role: "user", Content: "check notes"}},
		&varsJSON,
		&varsDirty,
		&traces,
		&finalBuf,
		"check notes",
		"",
		nil,
		func(ev StreamEvent) {
			if ev.Type == "tool_trace" {
				emittedTraces = append(emittedTraces, ev)
			}
		},
	)
	if err != nil {
		t.Fatalf("runTurnViaPiRPC: %v", err)
	}
	if piCardID != "card_alpha" || piCardVer != "1.0" || piSessionID != sess.ID {
		t.Fatalf("Pi TurnRequest missing card scope metadata: card=%q ver=%q sess=%q", piCardID, piCardVer, piSessionID)
	}
	var parsed workspace.ReadResult
	if err := json.Unmarshal([]byte(piReadResult), &parsed); err != nil || !strings.Contains(parsed.Content, "silver compass") {
		t.Fatalf("Pi RPC workspace_read mismatch: err=%v raw=%q", err, piReadResult)
	}
	if len(emittedTraces) == 0 || emittedTraces[0].ToolName != toolWorkspaceRead {
		t.Fatalf("expected tool_trace event from Pi RPC workspace_read, got %+v", emittedTraces)
	}
}
