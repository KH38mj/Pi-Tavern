package webui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

func TestCardCompatReportCharxAvatarSidecarAndWorkspaceAPIs(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	h := NewHandlerWithOptions(st, Options{DataDir: dataDir})
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	avatarBytes := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("charx-avatar-img")...)
	cardJSON := []byte(`{
		"spec": "chara_card_v3",
		"spec_version": "3.0",
		"data": {
			"name": "CharxMerchant",
			"description": "A travelling merchant.",
			"first_mes": "Welcome!",
			"assets": [{"type":"icon","uri":"embeded://assets/icon/images/main.png","name":"main"}],
			"character_book": {
				"entries": [
					{"uid":1,"comment":"Market Rules","keys":["market"],"content":"All trades settle in silver.","constant":true,"enabled":true}
				]
			},
			"extensions": {
				"custom_unknown_ext": {"x": 1},
				"LittleWhiteBox": {"enabled": true}
			}
		}
	}`)
	charxBytes := buildTestCharxBytes(t, map[string][]byte{
		"card.json":                   cardJSON,
		"assets/icon/images/main.png": avatarBytes,
		"assets/audio/bgm.mp3":        []byte("fake-mp3"),
	})

	// 1. POST /api/cards/upload with valid .charx + unsupported .txt -> returns compatibility + structured rejected
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw1, _ := mw.CreateFormFile("files", "merchant.charx")
	_, _ = fw1.Write(charxBytes)
	fw2, _ := mw.CreateFormFile("files", "notes.txt")
	_, _ = fw2.Write([]byte("not a card"))
	_ = mw.Close()

	resp, err := http.Post(ts.URL+"/api/cards/upload", mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload status=%d", resp.StatusCode)
	}
	var uploadRes struct {
		Count    int `json:"count"`
		Imported []struct {
			ID            string `json:"id"`
			FilePath      string `json:"filePath"`
			Compatibility *struct {
				Format            string   `json:"format"`
				HasEmbeddedAvatar bool     `json:"hasEmbeddedAvatar"`
				UnknownExtensions []string `json:"unknownExtensions"`
				DroppedAssets     []any    `json:"droppedAssets"`
				ScriptDiagnostics []any    `json:"scriptDiagnostics"`
			} `json:"compatibility"`
		} `json:"imported"`
		Rejected []struct {
			Filename string `json:"filename"`
			Code     string `json:"code"`
			Reason   string `json:"reason"`
		} `json:"rejected"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&uploadRes); err != nil {
		t.Fatalf("decode uploadRes: %v", err)
	}
	if uploadRes.Count != 1 || len(uploadRes.Imported) != 1 {
		t.Fatalf("expected 1 imported card, got %+v", uploadRes)
	}
	if len(uploadRes.Rejected) != 1 || uploadRes.Rejected[0].Code != "unsupported_extension" {
		t.Fatalf("expected 1 structured rejection, got %+v", uploadRes.Rejected)
	}
	cardID := uploadRes.Imported[0].ID
	cardFilePath, err := st.GetCardPath(context.Background(), cardID)
	if err != nil {
		t.Fatalf("GetCardPath: %v", err)
	}
	origBytes, err := os.ReadFile(cardFilePath)
	if err != nil {
		t.Fatalf("read uploaded card file: %v", err)
	}
	origHash := sha256.Sum256(origBytes)

	comp := uploadRes.Imported[0].Compatibility
	if comp == nil || comp.Format != "charx" || !comp.HasEmbeddedAvatar || len(comp.DroppedAssets) != 1 || len(comp.UnknownExtensions) != 1 || len(comp.ScriptDiagnostics) == 0 {
		t.Fatalf("unexpected upload compatibility report: %+v", comp)
	}

	// 2. GET /api/cards/avatar serves embedded .charx avatar
	avResp, err := http.Get(ts.URL + "/api/cards/avatar?id=" + cardID)
	if err != nil {
		t.Fatalf("get avatar: %v", err)
	}
	avBody, _ := io.ReadAll(avResp.Body)
	_ = avResp.Body.Close()
	if avResp.StatusCode != http.StatusOK || !strings.HasPrefix(avResp.Header.Get("Content-Type"), "image/png") || !bytes.Equal(avBody, avatarBytes) {
		t.Fatalf("unexpected .charx avatar response: status=%d ct=%q len=%d", avResp.StatusCode, avResp.Header.Get("Content-Type"), len(avBody))
	}

	// 3. GET /api/cards/detail reports hasAvatar=true, compatibility, workspaceMode="legacy"
	detResp, err := http.Get(ts.URL + "/api/cards/detail?id=" + cardID)
	if err != nil {
		t.Fatalf("get detail: %v", err)
	}
	defer detResp.Body.Close()
	var detRes map[string]any
	_ = json.NewDecoder(detResp.Body).Decode(&detRes)
	if detRes["hasAvatar"] != true || detRes["workspaceMode"] != "legacy" || detRes["workspaceAvailable"] != false || detRes["compatibility"] == nil {
		t.Fatalf("unexpected detail response: %+v", detRes)
	}

	// 4. POST /api/cards/scan returns reports for an approved watched directory
	scanDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(scanDir, "scanned.charx"), charxBytes, 0o644); err != nil {
		t.Fatalf("write scanned.charx: %v", err)
	}
	if err := st.UpsertWatchedDir(context.Background(), scanDir, 0); err != nil {
		t.Fatalf("UpsertWatchedDir: %v", err)
	}
	scanBody := `{"dir":` + mustJSONString(scanDir) + `}`
	scanResp, err := http.Post(ts.URL+"/api/cards/scan", "application/json", strings.NewReader(scanBody))
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	defer scanResp.Body.Close()
	if scanResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(scanResp.Body)
		t.Fatalf("scan status=%d body=%s", scanResp.StatusCode, string(b))
	}
	var scanRes struct {
		Indexed int `json:"indexed"`
		Reports []struct {
			ID            string `json:"id"`
			Compatibility any    `json:"compatibility"`
		} `json:"reports"`
	}
	_ = json.NewDecoder(scanResp.Body).Decode(&scanRes)
	if scanRes.Indexed < 1 || len(scanRes.Reports) < 1 || scanRes.Reports[0].Compatibility == nil {
		t.Fatalf("expected compatibility reports in scan response: %+v", scanRes)
	}

	// 5. PUT /api/cards/sidecar rejects malformed manifest with fieldErrors, accepts valid manifest
	badSidecarReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/cards/sidecar", strings.NewReader(`{"cardId":"`+cardID+`","manifest":{"version":1,"rules":[{"id":"r1","kind":"eval_js"}]}}`))
	badSidecarResp, err := http.DefaultClient.Do(badSidecarReq)
	if err != nil {
		t.Fatalf("put bad sidecar: %v", err)
	}
	_ = badSidecarResp.Body.Close()
	if badSidecarResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed sidecar, got %d", badSidecarResp.StatusCode)
	}

	goodSidecarPayload := `{"cardId":"` + cardID + `","manifest":{"version":1,"rules":[{"id":"coins","kind":"item","subject":"coins","initialAmount":50}],"mirrors":[{"statPath":"stat_data.items.coins","primitive":"item","subject":"coins","field":"count"}]}}`
	goodSidecarReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/cards/sidecar", strings.NewReader(goodSidecarPayload))
	goodSidecarResp, err := http.DefaultClient.Do(goodSidecarReq)
	if err != nil {
		t.Fatalf("put good sidecar: %v", err)
	}
	_ = goodSidecarResp.Body.Close()
	if goodSidecarResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for valid sidecar, got %d", goodSidecarResp.StatusCode)
	}

	// Verify POST /api/sessions/vars rejects writes to world-owned stat_data path
	sess, err := st.CreateSession(context.Background(), "sess_own_1", cardID, "OwnTest", "Welcome!", "{}")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	varsResp, err := http.Post(ts.URL+"/api/sessions/vars", "application/json", strings.NewReader(`{"sessionId":"`+sess.ID+`","varsJson":"{\"stat_data\":{\"items\":{\"coins\":999}}}"}`))
	if err != nil {
		t.Fatalf("post vars: %v", err)
	}
	_ = varsResp.Body.Close()
	if varsResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for world-owned stat_data write via /api/sessions/vars, got %d", varsResp.StatusCode)
	}

	// 6. POST /api/cards/workspace/export + PUT /api/cards/workspace/mode + GET /api/cards/workspace
	expResp, err := http.Post(ts.URL+"/api/cards/workspace/export", "application/json", strings.NewReader(`{"cardId":"`+cardID+`"}`))
	if err != nil {
		t.Fatalf("export workspace: %v", err)
	}
	_ = expResp.Body.Close()
	if expResp.StatusCode != http.StatusOK {
		t.Fatalf("export workspace status=%d", expResp.StatusCode)
	}

	modeReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/cards/workspace/mode", strings.NewReader(`{"cardId":"`+cardID+`","mode":"workspace_first"}`))
	modeResp, err := http.DefaultClient.Do(modeReq)
	if err != nil {
		t.Fatalf("put workspace mode: %v", err)
	}
	_ = modeResp.Body.Close()
	if modeResp.StatusCode != http.StatusOK {
		t.Fatalf("put workspace mode status=%d", modeResp.StatusCode)
	}

	wsResp, err := http.Get(ts.URL + "/api/cards/workspace?id=" + cardID)
	if err != nil {
		t.Fatalf("get workspace: %v", err)
	}
	defer wsResp.Body.Close()
	var wsRes map[string]any
	_ = json.NewDecoder(wsResp.Body).Decode(&wsRes)
	if wsRes["mode"] != "workspace_first" || wsRes["available"] != true || wsRes["readOnly"] != true {
		t.Fatalf("unexpected workspace status: %+v", wsRes)
	}

	// Final guardrail: original .charx file on disk is 100% immutable!
	afterBytes, err := os.ReadFile(cardFilePath)
	if err != nil {
		t.Fatalf("read card file after operations: %v", err)
	}
	if sha256.Sum256(afterBytes) != origHash {
		t.Fatalf("source .charx card file checksum changed!")
	}
}

func TestCardWorkspaceExportRejectsMemorySnapshotsAndHidesHistoricalMemories(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	h := NewHandlerWithOptions(st, Options{DataDir: dataDir})
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	cardJSON := []byte(`{
		"spec": "chara_card_v2",
		"spec_version": "2.0",
		"data": {
			"name": "DualSaveCard",
			"description": "Shared card for sessions A and B.",
			"first_mes": "Welcome!",
			"character_book": {
				"entries": [
					{"uid":1,"comment":"Harbor Lore","keys":["harbor"],"content":"The harbor bell tolls at dusk.","constant":false,"enabled":true}
				]
			}
		}
	}`)
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("files", "dual.json")
	_, _ = fw.Write(cardJSON)
	_ = mw.Close()

	upResp, err := http.Post(ts.URL+"/api/cards/upload", mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	defer upResp.Body.Close()
	var upRes struct {
		Imported []struct {
			ID string `json:"id"`
		} `json:"imported"`
	}
	if err := json.NewDecoder(upResp.Body).Decode(&upRes); err != nil || len(upRes.Imported) != 1 {
		t.Fatalf("decode upload: err=%v res=%+v", err, upRes)
	}
	cardID := upRes.Imported[0].ID
	cardFilePath, err := st.GetCardPath(ctx, cardID)
	if err != nil {
		t.Fatalf("GetCardPath: %v", err)
	}
	origBytes, err := os.ReadFile(cardFilePath)
	if err != nil {
		t.Fatalf("read card file: %v", err)
	}
	origHash := sha256.Sum256(origBytes)

	// Same card, two independent sessions A and B.
	sessA, err := st.CreateSession(ctx, "sess_iso_A", cardID, "Save A", "Welcome!", "{}")
	if err != nil {
		t.Fatalf("CreateSession A: %v", err)
	}
	sessB, err := st.CreateSession(ctx, "sess_iso_B", cardID, "Save B", "Welcome!", "{}")
	if err != nil {
		t.Fatalf("CreateSession B: %v", err)
	}

	const markerA = "SESSION_A_FLOOR_SECRET_7741"
	turnA, err := st.AppendTurn(ctx, sessA.ID, "user", "Remember the secret vault code.", "")
	if err != nil {
		t.Fatalf("AppendTurn A: %v", err)
	}
	if _, err := st.AddMemoryWithMeta(ctx, cardID, "fact", "Vault code: "+markerA, sessA.ID, turnA.ID, 90, 0.95); err != nil {
		t.Fatalf("AddMemoryWithMeta A: %v", err)
	}

	visA, err := st.SearchMemoriesVisible(ctx, cardID, sessA.ID, "", 50)
	if err != nil || len(visA) != 1 || !strings.Contains(visA[0].Content, markerA) {
		t.Fatalf("expected 1 visible memory in session A, got err=%v items=%+v", err, visA)
	}
	visB, err := st.SearchMemoriesVisible(ctx, cardID, sessB.ID, "", 50)
	if err != nil || len(visB) != 0 {
		t.Fatalf("expected 0 visible memories in session B, got err=%v items=%+v", err, visB)
	}

	// 1. Export with includeMemories=true must be rejected (400) and never write memories/snapshot.*.
	badExpResp, err := http.Post(ts.URL+"/api/cards/workspace/export", "application/json", strings.NewReader(`{"cardId":"`+cardID+`","includeMemories":true,"sessionId":"`+sessA.ID+`"}`))
	if err != nil {
		t.Fatalf("export includeMemories: %v", err)
	}
	_ = badExpResp.Body.Close()
	if badExpResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when includeMemories=true, got %d", badExpResp.StatusCode)
	}
	wsRoot := filepath.Join(dataDir, "cards", cardID, "workspace")
	if _, err := os.Stat(filepath.Join(wsRoot, "memories", "snapshot.md")); !os.IsNotExist(err) {
		t.Fatalf("memories/snapshot.md must not be created when includeMemories=true is rejected")
	}

	// 2. Historical already-exported memories/snapshot.{md,json} (or same-named user files) on disk must not appear in GET /api/cards/workspace.
	if err := os.MkdirAll(filepath.Join(wsRoot, "memories"), 0o755); err != nil {
		t.Fatal(err)
	}
	origSnapshotMD := []byte("# Snapshot\n- " + markerA + "\n")
	origSnapshotJSON := []byte(`[{"content":"` + markerA + `"}]`)
	if err := os.WriteFile(filepath.Join(wsRoot, "memories", "snapshot.md"), origSnapshotMD, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "memories", "snapshot.json"), origSnapshotJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	wsResp, err := http.Get(ts.URL + "/api/cards/workspace?id=" + cardID)
	if err != nil {
		t.Fatalf("get workspace: %v", err)
	}
	var wsRes struct {
		Available bool `json:"available"`
		Files     []struct {
			Path string `json:"path"`
		} `json:"files"`
	}
	_ = json.NewDecoder(wsResp.Body).Decode(&wsRes)
	_ = wsResp.Body.Close()
	if wsRes.Available {
		t.Fatalf("workspace containing only historical memories/ must not report available=true")
	}
	for _, f := range wsRes.Files {
		if strings.HasPrefix(f.Path, "memories") {
			t.Fatalf("GET /api/cards/workspace leaked memories entry: %+v", f)
		}
	}

	// 3. Valid static export (including repeated exports) is strictly non-destructive:
	// it preserves existing memories/snapshot.{md,json} byte-for-byte on disk while keeping them
	// invisible to GET /api/cards/workspace, and preserves original card + SQLite ledger.
	for attempt := 1; attempt <= 2; attempt++ {
		okExpResp, err := http.Post(ts.URL+"/api/cards/workspace/export", "application/json", strings.NewReader(`{"cardId":"`+cardID+`"}`))
		if err != nil {
			t.Fatalf("attempt %d export workspace: %v", attempt, err)
		}
		_ = okExpResp.Body.Close()
		if okExpResp.StatusCode != http.StatusOK {
			t.Fatalf("attempt %d expected 200 for static export, got %d", attempt, okExpResp.StatusCode)
		}
		gotMD, err := os.ReadFile(filepath.Join(wsRoot, "memories", "snapshot.md"))
		if err != nil || !bytes.Equal(gotMD, origSnapshotMD) {
			t.Fatalf("attempt %d expected static export to preserve memories/snapshot.md byte-for-byte, err=%v got=%q", attempt, err, gotMD)
		}
		gotJSON, err := os.ReadFile(filepath.Join(wsRoot, "memories", "snapshot.json"))
		if err != nil || !bytes.Equal(gotJSON, origSnapshotJSON) {
			t.Fatalf("attempt %d expected static export to preserve memories/snapshot.json byte-for-byte, err=%v got=%q", attempt, err, gotJSON)
		}
		wsAfterResp, err := http.Get(ts.URL + "/api/cards/workspace?id=" + cardID)
		if err != nil {
			t.Fatalf("attempt %d get workspace after export: %v", attempt, err)
		}
		var wsAfter struct {
			Available bool `json:"available"`
			Files     []struct {
				Path string `json:"path"`
			} `json:"files"`
		}
		_ = json.NewDecoder(wsAfterResp.Body).Decode(&wsAfter)
		_ = wsAfterResp.Body.Close()
		if !wsAfter.Available {
			t.Fatalf("attempt %d expected workspace available=true after static export", attempt)
		}
		for _, f := range wsAfter.Files {
			if strings.HasPrefix(f.Path, "memories") {
				t.Fatalf("attempt %d GET /api/cards/workspace leaked memories entry after export: %+v", attempt, f)
			}
		}
	}

	// Original card file immutable & SQLite memory ledger untouched.
	afterBytes, err := os.ReadFile(cardFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(afterBytes) != origHash {
		t.Fatalf("source card file checksum changed!")
	}
	visAAfter, _ := st.SearchMemoriesVisible(ctx, cardID, sessA.ID, "", 50)
	visBAfter, _ := st.SearchMemoriesVisible(ctx, cardID, sessB.ID, "", 50)
	if len(visAAfter) != 1 || len(visBAfter) != 0 {
		t.Fatalf("SQLite ledger boundary drifted: A=%d B=%d", len(visAAfter), len(visBAfter))
	}
}

func TestSidecarOwnershipPinnedPerSessionAcrossUpdateForkPromoteRestartAndCorrupt(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "test.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	h := NewHandlerWithOptions(st, Options{DataDir: dataDir})
	ts := httptest.NewServer(h)

	// Upload a card via HTTP.
	cardJSON := []byte(`{
		"spec": "chara_card_v2",
		"spec_version": "2.0",
		"data": {
			"name": "PinnedMerchant",
			"description": "Tests session-pinned sidecar ownership.",
			"first_mes": "Welcome!"
		}
	}`)
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("files", "merchant.json")
	_, _ = fw.Write(cardJSON)
	_ = mw.Close()
	upResp, err := http.Post(ts.URL+"/api/cards/upload", mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	var upRes struct {
		Imported []struct {
			ID string `json:"id"`
		} `json:"imported"`
	}
	_ = json.NewDecoder(upResp.Body).Decode(&upRes)
	_ = upResp.Body.Close()
	if upResp.StatusCode != http.StatusOK || len(upRes.Imported) != 1 {
		t.Fatalf("upload failed: status=%d res=%+v", upResp.StatusCode, upRes)
	}
	cardID := upRes.Imported[0].ID

	putSidecar := func(baseURL, manifestJSON string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPut, baseURL+"/api/cards/sidecar", strings.NewReader(`{"cardId":"`+cardID+`","manifest":`+manifestJSON+`}`))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("PUT sidecar: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("PUT sidecar status=%d body=%s", resp.StatusCode, string(b))
		}
	}
	postVars := func(baseURL, sid, varsJSON string) (int, string) {
		t.Helper()
		payload, _ := json.Marshal(map[string]string{
			"sessionId": sid,
			"varsJson":  varsJSON,
		})
		resp, err := http.Post(baseURL+"/api/sessions/vars", "application/json", bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("POST /api/sessions/vars: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(b)
	}

	// 1. PUT sidecar declaring stat_data.items.coins, then create old session S, fork F, and ephemeral session E.
	putSidecar(ts.URL, `{"version":1,"rules":[{"id":"coins","kind":"item","subject":"coins","initialAmount":50}],"mirrors":[{"statPath":"stat_data.items.coins","primitive":"item","subject":"coins","field":"count"}]}`)
	sessOld, err := st.CreateSession(ctx, "sess_old", cardID, "Old", "Welcome!", `{}`)
	if err != nil {
		t.Fatalf("CreateSession old: %v", err)
	}
	sessFork, err := st.ForkSession(ctx, "sess_fork", sessOld.ID, 0)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	sessEph, err := st.CreateEphemeralSession(ctx, store.EphemeralPrefix+"pin", cardID, "PinnedMerchant", "Eph", "Welcome!", `{}`, "")
	if err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}

	if code, body := postVars(ts.URL, sessOld.ID, `{"stat_data":{"items":{"coins":999}}}`); code != http.StatusForbidden {
		t.Fatalf("expected 403 for coins on old session, got %d body=%s", code, body)
	}
	if code, body := postVars(ts.URL, sessEph.ID, `{"stat_data":{"items":{"coins":999}}}`); code != http.StatusForbidden {
		t.Fatalf("expected 403 for coins on ephemeral session, got %d body=%s", code, body)
	}

	// 2. PUT sidecar replacing coins with gems.
	putSidecar(ts.URL, `{"version":1,"rules":[{"id":"gems","kind":"item","subject":"gems","initialAmount":5}],"mirrors":[{"statPath":"stat_data.items.gems","primitive":"item","subject":"gems","field":"count"}]}`)

	// Promote ephemeral session AFTER sidecar update -> promoted session must retain coins ownership, not gems.
	sessPromoted, _, err := st.PromoteSession(ctx, sessEph.ID, "sess_promoted", "Promoted")
	if err != nil {
		t.Fatalf("PromoteEphemeralSession: %v", err)
	}
	// Create new session AFTER sidecar update -> pins gems, not coins.
	sessNew, err := st.CreateSession(ctx, "sess_new", cardID, "New", "Welcome!", `{}`)
	if err != nil {
		t.Fatalf("CreateSession new: %v", err)
	}

	// 3. Re-send exact same coins=999 write to old session S, fork F, promoted P -> MUST STILL BE 403 and NOT persisted!
	for _, sid := range []string{sessOld.ID, sessFork.ID, sessPromoted.ID} {
		if code, body := postVars(ts.URL, sid, `{"stat_data":{"items":{"coins":999}}}`); code != http.StatusForbidden {
			t.Fatalf("session %s must STILL return 403 for coins after sidecar changed to gems, got %d body=%s", sid, code, body)
		}
		got, err := st.GetSession(ctx, sid)
		if err != nil {
			t.Fatalf("GetSession(%s): %v", sid, err)
		}
		if strings.Contains(got.VarsJSON, "999") {
			t.Fatalf("session %s must not persist coins=999, got vars=%s", sid, got.VarsJSON)
		}
	}

	// 4. Close server + DB and reopen (simulate restart), then verify all sessions retain pinned ownership.
	ts.Close()
	if err := st.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	ts2 := httptest.NewServer(NewHandlerWithOptions(st2, Options{DataDir: dataDir}))
	t.Cleanup(ts2.Close)

	for _, sid := range []string{sessOld.ID, sessFork.ID, sessPromoted.ID} {
		if code, body := postVars(ts2.URL, sid, `{"stat_data":{"items":{"coins":999}}}`); code != http.StatusForbidden {
			t.Fatalf("after restart, session %s must still reject coins with 403, got %d body=%s", sid, code, body)
		}
		if code, body := postVars(ts2.URL, sid, `{"stat_data":{"items":{"gems":42}}}`); code != http.StatusOK {
			t.Fatalf("after restart, session %s should allow unowned gems, got %d body=%s", sid, code, body)
		}
	}
	if code, body := postVars(ts2.URL, sessNew.ID, `{"stat_data":{"items":{"gems":999}}}`); code != http.StatusForbidden {
		t.Fatalf("after restart, new session must reject gems with 403, got %d body=%s", code, body)
	}
	if code, body := postVars(ts2.URL, sessNew.ID, `{"stat_data":{"items":{"coins":123}}}`); code != http.StatusOK {
		t.Fatalf("after restart, new session should allow unowned coins, got %d body=%s", code, body)
	}

	// 5. Corrupt world_spec_json in SQLite must fail closed (500, NOT 200, and sanitized without host paths).
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	if _, err := rawDB.Exec(`UPDATE sessions SET world_spec_json = ? WHERE id = ?`, `{"version":1,"bindings":[`, sessOld.ID); err != nil {
		t.Fatalf("corrupt world_spec_json: %v", err)
	}
	if code, body := postVars(ts2.URL, sessOld.ID, `{"stat_data":{"mood":"ok"}}`); code != http.StatusInternalServerError {
		t.Fatalf("corrupt world_spec_json must fail closed with 500, got %d body=%s", code, body)
	} else if strings.Contains(body, dataDir) {
		t.Fatalf("error response leaked host path: %s", body)
	}

	// 6. Corrupt sidecar file on disk must fail closed on new session creation and sanitize GET /api/cards/sidecar error.
	sidecarPath, err := world.SidecarManifestPath(dataDir, cardID)
	if err != nil {
		t.Fatalf("SidecarManifestPath: %v", err)
	}
	if err := os.WriteFile(sidecarPath, []byte(`{corrupt-json`), 0o600); err != nil {
		t.Fatalf("write corrupt sidecar: %v", err)
	}
	if _, err := st2.CreateSession(ctx, "sess_corrupt_sidecar", cardID, "Corrupt", "hi", `{}`); err == nil {
		t.Fatalf("CreateSession must fail closed when sidecar manifest on disk is corrupt")
	}
	getSidecarResp, err := http.Get(ts2.URL + "/api/cards/sidecar?id=" + cardID)
	if err != nil {
		t.Fatalf("GET corrupt sidecar: %v", err)
	}
	getSidecarBody, _ := io.ReadAll(getSidecarResp.Body)
	_ = getSidecarResp.Body.Close()
	if getSidecarResp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 for corrupt sidecar GET, got %d body=%s", getSidecarResp.StatusCode, string(getSidecarBody))
	}
	if strings.Contains(string(getSidecarBody), dataDir) || strings.Contains(string(getSidecarBody), sidecarPath) {
		t.Fatalf("GET /api/cards/sidecar error leaked host path: %s", string(getSidecarBody))
	}
}

func TestWorkspaceExportConflictProtectionAndPathSanitizationHTTP(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ts := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: dataDir}))
	t.Cleanup(ts.Close)

	cardJSON := []byte(`{
		"spec": "chara_card_v2",
		"spec_version": "2.0",
		"data": {
			"name": "SafeExporter",
			"description": "Tests non-destructive preflight export and path sanitization.",
			"first_mes": "Hello!",
			"character_book": {
				"entries": [
					{"uid":1,"comment":"Town Ledger","keys":["town"],"content":"Ledger entry.","constant":true,"enabled":true}
				]
			}
		}
	}`)
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("files", "exporter.json")
	_, _ = fw.Write(cardJSON)
	_ = mw.Close()
	upResp, err := http.Post(ts.URL+"/api/cards/upload", mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	var upRes struct {
		Imported []struct {
			ID string `json:"id"`
		} `json:"imported"`
	}
	_ = json.NewDecoder(upResp.Body).Decode(&upRes)
	_ = upResp.Body.Close()
	cardID := upRes.Imported[0].ID

	// Save a valid sidecar so sidecar/world_rules.json is also part of export targets.
	putReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/cards/sidecar", strings.NewReader(`{"cardId":"`+cardID+`","manifest":{"version":1,"rules":[{"id":"coins","kind":"item","subject":"coins","initialAmount":10}]}}`))
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatalf("PUT sidecar: %v", err)
	}
	_ = putResp.Body.Close()

	wsRoot, err := card.WorkspaceDir(dataDir, cardID)
	if err != nil {
		t.Fatalf("WorkspaceDir: %v", err)
	}

	// 1. Pre-populate handwritten index.md before first export -> MUST return 409, preserve index.md byte-for-byte, and write zero other files (no half-export).
	handwrittenIndex := []byte("# Handwritten Notes\r\nMy own index before first export.\n")
	if err := os.MkdirAll(wsRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "index.md"), handwrittenIndex, 0o644); err != nil {
		t.Fatal(err)
	}
	conflictResp, err := http.Post(ts.URL+"/api/cards/workspace/export", "application/json", strings.NewReader(`{"cardId":"`+cardID+`"}`))
	if err != nil {
		t.Fatalf("export with conflict: %v", err)
	}
	conflictBody, _ := io.ReadAll(conflictResp.Body)
	_ = conflictResp.Body.Close()
	if conflictResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for pre-existing handwritten index.md, got %d body=%s", conflictResp.StatusCode, string(conflictBody))
	}
	if strings.Contains(string(conflictBody), dataDir) {
		t.Fatalf("409 conflict response leaked host path: %s", string(conflictBody))
	}
	var conflictJSON struct {
		Error     string   `json:"error"`
		Conflicts []string `json:"conflicts"`
	}
	if err := json.Unmarshal(conflictBody, &conflictJSON); err != nil {
		t.Fatalf("decode conflict response: %v", err)
	}
	if conflictJSON.Error != "workspace_export_conflict" || len(conflictJSON.Conflicts) != 1 || conflictJSON.Conflicts[0] != "index.md" {
		t.Fatalf("unexpected conflict JSON: %+v", conflictJSON)
	}
	if got, err := os.ReadFile(filepath.Join(wsRoot, "index.md")); err != nil || !bytes.Equal(got, handwrittenIndex) {
		t.Fatalf("handwritten index.md was overwritten on conflict: err=%v got=%q", err, got)
	}
	if _, err := os.Stat(filepath.Join(wsRoot, "world", "entries.json")); !os.IsNotExist(err) {
		t.Fatalf("half-export created world/entries.json despite index.md conflict")
	}

	// 2. Remove handwritten index.md -> first export and repeat export succeed, and workspaceDir is strictly relative (sanitized).
	if err := os.Remove(filepath.Join(wsRoot, "index.md")); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		okResp, err := http.Post(ts.URL+"/api/cards/workspace/export", "application/json", strings.NewReader(`{"cardId":"`+cardID+`"}`))
		if err != nil {
			t.Fatalf("attempt %d export: %v", attempt, err)
		}
		okBody, _ := io.ReadAll(okResp.Body)
		_ = okResp.Body.Close()
		if okResp.StatusCode != http.StatusOK {
			t.Fatalf("attempt %d expected 200, got %d body=%s", attempt, okResp.StatusCode, string(okBody))
		}
		if strings.Contains(string(okBody), dataDir) {
			t.Fatalf("attempt %d success response leaked host dataDir: %s", attempt, string(okBody))
		}
		var okJSON struct {
			Export struct {
				WorkspaceDir string `json:"workspaceDir"`
			} `json:"export"`
		}
		if err := json.Unmarshal(okBody, &okJSON); err != nil {
			t.Fatalf("decode export ok response: %v", err)
		}
		if filepath.IsAbs(okJSON.Export.WorkspaceDir) || okJSON.Export.WorkspaceDir != "cards/"+cardID+"/workspace" {
			t.Fatalf("attempt %d expected relative workspaceDir, got %q", attempt, okJSON.Export.WorkspaceDir)
		}
	}

	// 3. User modifies exported world/entries.json -> subsequent export returns 409 and preserves user edit byte-for-byte.
	userEntries := []byte(`[{"note":"user edited entries"}]`)
	if err := os.WriteFile(filepath.Join(wsRoot, "world", "entries.json"), userEntries, 0o644); err != nil {
		t.Fatal(err)
	}
	modResp, err := http.Post(ts.URL+"/api/cards/workspace/export", "application/json", strings.NewReader(`{"cardId":"`+cardID+`"}`))
	if err != nil {
		t.Fatalf("export after user edit: %v", err)
	}
	modBody, _ := io.ReadAll(modResp.Body)
	_ = modResp.Body.Close()
	if modResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 after user edited world/entries.json, got %d body=%s", modResp.StatusCode, string(modBody))
	}
	if strings.Contains(string(modBody), dataDir) {
		t.Fatalf("409 response leaked host path: %s", string(modBody))
	}
	if got, err := os.ReadFile(filepath.Join(wsRoot, "world", "entries.json")); err != nil || !bytes.Equal(got, userEntries) {
		t.Fatalf("user-edited world/entries.json was overwritten: err=%v got=%q", err, got)
	}

	// 4. Error path sanitization: remove source card file on disk -> export returns 500 without leaking host filePath/dataDir.
	cardPath, err := st.GetCardPath(ctx, cardID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cardPath); err != nil {
		t.Fatal(err)
	}
	errResp, err := http.Post(ts.URL+"/api/cards/workspace/export", "application/json", strings.NewReader(`{"cardId":"`+cardID+`"}`))
	if err != nil {
		t.Fatalf("export missing card file: %v", err)
	}
	errBody, _ := io.ReadAll(errResp.Body)
	_ = errResp.Body.Close()
	if errResp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 for missing source card file, got %d body=%s", errResp.StatusCode, string(errBody))
	}
	if strings.Contains(string(errBody), dataDir) || strings.Contains(string(errBody), cardPath) {
		t.Fatalf("500 error response leaked host path: %s", string(errBody))
	}
}
