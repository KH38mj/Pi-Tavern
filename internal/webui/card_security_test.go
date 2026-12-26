package webui

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func testPNGCardBytes(t *testing.T, keyword, jsonPayload string) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	writeChunk := func(ctype string, data []byte) {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
		buf.Write(lenBuf[:])
		buf.WriteString(ctype)
		buf.Write(data)
		crc := crc32.NewIEEE()
		crc.Write([]byte(ctype))
		crc.Write(data)
		binary.BigEndian.PutUint32(lenBuf[:], crc.Sum32())
		buf.Write(lenBuf[:])
	}
	writeChunk("IHDR", []byte{0, 0, 0, 1, 0, 0, 0, 1, 8, 2, 0, 0, 0})
	b64 := base64.StdEncoding.EncodeToString([]byte(jsonPayload))
	txt := append([]byte(keyword), 0)
	txt = append(txt, []byte(b64)...)
	writeChunk("tEXt", txt)
	writeChunk("IEND", nil)
	return buf.Bytes()
}

func TestCardsScanRejectsUnapprovedAndSymlinkEscape(t *testing.T) {
	dataDir := t.TempDir()
	outsideDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(outsideDir, "canary.json"), []byte(`{"name":"Canary","first_mes":"Should not be scanned"}`), 0644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(dataDir, "pi-tavern.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: dataDir}))
	defer srv.Close()

	// 1. Scanning an unapproved outside directory must return 403 and not persist watched_dirs.
	body, _ := json.Marshal(map[string]string{"dir": outsideDir})
	resp, err := http.Post(srv.URL+"/api/cards/scan", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for unapproved dir scan, got %d", resp.StatusCode)
	}

	watched, err := st.ListWatchedDirs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(watched) != 0 {
		t.Fatalf("unapproved dir should not be persisted in watched_dirs, got %+v", watched)
	}

	cardsResp, err := http.Get(srv.URL + "/api/cards")
	if err != nil {
		t.Fatal(err)
	}
	defer cardsResp.Body.Close()
	var listPayload struct {
		Cards []card.CardSummary `json:"cards"`
	}
	if err := json.NewDecoder(cardsResp.Body).Decode(&listPayload); err != nil {
		t.Fatal(err)
	}
	if len(listPayload.Cards) != 0 {
		t.Fatalf("expected 0 cards indexed from unapproved dir, got %+v", listPayload.Cards)
	}

	// 2. Symlink inside managedCardsDir pointing outside must also return 403.
	managedDir := filepath.Join(dataDir, "cards")
	escapeLink := filepath.Join(managedDir, "escape")
	if err := os.Symlink(outsideDir, escapeLink); err == nil {
		body, _ = json.Marshal(map[string]string{"dir": escapeLink})
		sResp, err := http.Post(srv.URL+"/api/cards/scan", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		sResp.Body.Close()
		if sResp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for symlink escape scan, got %d", sResp.StatusCode)
		}
	}

	// 3. Scanning managedCardsDir itself is allowed.
	if err := os.WriteFile(filepath.Join(managedDir, "hero.json"), []byte(`{"name":"ManagedHero","first_mes":"Hello"}`), 0644); err != nil {
		t.Fatal(err)
	}
	body, _ = json.Marshal(map[string]string{"dir": managedDir})
	okResp, err := http.Post(srv.URL+"/api/cards/scan", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for managedCardsDir scan, got %d", okResp.StatusCode)
	}
}

func TestCardsAndDirsRedactHostPathsInHeadlessMode(t *testing.T) {
	dataDir := t.TempDir()
	watchedDir := t.TempDir()

	pngBytes := testPNGCardBytes(t, "chara", `{"name":"RedactedHero","first_mes":"Hi!"}`)
	cardPath := filepath.Join(watchedDir, "redacted.png")
	if err := os.WriteFile(cardPath, pngBytes, 0644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(dataDir, "pi-tavern.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Pre-register watchedDir (as if added in desktop mode earlier).
	if err := st.UpsertWatchedDir(context.Background(), watchedDir, 0); err != nil {
		t.Fatal(err)
	}

	// Headless mode: PickDirectory == nil
	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: dataDir}))
	defer srv.Close()

	// GET /api/cards/dirs must not expose full host filesystem paths in headless mode.
	dirsResp, err := http.Get(srv.URL + "/api/cards/dirs")
	if err != nil {
		t.Fatal(err)
	}
	var dirsPayload struct {
		Dirs []struct {
			ID        string `json:"id"`
			DirPath   string `json:"dirPath"`
			CardCount int    `json:"cardCount"`
		} `json:"dirs"`
		Detected   []string `json:"detected"`
		ManagedDir string   `json:"managedDir"`
	}
	if err := json.NewDecoder(dirsResp.Body).Decode(&dirsPayload); err != nil {
		t.Fatal(err)
	}
	dirsResp.Body.Close()

	if dirsPayload.ManagedDir != "" {
		t.Fatalf("expected empty managedDir in headless mode, got %q", dirsPayload.ManagedDir)
	}
	if len(dirsPayload.Detected) != 0 {
		t.Fatalf("expected empty detected dirs in headless mode, got %+v", dirsPayload.Detected)
	}
	if len(dirsPayload.Dirs) != 1 {
		t.Fatalf("expected 1 watched dir, got %+v", dirsPayload.Dirs)
	}
	dirEntry := dirsPayload.Dirs[0]
	if dirEntry.ID == "" {
		t.Fatal("expected non-empty opaque directory ID")
	}
	if strings.Contains(dirEntry.DirPath, watchedDir) || filepath.IsAbs(dirEntry.DirPath) {
		t.Fatalf("expected redacted dirPath in headless mode, got %q", dirEntry.DirPath)
	}

	// POST /api/cards/scan using opaque ID must succeed.
	scanBody, _ := json.Marshal(map[string]string{"id": dirEntry.ID})
	scanResp, err := http.Post(srv.URL+"/api/cards/scan", "application/json", bytes.NewReader(scanBody))
	if err != nil {
		t.Fatal(err)
	}
	scanResp.Body.Close()
	if scanResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 scanning watched dir by opaque ID, got %d", scanResp.StatusCode)
	}

	// GET /api/cards must redact absolute host path while keeping filename for .png avatar detection.
	cardsResp, err := http.Get(srv.URL + "/api/cards")
	if err != nil {
		t.Fatal(err)
	}
	var cardsPayload struct {
		Cards []card.CardSummary `json:"cards"`
	}
	if err := json.NewDecoder(cardsResp.Body).Decode(&cardsPayload); err != nil {
		t.Fatal(err)
	}
	cardsResp.Body.Close()
	if len(cardsPayload.Cards) != 1 {
		t.Fatalf("expected 1 card, got %+v", cardsPayload.Cards)
	}
	gotPath := cardsPayload.Cards[0].FilePath
	if filepath.IsAbs(gotPath) || strings.Contains(gotPath, watchedDir) {
		t.Fatalf("expected redacted filePath in GET /api/cards, got %q", gotPath)
	}
	if gotPath != "redacted.png" {
		t.Fatalf("expected basename redacted.png, got %q", gotPath)
	}

	// DELETE /api/cards/dirs?id=<opaque-id> must remove the watched dir.
	delReq, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/cards/dirs?id="+dirEntry.ID, nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 deleting watched dir by opaque ID, got %d", delResp.StatusCode)
	}
	remaining, err := st.ListWatchedDirs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 0 {
		t.Fatalf("expected 0 watched dirs after delete, got %+v", remaining)
	}
}

