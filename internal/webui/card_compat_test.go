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

func uploadMultipartFiles(t *testing.T, url string, files map[string][]byte) []byte {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for name, content := range files {
		fw, err := mw.CreateFormFile("files", name)
		if err != nil {
			t.Fatalf("create form file: %v", err)
		}
		if _, err := fw.Write(content); err != nil {
			t.Fatalf("write form file: %v", err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	resp, err := http.Post(url+"/api/cards/upload", mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		t.Fatalf("read upload body: %v", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload status=%d body=%s", resp.StatusCode, string(raw))
	}
	return raw
}

func TestCardCompatReportCharxAvatarAndScanAPIs(t *testing.T) {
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

	// 1. POST /api/cards/upload with valid .charx + unsupported .txt -> returns compatibility + structured rejected.
	rawUpload := uploadMultipartFiles(t, ts.URL, map[string][]byte{
		"merchant.charx": charxBytes,
		"notes.txt":      []byte("not a card"),
	})
	if strings.Contains(string(rawUpload), dataDir) {
		t.Fatalf("upload response leaked host data dir: %s", string(rawUpload))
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
	if err := json.Unmarshal(rawUpload, &uploadRes); err != nil {
		t.Fatalf("decode uploadRes: %v", err)
	}
	if uploadRes.Count != 1 || len(uploadRes.Imported) != 1 {
		t.Fatalf("expected 1 imported card, got %+v", uploadRes)
	}
	if len(uploadRes.Rejected) != 1 || uploadRes.Rejected[0].Code != "unsupported_extension" {
		t.Fatalf("expected 1 structured rejection, got %+v", uploadRes.Rejected)
	}
	cardID := uploadRes.Imported[0].ID
	if uploadRes.Imported[0].FilePath != "merchant.charx" {
		t.Fatalf("expected redacted filePath merchant.charx, got %q", uploadRes.Imported[0].FilePath)
	}
	cardFilePath := filepath.Join(dataDir, "cards", "merchant.charx")
	origBytes, err := os.ReadFile(cardFilePath)
	if err != nil {
		t.Fatalf("read uploaded card file: %v", err)
	}
	origHash := sha256.Sum256(origBytes)

	comp := uploadRes.Imported[0].Compatibility
	if comp == nil || comp.Format != "charx" || !comp.HasEmbeddedAvatar || len(comp.DroppedAssets) != 1 || len(comp.UnknownExtensions) != 1 || len(comp.ScriptDiagnostics) == 0 {
		t.Fatalf("unexpected upload compatibility report: %+v", comp)
	}

	// 2. GET /api/cards/avatar serves embedded .charx avatar from the approved managed cards dir.
	avResp, err := http.Get(ts.URL + "/api/cards/avatar?id=" + cardID)
	if err != nil {
		t.Fatalf("get avatar: %v", err)
	}
	avBody, _ := io.ReadAll(avResp.Body)
	_ = avResp.Body.Close()
	if avResp.StatusCode != http.StatusOK || !strings.HasPrefix(avResp.Header.Get("Content-Type"), "image/png") || !bytes.Equal(avBody, avatarBytes) {
		t.Fatalf("unexpected .charx avatar response: status=%d ct=%q len=%d", avResp.StatusCode, avResp.Header.Get("Content-Type"), len(avBody))
	}

	// 3. GET /api/cards/detail reports hasAvatar=true and parse-time compatibility.
	detResp, err := http.Get(ts.URL + "/api/cards/detail?id=" + cardID)
	if err != nil {
		t.Fatalf("get detail: %v", err)
	}
	defer detResp.Body.Close()
	detRaw, _ := io.ReadAll(detResp.Body)
	if strings.Contains(string(detRaw), dataDir) {
		t.Fatalf("detail response leaked host data dir: %s", string(detRaw))
	}
	var detRes map[string]any
	_ = json.Unmarshal(detRaw, &detRes)
	if detRes["hasAvatar"] != true || detRes["compatibility"] == nil {
		t.Fatalf("unexpected detail response: %+v", detRes)
	}

	// 4. POST /api/cards/scan rejects an unapproved synthetic dir with 403 and indexes nothing.
	unapprovedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(unapprovedDir, "leak.charx"), charxBytes, 0o644); err != nil {
		t.Fatalf("write leak.charx: %v", err)
	}
	deniedBody := `{"dir":` + mustJSONString(unapprovedDir) + `}`
	deniedResp, err := http.Post(ts.URL+"/api/cards/scan", "application/json", strings.NewReader(deniedBody))
	if err != nil {
		t.Fatalf("denied scan: %v", err)
	}
	deniedResp.Body.Close()
	if deniedResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for unapproved scan dir, got %d", deniedResp.StatusCode)
	}
	watched, err := st.ListWatchedDirs(context.Background())
	if err != nil {
		t.Fatalf("list watched dirs: %v", err)
	}
	for _, d := range watched {
		if sameCanonicalPath(d.DirPath, unapprovedDir) {
			t.Fatalf("unapproved dir was persisted in watched_dirs: %+v", watched)
		}
	}

	// 5. POST /api/cards/scan on an explicitly approved synthetic watched dir returns reports without host paths.
	scanDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(scanDir, "scanned.charx"), charxBytes, 0o644); err != nil {
		t.Fatalf("write scanned.charx: %v", err)
	}
	if err := st.UpsertWatchedDir(context.Background(), scanDir, 0); err != nil {
		t.Fatalf("approve synthetic scan dir: %v", err)
	}
	scanBody := `{"dir":` + mustJSONString(scanDir) + `}`
	scanResp, err := http.Post(ts.URL+"/api/cards/scan", "application/json", strings.NewReader(scanBody))
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	defer scanResp.Body.Close()
	scanRaw, _ := io.ReadAll(scanResp.Body)
	if scanResp.StatusCode != http.StatusOK {
		t.Fatalf("scan status=%d body=%s", scanResp.StatusCode, string(scanRaw))
	}
	if strings.Contains(string(scanRaw), scanDir) || strings.Contains(string(scanRaw), unapprovedDir) {
		t.Fatalf("scan response leaked host path: %s", string(scanRaw))
	}
	var scanRes struct {
		Indexed int `json:"indexed"`
		Reports []struct {
			ID            string `json:"id"`
			Compatibility any    `json:"compatibility"`
		} `json:"reports"`
	}
	_ = json.Unmarshal(scanRaw, &scanRes)
	if scanRes.Indexed < 1 || len(scanRes.Reports) < 1 || scanRes.Reports[0].Compatibility == nil {
		t.Fatalf("expected compatibility reports in scan response: %+v", scanRes)
	}

	// Final guardrail: original .charx file on disk is 100% immutable.
	afterBytes, err := os.ReadFile(cardFilePath)
	if err != nil {
		t.Fatalf("read card file after operations: %v", err)
	}
	if sha256.Sum256(afterBytes) != origHash {
		t.Fatalf("source .charx card file checksum changed!")
	}
}

func TestCardCompatUploadRejectionReasonsNeverLeakPaths(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ts := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: dataDir}))
	t.Cleanup(ts.Close)

	// Corrupt .png triggers parser rejection; reason must be generic, never raw OS/parser errors.
	raw := uploadMultipartFiles(t, ts.URL, map[string][]byte{
		"broken.png": []byte("not a valid png card"),
	})
	if strings.Contains(string(raw), dataDir) || strings.Contains(string(raw), "cards") {
		t.Fatalf("upload rejection leaked host path: %s", string(raw))
	}
	var out struct {
		Count    int `json:"count"`
		Rejected []struct {
			Code   string `json:"code"`
			Reason string `json:"reason"`
		} `json:"rejected"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Count != 0 || len(out.Rejected) != 1 || out.Rejected[0].Code == "" || out.Rejected[0].Reason == "" {
		t.Fatalf("expected structured rejection, got %+v", out)
	}
	if strings.ContainsAny(out.Rejected[0].Reason, `/\:`) || strings.Contains(out.Rejected[0].Reason, "open ") {
		t.Fatalf("rejection reason looks like a raw error: %q", out.Rejected[0].Reason)
	}
}

func TestCardCompatCharxAvatarRejectsSVGAndSpoofedBytes(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ts := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: dataDir}))
	t.Cleanup(ts.Close)

	// Case 1: SVG avatar declared by card.json is never treated as an embedded raster avatar.
	svgCard := []byte(`{"spec":"chara_card_v3","spec_version":"3.0","data":{"name":"SvgCard","first_mes":"hi","assets":[{"type":"icon","uri":"embeded://assets/icon/main.svg","name":"main"}]}}`)
	svgCharx := buildTestCharxBytes(t, map[string][]byte{
		"card.json":            svgCard,
		"assets/icon/main.svg": []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
	})
	raw := uploadMultipartFiles(t, ts.URL, map[string][]byte{"svg.charx": svgCharx})
	var uploadRes struct {
		Imported []struct {
			ID            string `json:"id"`
			Compatibility struct {
				HasEmbeddedAvatar bool `json:"hasEmbeddedAvatar"`
			} `json:"compatibility"`
		} `json:"imported"`
		Rejected []struct {
			Code string `json:"code"`
		} `json:"rejected"`
	}
	if err := json.Unmarshal(raw, &uploadRes); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(uploadRes.Imported) == 1 {
		if uploadRes.Imported[0].Compatibility.HasEmbeddedAvatar {
			t.Fatalf("SVG entry must not be reported as embedded avatar")
		}
		avResp, err := http.Get(ts.URL + "/api/cards/avatar?id=" + uploadRes.Imported[0].ID)
		if err != nil {
			t.Fatalf("get svg avatar: %v", err)
		}
		avResp.Body.Close()
		if avResp.StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404 for SVG avatar, got %d", avResp.StatusCode)
		}
	} else if len(uploadRes.Rejected) == 0 {
		t.Fatalf("expected svg card to be imported (no safe avatar) or rejected, got %+v", uploadRes)
	}

	// Case 2: .png entry whose bytes are not a PNG must fail closed at avatar read time.
	spoofCard := []byte(`{"spec":"chara_card_v3","spec_version":"3.0","data":{"name":"SpoofCard","first_mes":"hi","assets":[{"type":"icon","uri":"embeded://assets/icon/main.png","name":"main"}]}}`)
	spoofCharx := buildTestCharxBytes(t, map[string][]byte{
		"card.json":            spoofCard,
		"assets/icon/main.png": []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
	})
	raw = uploadMultipartFiles(t, ts.URL, map[string][]byte{"spoof.charx": spoofCharx})
	var spoofRes struct {
		Imported []struct {
			ID string `json:"id"`
		} `json:"imported"`
		Rejected []struct {
			Code string `json:"code"`
		} `json:"rejected"`
	}
	if err := json.Unmarshal(raw, &spoofRes); err != nil {
		t.Fatalf("decode spoof: %v", err)
	}
	if len(spoofRes.Imported) == 1 {
		avResp, err := http.Get(ts.URL + "/api/cards/avatar?id=" + spoofRes.Imported[0].ID)
		if err != nil {
			t.Fatalf("get spoof avatar: %v", err)
		}
		avResp.Body.Close()
		if avResp.StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404 for spoofed png avatar bytes, got %d", avResp.StatusCode)
		}
	} else if len(spoofRes.Rejected) == 0 {
		t.Fatalf("expected spoofed charx to be imported or rejected, got %+v", spoofRes)
	}
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
