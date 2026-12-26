package card

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/workspace"
)

// CharxEntry describes a safe relative file bundled inside a .charx archive.
type CharxEntry struct {
	Path           string `json:"path"`
	Size           uint64 `json:"size"`
	CompressedSize uint64 `json:"compressedSize,omitempty"`
}

const (
	maxCharxCompressionRatio = 100
	charxRatioCheckMinBytes  = 64 * 1024
	// maxCharxSkippedRecords bounds how many over-limit entries are itemized in
	// the compatibility report; the rest are summarized in one warning.
	maxCharxSkippedRecords = 4
)

// charxInspection holds bounded single-pass findings from a .charx archive.
type charxInspection struct {
	CardJSON    []byte
	Entries     []CharxEntry
	AvatarPath  string
	AvatarBytes []byte
	Assets      []CharxAssetEntry
	Dropped     []CharxAssetEntry
	LimitWarned bool
	Warnings    []string
}

func normalizeCharxEntryPath(name string) (string, bool) {
	norm, err := workspace.ValidateVirtualPath(name)
	if err != nil {
		return "", false
	}
	return norm, true
}

func classifyMediaCategory(entryPath string) string {
	ext := strings.ToLower(path.Ext(entryPath))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".avif", ".bmp", ".svg":
		return "image"
	case ".mp3", ".wav", ".ogg", ".flac", ".m4a", ".aac", ".opus":
		return "audio"
	case ".js", ".mjs", ".cjs", ".ts", ".lua", ".py":
		return "script"
	case ".json", ".yaml", ".yml", ".toml", ".xml", ".csv":
		return "data"
	case ".md", ".txt", ".html", ".htm", ".css":
		return "document"
	default:
		return "other"
	}
}

// isSafeAvatarFormat limits embedded avatars to raster formats that browsers
// render without script execution. SVG and unknown types are never served.
func isSafeAvatarFormat(entryPath string) bool {
	return avatarContentTypeForPath(entryPath) != ""
}

func avatarContentTypeForPath(entryPath string) string {
	switch strings.ToLower(path.Ext(entryPath)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	default:
		return ""
	}
}

func avatarBytesMatchFormat(entryPath string, raw []byte) bool {
	ct := avatarContentTypeForPath(entryPath)
	if ct == "" || len(raw) == 0 {
		return false
	}
	return strings.HasPrefix(http.DetectContentType(raw), ct)
}

// resolveDeclaredCharxAvatar inspects card.json CCv3 data.assets for an embedded icon/main asset path.
func resolveDeclaredCharxAvatar(cardJSON []byte) string {
	var root struct {
		Data struct {
			Assets []struct {
				Type string `json:"type"`
				URI  string `json:"uri"`
				Name string `json:"name"`
			} `json:"assets"`
		} `json:"data"`
	}
	if json.Unmarshal(cardJSON, &root) != nil {
		return ""
	}
	var fallback string
	for _, a := range root.Data.Assets {
		uri := strings.TrimSpace(a.URI)
		if uri == "" {
			continue
		}
		var rel string
		switch {
		case strings.HasPrefix(uri, "embeded://"):
			rel = strings.TrimPrefix(uri, "embeded://")
		case strings.HasPrefix(uri, "embedded://"):
			rel = strings.TrimPrefix(uri, "embedded://")
		default:
			continue
		}
		norm, ok := normalizeCharxEntryPath(rel)
		if !ok {
			continue
		}
		if strings.EqualFold(a.Type, "icon") && (strings.EqualFold(a.Name, "main") || a.Name == "") {
			return norm
		}
		if strings.EqualFold(a.Type, "icon") && fallback == "" {
			fallback = norm
		}
	}
	return fallback
}

func pickCharxAvatarCandidate(declared string, imagePaths []string) string {
	if declared != "" {
		for _, p := range imagePaths {
			if strings.EqualFold(p, declared) {
				return p
			}
		}
	}
	// Common CCv3 / RisuAI .charx avatar locations
	preferred := []string{
		"assets/icon/images/main.png",
		"assets/icon/images/main.webp",
		"assets/icon/images/main.jpg",
		"assets/icon/main.png",
		"avatar.png",
		"icon.png",
	}
	for _, pref := range preferred {
		for _, p := range imagePaths {
			if strings.EqualFold(p, pref) {
				return p
			}
		}
	}
	for _, p := range imagePaths {
		lower := strings.ToLower(p)
		if strings.HasPrefix(lower, "assets/icon/") {
			return p
		}
	}
	return ""
}