func TestCardAvatarEnforcesApprovedDirectory(t *testing.T) {
	dataDir := t.TempDir()
	outsideDir := t.TempDir()

	st, err := store.Open(filepath.Join(dataDir, "pi-tavern.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: dataDir}))
	defer srv.Close()

	pngBytes := testPNGCardBytes(t, "chara", `{"name":"AvatarCard","first_mes":"Hi"}`)

	// Approved PNG inside managedCardsDir -> 200
	managedPNG := filepath.Join(dataDir, "cards", "ok.png")
	if err := os.WriteFile(managedPNG, pngBytes, 0644); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertCardSummaries(context.Background(), []card.CardSummary{{
		ID:       "approved-card",
		FilePath: managedPNG,
		Kind:     card.KindCharacterCard,
		Name:     "Approved",
	}}); err != nil {
		t.Fatal(err)
	}

	// Unapproved PNG outside managedCardsDir / watched_dirs -> 403
	outsidePNG := filepath.Join(outsideDir, "secret.png")
	if err := os.WriteFile(outsidePNG, pngBytes, 0644); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertCardSummaries(context.Background(), []card.CardSummary{{
		ID:       "outside-card",
		FilePath: outsidePNG,
		Kind:     card.KindCharacterCard,
		Name:     "Outside",
	}}); err != nil {
		t.Fatal(err)
	}

	okResp, err := http.Get(srv.URL + "/api/cards/avatar?id=approved-card")
	if err != nil {
		t.Fatal(err)
	}
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for approved avatar, got %d", okResp.StatusCode)
	}

	forbidResp, err := http.Get(srv.URL + "/api/cards/avatar?id=outside-card")
	if err != nil {
		t.Fatal(err)
	}
	forbidResp.Body.Close()
	if forbidResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for outside avatar, got %d", forbidResp.StatusCode)
	}
}

