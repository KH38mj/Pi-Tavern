package webui

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func buildTestCharxBytes(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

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
	cardFilePath := uploadRes.Imported[0].FilePath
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

	// 4. POST /api/cards/scan returns reports for a scanned directory
	scanDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(scanDir, "scanned.charx"), charxBytes, 0o644); err != nil {
		t.Fatalf("write scanned.charx: %v", err)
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

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