// inspectCharxArchive reads card.json, indexes bounded workspace virtual entries
// and inventories assets in one archive pass. Duplicate card.json entries and
// unsafe paths fail closed; duplicate asset paths keep the first and are warned.
// When readAvatar is true, the selected raster avatar payload is read from the
// same open archive without decompressing card.json a second time.
func inspectCharxArchive(archivePath string, readAvatar bool) (*charxInspection, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, errors.New("charx archive could not be opened")
	}
	defer zr.Close()

	insp := &charxInspection{}
	seen := make(map[string]bool)
	imageFiles := make(map[string]*zip.File)
	var imagePaths []string
	var rawAssets []CharxAssetEntry

	var (
		cardSeen      bool
		processed     int
		overflow      int
		duplicates    int
		unsafeSkipped int
		totalDeclared int64
	)

	recordSkipped := func(norm string, size int64, cat string) {
		if overflow > maxCharxSkippedRecords {
			return
		}
		entry := CharxAssetEntry{
			Path:          norm,
			Size:          size,
			MediaCategory: cat,
			Disposition:   "skipped_limit",
			Reason:        "超出 .charx 归档安全检查上限",
		}
		rawAssets = append(rawAssets, entry)
	}

	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		norm, ok := normalizeCharxEntryPath(f.Name)
		if !ok {
			unsafeSkipped++
			continue
		}
		size := int64(0)
		if f.UncompressedSize64 <= uint64(MaxCharxTotalUncompressedBytes) {
			size = int64(f.UncompressedSize64)
		}
		cat := classifyMediaCategory(norm)

		processed++
		if processed > MaxCharxEntries {
			overflow++
			insp.LimitWarned = true
			recordSkipped(norm, size, cat)
			continue
		}
		if f.UncompressedSize64 > uint64(MaxCharxTotalUncompressedBytes) || totalDeclared+size > MaxCharxTotalUncompressedBytes {
			insp.LimitWarned = true
			recordSkipped(norm, size, cat)
			continue
		}
		totalDeclared += size

		if norm == "card.json" {
			if cardSeen {
				return nil, errors.New("duplicate card.json entry in .charx archive")
			}
			cardSeen = true
			cardJSONLimit := MaxCharxCardJSONBytes
			if cardJSONLimit > maxCardDataBytes {
				cardJSONLimit = maxCardDataBytes
			}
			if f.UncompressedSize64 > uint64(cardJSONLimit) {
				return nil, errCardDataTooLarge
			}
			rc, openErr := f.Open()
			if openErr != nil {
				return nil, errors.New("card.json could not be read from .charx archive")
			}
			raw, readErr := readLimited(rc, cardJSONLimit)
			_ = rc.Close()
			if readErr != nil {
				return nil, readErr
			}
			insp.CardJSON = raw
			continue
		}
		if seen[norm] {
			duplicates++
			continue
		}
		seen[norm] = true

		insp.Entries = append(insp.Entries, CharxEntry{
			Path:           norm,
			Size:           f.UncompressedSize64,
			CompressedSize: f.CompressedSize64,
		})
		if cat == "image" && isSafeAvatarFormat(norm) {
			imagePaths = append(imagePaths, norm)
			imageFiles[norm] = f
		}
		rawAssets = append(rawAssets, CharxAssetEntry{
			Path:          norm,
			Size:          size,
			MediaCategory: cat,
			Disposition:   "dropped_unsupported",
			Reason:        "Pi-Tavern 当前仅解析 card.json 与嵌入头像，其余 .charx 资源未载入运行时",
		})
	}

	if !cardSeen {
		return nil, errors.New("card.json not found in .charx archive")
	}
	if insp.LimitWarned {
		insp.Warnings = append(insp.Warnings, fmt.Sprintf(".charx 归档超出安全检查上限（最多 %d 个条目 / %d MiB 未压缩体积），超出部分已跳过", MaxCharxEntries, MaxCharxTotalUncompressedBytes>>20))
	}
	if duplicates > 0 {
		insp.Warnings = append(insp.Warnings, fmt.Sprintf(".charx 归档包含 %d 个重复路径条目，已保留首个并忽略其余", duplicates))
	}
	if unsafeSkipped > 0 {
		insp.Warnings = append(insp.Warnings, fmt.Sprintf(".charx 归档包含 %d 个不安全路径条目，已跳过且未建立虚拟条目", unsafeSkipped))
	}

	declaredAvatar := resolveDeclaredCharxAvatar(insp.CardJSON)
	avatarPath := pickCharxAvatarCandidate(declaredAvatar, imagePaths)
	insp.AvatarPath = avatarPath

	for i := range rawAssets {
		if avatarPath != "" && strings.EqualFold(rawAssets[i].Path, avatarPath) && rawAssets[i].Disposition != "skipped_limit" {
			rawAssets[i].Disposition = "used_avatar"
			rawAssets[i].Reason = "已识别为角色卡嵌入头像（可通过 /api/cards/avatar 提供）"
		}
		insp.Assets = append(insp.Assets, rawAssets[i])
		if rawAssets[i].Disposition != "used_avatar" {
			insp.Dropped = append(insp.Dropped, rawAssets[i])
		}
	}

	if len(insp.Dropped) > 0 {
		insp.Warnings = append(insp.Warnings, fmt.Sprintf(".charx 包含 %d 个未载入运行时的附加资源文件（原文件保持只读不变）", len(insp.Dropped)))
	}

	sort.Slice(insp.Entries, func(i, j int) bool { return insp.Entries[i].Path < insp.Entries[j].Path })

	if readAvatar {
		if avatarPath == "" {
			return nil, errors.New("no embedded avatar found in .charx archive")
		}
		f := imageFiles[avatarPath]
		if f == nil {
			return nil, errors.New("avatar entry missing in .charx archive")
		}
		if f.UncompressedSize64 > uint64(MaxCharxAvatarBytes) {
			return nil, errors.New("embedded avatar exceeds size limit")
		}
		if f.UncompressedSize64 >= charxRatioCheckMinBytes && f.CompressedSize64 > 0 && f.UncompressedSize64/f.CompressedSize64 > maxCharxCompressionRatio {
			return nil, errors.New("embedded avatar rejected: suspicious compression ratio")
		}
		rc, openErr := f.Open()
		if openErr != nil {
			return nil, errors.New("avatar entry could not be read")
		}
		raw, readErr := io.ReadAll(io.LimitReader(rc, MaxCharxAvatarBytes+1))
		_ = rc.Close()
		if readErr != nil {
			return nil, errors.New("avatar entry read failed")
		}
		if int64(len(raw)) > MaxCharxAvatarBytes {
			return nil, errors.New("embedded avatar exceeds size limit")
		}
		if !avatarBytesMatchFormat(avatarPath, raw) {
			return nil, errors.New("embedded avatar format is invalid")
		}
		insp.AvatarBytes = raw
	}
	return insp, nil
}