func TestCardsUploadRejectsParserBombsAndAcceptsValidCard(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "pi-tavern.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: dataDir}))
	defer srv.Close()

	upload := func(filename string, content []byte) (int, []card.CardSummary) {
		t.Helper()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, err := mw.CreateFormFile("files", filename)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(content); err != nil {
			t.Fatal(err)
		}
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}
		resp, err := http.Post(srv.URL+"/api/cards/upload", mw.FormDataContentType(), &body)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			Count    int                `json:"count"`
			Imported []card.CardSummary `json:"imported"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out.Count, out.Imported
	}

	// 1. Forged 128 MiB tEXt PNG header
	var forged bytes.Buffer
	forged.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], 128<<20)
	forged.Write(lenBuf[:])
	forged.WriteString("tEXt")
	if count, _ := upload("forged.png", forged.Bytes()); count != 0 {
		t.Fatalf("expected count=0 for forged PNG upload, got %d", count)
	}

	// 2. zTXt decompression bomb (20 MiB)
	bombRaw := append(bytes.Repeat([]byte(" "), 20<<20), []byte(`{"name":"bomb","first_mes":"boom"}`)...)
	var zbuf bytes.Buffer
	zw, _ := zlib.NewWriterLevel(&zbuf, zlib.BestCompression)
	_, _ = zw.Write(bombRaw)
	_ = zw.Close()

	var zpng bytes.Buffer
	zpng.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	writeChunk := func(ctype string, data []byte) {
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
		zpng.Write(lenBuf[:])
		zpng.WriteString(ctype)
		zpng.Write(data)
		crc := crc32.NewIEEE()
		crc.Write([]byte(ctype))
		crc.Write(data)
		binary.BigEndian.PutUint32(lenBuf[:], crc.Sum32())
		zpng.Write(lenBuf[:])
	}
	writeChunk("IHDR", []byte{0, 0, 0, 1, 0, 0, 0, 1, 8, 2, 0, 0, 0})
	writeChunk("zTXt", append([]byte("chara\x00\x00"), zbuf.Bytes()...))
	writeChunk("IEND", nil)
	if count, _ := upload("ztxt_bomb.png", zpng.Bytes()); count != 0 {
		t.Fatalf("expected count=0 for zTXt bomb upload, got %d", count)
	}

	// 3. .charx decompression bomb (20 MiB)
	var charxBuf bytes.Buffer
	czw := zip.NewWriter(&charxBuf)
	cw, err := czw.Create("card.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cw.Write(bombRaw); err != nil {
		t.Fatal(err)
	}
	_ = czw.Close()
	if count, _ := upload("bomb.charx", charxBuf.Bytes()); count != 0 {
		t.Fatalf("expected count=0 for charx bomb upload, got %d", count)
	}

	// 4. Valid PNG card upload succeeds and redacts filePath
	validPNG := testPNGCardBytes(t, "chara", `{"name":"ValidUpload","first_mes":"Hello!"}`)
	count, imported := upload("valid.png", validPNG)
	if count != 1 || len(imported) != 1 || imported[0].Name != "ValidUpload" {
		t.Fatalf("expected valid PNG upload to succeed, got count=%d imported=%+v", count, imported)
	}
	if filepath.IsAbs(imported[0].FilePath) {
		t.Fatalf("expected redacted filePath in upload response, got %q", imported[0].FilePath)
	}
}

func TestNativePickDirectoryStillMountsArbitraryFolder(t *testing.T) {
	dataDir := t.TempDir()
	chosenDir := t.TempDir()

	pngBytes := testPNGCardBytes(t, "chara", `{"name":"PickerHero","first_mes":"Picked!"}`)
	cardPath := filepath.Join(chosenDir, "picker.png")
	if err := os.WriteFile(cardPath, pngBytes, 0644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(dataDir, "pi-tavern.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{
		DataDir:       dataDir,
		PickDirectory: func() (string, error) { return chosenDir, nil },
	}))
	defer srv.Close()

	pickResp, err := http.Post(srv.URL+"/api/cards/pick-dir", "application/json", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		t.Fatal(err)
	}
	var pickPayload struct {
		Dir     string          `json:"dir"`
		Indexed int             `json:"indexed"`
		Stats   *card.ScanStats `json:"stats"`
	}
	decodeErr := json.NewDecoder(pickResp.Body).Decode(&pickPayload)
	pickResp.Body.Close()
	if decodeErr != nil {
		t.Fatal(decodeErr)
	}
	if pickResp.StatusCode != http.StatusOK || pickPayload.Indexed != 1 {
		t.Fatalf("expected pick-dir to mount chosen folder, status=%d payload=%+v", pickResp.StatusCode, pickPayload)
	}

	// Card responses redact host paths in every mode; the local picker keeps full
	// folder labels in /api/cards/dirs so the desktop chip still shows where it points.
	cardsResp, err := http.Get(srv.URL + "/api/cards")
	if err != nil {
		t.Fatal(err)
	}
	var cardsPayload struct {
		Cards []card.CardSummary `json:"cards"`
	}
	if err := json.NewDecoder(cardsResp.Body).Decode(&cardsPayload); err != nil {
		cardsResp.Body.Close()
		t.Fatal(err)
	}
	cardsResp.Body.Close()
	if len(cardsPayload.Cards) != 1 || cardsPayload.Cards[0].Name != "PickerHero" {
		t.Fatalf("expected picked card indexed, got %+v", cardsPayload.Cards)
	}
	if cardsPayload.Cards[0].FilePath != "picker.png" {
		t.Fatalf("expected redacted filePath picker.png, got %q", cardsPayload.Cards[0].FilePath)
	}

	avatarResp, err := http.Get(srv.URL + "/api/cards/avatar?id=" + cardsPayload.Cards[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	avatarResp.Body.Close()
	if avatarResp.StatusCode != http.StatusOK {
		t.Fatalf("expected picked card avatar to load, got %d", avatarResp.StatusCode)
	}

	dirsResp, err := http.Get(srv.URL + "/api/cards/dirs")
	if err != nil {
		t.Fatal(err)
	}
	var dirsPayload struct {
		Dirs []struct {
			ID      string `json:"id"`
			DirPath string `json:"dirPath"`
		} `json:"dirs"`
	}
	if err := json.NewDecoder(dirsResp.Body).Decode(&dirsPayload); err != nil {
		dirsResp.Body.Close()
		t.Fatal(err)
	}
	dirsResp.Body.Close()
	if len(dirsPayload.Dirs) != 1 || !sameCanonicalPath(dirsPayload.Dirs[0].DirPath, chosenDir) {
		t.Fatalf("expected desktop dirs to keep chosen folder label %q, got %+v", chosenDir, dirsPayload.Dirs)
	}
	if dirsPayload.Dirs[0].ID == "" {
		t.Fatal("expected opaque id for picked folder")
	}
}

func TestManagedScanExcludesWorkspaceDocuments(t *testing.T) {
	data := t.TempDir()
	root := filepath.Join(data, "cards")
	for _, path := range []string{"normal.json", "a/workspace/nested/private.json"} {
		name := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(`{"name":"Fixture","first_mes":"Hello"}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.Open(filepath.Join(data, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	h := NewHandlerWithOptions(st, Options{DataDir: data})
	body, _ := json.Marshal(map[string]string{"dir": root})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/cards/scan", bytes.NewReader(body)))
	var result struct {
		Indexed int `json:"indexed"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Indexed != 1 {
		t.Fatalf("expected only normal.json, status=%d indexed=%d", w.Code, result.Indexed)
	}
}