// ExtractCharxAvatar extracts the embedded raster avatar image bytes from a
// .charx archive with strict size and format limits.
func ExtractCharxAvatar(archivePath string) ([]byte, string, string, error) {
	insp, err := inspectCharxArchive(archivePath, true)
	if err != nil {
		return nil, "", "", err
	}
	return insp.AvatarBytes, avatarContentTypeForPath(insp.AvatarPath), insp.AvatarPath, nil
}

// ReadCharxEntry streams a single validated entry from a .charx ZIP archive
// with decompression size and compression-ratio caps, leaving zero files on disk.
func ReadCharxEntry(charxPath, entryPath string, maxBytes int64) ([]byte, error) {
	if strings.TrimSpace(charxPath) == "" {
		return nil, errors.New("charx archive is not available")
	}
	normTarget, err := workspace.ValidateVirtualPath(entryPath)
	if err != nil {
		return nil, err
	}
	if maxBytes <= 0 || maxBytes > workspace.MaxCharxEntryBytes {
		maxBytes = workspace.MaxCharxEntryBytes
	}
	zr, err := zip.OpenReader(charxPath)
	if err != nil {
		return nil, errors.New("charx archive could not be opened")
	}
	defer zr.Close()

	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		norm, vErr := workspace.ValidateVirtualPath(f.Name)
		if vErr != nil || norm != normTarget {
			continue
		}
		if f.UncompressedSize64 > uint64(maxBytes) {
			return nil, fmt.Errorf("archive entry exceeds size limit (%d bytes)", maxBytes)
		}
		if f.UncompressedSize64 >= charxRatioCheckMinBytes && f.CompressedSize64 > 0 {
			if f.UncompressedSize64/f.CompressedSize64 > maxCharxCompressionRatio {
				return nil, errors.New("archive entry rejected: suspicious compression ratio")
			}
		}
		rc, err := f.Open()
		if err != nil {
			return nil, errors.New("archive entry could not be read")
		}
		raw, readErr := io.ReadAll(io.LimitReader(rc, maxBytes+1))
		_ = rc.Close()
		if readErr != nil {
			return nil, errors.New("archive entry read failed")
		}
		if int64(len(raw)) > maxBytes {
			return nil, fmt.Errorf("archive entry exceeds size limit (%d bytes)", maxBytes)
		}
		if len(raw) >= charxRatioCheckMinBytes && f.CompressedSize64 > 0 {
			if uint64(len(raw))/f.CompressedSize64 > maxCharxCompressionRatio {
				return nil, errors.New("archive entry rejected: suspicious compression ratio")
			}
		}
		return raw, nil
	}
	return nil, errors.New("archive entry not found")
}
