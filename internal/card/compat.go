package card

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	// MaxCharxEntries caps the number of zip entries inspected in a .charx archive
	// to protect against zip-bomb entry floods.
	MaxCharxEntries = 512
	// MaxCharxCardJSONBytes caps the uncompressed size of card.json inside .charx.
	MaxCharxCardJSONBytes int64 = 16 << 20 // 16 MiB
	// MaxCharxAvatarBytes caps the uncompressed size of an extracted .charx avatar.
	MaxCharxAvatarBytes int64 = 16 << 20 // 16 MiB
	// MaxCharxTotalUncompressedBytes caps declared total uncompressed bytes inventoried.
	MaxCharxTotalUncompressedBytes int64 = 128 << 20 // 128 MiB
)

// CharxAssetEntry describes one non-card.json entry inside a .charx archive.
type CharxAssetEntry struct {
	Path          string `json:"path"`
	Size          int64  `json:"size"`
	MediaCategory string `json:"mediaCategory"` // image | audio | script | data | document | other
	Disposition   string `json:"disposition"`   // used_avatar | dropped_unsupported | skipped_limit
	Reason        string `json:"reason,omitempty"`
}

// ScriptDiagnostic captures static runtime compatibility for a card or preset script
// before any chat turn runs (Direct HTTP vs Pi RPC, stubbed APIs, browser DOM limits).
type ScriptDiagnostic struct {
	Source       string   `json:"source"` // card_tavern_helper | card_little_white_box | preset_tavern_helper | preset_final_request_processing | preset_little_white_box
	Name         string   `json:"name"`
	Enabled      bool     `json:"enabled"`
	DirectStatus string   `json:"directStatus"` // executed | partial_noop_apis | skipped_browser_only | fallback_on_error | disabled
	PiRPCStatus  string   `json:"piRpcStatus"`  // executed | skipped_pi_rpc | skipped_browser_only | fallback_on_error | disabled
	StubbedAPIs  []string `json:"stubbedApis,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
}

// CardCompatibilityReport surfaces parse-time compatibility diagnostics for .png, .json, and .charx cards.
type CardCompatibilityReport struct {
	Format            string             `json:"format"` // png | json | charx | unknown
	HasEmbeddedAvatar bool               `json:"hasEmbeddedAvatar"`
	AvatarAssetPath   string             `json:"avatarAssetPath,omitempty"`
	CharxAssets       []CharxAssetEntry  `json:"charxAssets,omitempty"`
	DroppedAssets     []CharxAssetEntry  `json:"droppedAssets,omitempty"`
	UnknownExtensions []string           `json:"unknownExtensions,omitempty"`
	ScriptDiagnostics []ScriptDiagnostic `json:"scriptDiagnostics,omitempty"`
	MVUStatPaths      []string           `json:"mvuStatPaths,omitempty"`
	MigrationHints    []string           `json:"migrationHints,omitempty"`
	Warnings          []string           `json:"warnings,omitempty"`
}

// charxInspection holds bounded parse-time findings from a .charx archive.
type charxInspection struct {
	CardJSON    []byte
	AvatarPath  string
	Assets      []CharxAssetEntry
	Dropped     []CharxAssetEntry
	LimitWarned bool
	Warnings    []string
}

var (
	knownCardExtensions = map[string]bool{
		"world":                                true,
		"extra_worlds":                         true,
		"depth_prompt":                         true,
		"regex_scripts":                        true,
		"tavern_helper":                        true,
		"TavernHelper_scripts":                 true,
		"TavernHelper_characterScriptVariables": true,
		"fav":                                  true,
		"talkativeness":                        true,
		"chub":                                 true,
		"SPreset":                              true,
		"LittleWhiteBox":                       true,
		"little_white_box":                     true,
		"xiaobaix":                             true,
	}

	stubbedTavernHelperAPIs = []string{
		"getVariables",
		"setVariables",
		"replaceVariables",
		"getLorebookEntries",
		"setLorebookEntries",
		"injectPrompts",
		"uninjectPrompts",
		"eventOn",
		"eventMakeLast",
		"eventMakeFirst",
		"eventEmit",
	}

	statDataPathRe = regexp.MustCompile(`\bstat_data\.([a-zA-Z0-9_]+(?:\.[a-zA-Z0-9_]+)*)`)
)

func normalizeZipEntryPath(name string) string {
	clean := strings.ReplaceAll(strings.TrimSpace(name), "\\", "/")
	clean = strings.TrimPrefix(clean, "./")
	clean = strings.TrimPrefix(clean, "/")
	return path.Clean(clean)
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

func imageContentTypeForPath(entryPath string) string {
	switch strings.ToLower(path.Ext(entryPath)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".avif":
		return "image/avif"
	case ".svg":
		return "image/svg+xml"
	default:
		return "application/octet-stream"
	}
}

func readBoundedZipFile(f *zip.File, limit int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("zip entry %q exceeds %d byte limit", f.Name, limit)
	}
	return data, nil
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
		rel = normalizeZipEntryPath(rel)
		if rel == "" || rel == "." || strings.HasPrefix(rel, "..") {
			continue
		}
		if strings.EqualFold(a.Type, "icon") && (strings.EqualFold(a.Name, "main") || a.Name == "") {
			return rel
		}
		if strings.EqualFold(a.Type, "icon") && fallback == "" {
			fallback = rel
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

// inspectCharxArchive parses card.json and inventories all entries inside a .charx archive
// within strict entry-count and uncompressed-byte bounds.
func inspectCharxArchive(path string) (*charxInspection, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer zr.Close()

	res := &charxInspection{}
	var (
		totalDeclared int64
		inspected     int
		imagePaths    []string
		rawEntries    []CharxAssetEntry
	)

	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		norm := normalizeZipEntryPath(f.Name)
		if norm == "card.json" {
			data, err := readBoundedZipFile(f, MaxCharxCardJSONBytes)
			if err != nil {
				return nil, fmt.Errorf("read card.json from .charx: %w", err)
			}
			res.CardJSON = data
			continue
		}
		inspected++
		size := int64(f.UncompressedSize64)
		if size < 0 {
			size = 0
		}
		totalDeclared += size
		cat := classifyMediaCategory(norm)

		if inspected > MaxCharxEntries || totalDeclared > MaxCharxTotalUncompressedBytes {
			if !res.LimitWarned {
				res.LimitWarned = true
				res.Warnings = append(res.Warnings, fmt.Sprintf(".charx 归档超出安全检查上限（最多 %d 个条目 / %d MiB 未压缩体积），超出部分已跳过", MaxCharxEntries, MaxCharxTotalUncompressedBytes>>20))
			}
			entry := CharxAssetEntry{
				Path:          norm,
				Size:          size,
				MediaCategory: cat,
				Disposition:   "skipped_limit",
				Reason:        "超出 .charx 归档安全检查上限",
			}
			rawEntries = append(rawEntries, entry)
			continue
		}

		if cat == "image" {
			imagePaths = append(imagePaths, norm)
		}
		rawEntries = append(rawEntries, CharxAssetEntry{
			Path:          norm,
			Size:          size,
			MediaCategory: cat,
			Disposition:   "dropped_unsupported",
			Reason:        "Pi-Tavern 当前仅解析 card.json 与嵌入头像，其余 .charx 资源未载入运行时",
		})
	}

	if len(res.CardJSON) == 0 {
		return nil, errors.New("card.json not found in .charx archive")
	}

	declaredAvatar := resolveDeclaredCharxAvatar(res.CardJSON)
	avatarPath := pickCharxAvatarCandidate(declaredAvatar, imagePaths)
	res.AvatarPath = avatarPath

	for i := range rawEntries {
		if avatarPath != "" && strings.EqualFold(rawEntries[i].Path, avatarPath) && rawEntries[i].Disposition != "skipped_limit" {
			rawEntries[i].Disposition = "used_avatar"
			rawEntries[i].Reason = "已识别为角色卡嵌入头像（可通过 /api/cards/avatar 提供）"
		}
		res.Assets = append(res.Assets, rawEntries[i])
		if rawEntries[i].Disposition != "used_avatar" {
			res.Dropped = append(res.Dropped, rawEntries[i])
		}
	}

	if len(res.Dropped) > 0 {
		res.Warnings = append(res.Warnings, fmt.Sprintf(".charx 包含 %d 个未载入运行时的附加资源文件（原文件保持只读不变）", len(res.Dropped)))
	}
	return res, nil
}

// ExtractCharxAvatar extracts the embedded avatar image bytes from a .charx archive
// with strict uncompressed size limits.
func ExtractCharxAvatar(archivePath string) ([]byte, string, string, error) {
	insp, err := inspectCharxArchive(archivePath)
	if err != nil {
		return nil, "", "", err
	}
	if insp.AvatarPath == "" {
		return nil, "", "", errors.New("no embedded avatar found in .charx archive")
	}
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, "", "", err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if strings.EqualFold(normalizeZipEntryPath(f.Name), insp.AvatarPath) {
			data, err := readBoundedZipFile(f, MaxCharxAvatarBytes)
			if err != nil {
				return nil, "", "", err
			}
			return data, imageContentTypeForPath(insp.AvatarPath), insp.AvatarPath, nil
		}
	}
	return nil, "", "", errors.New("avatar entry missing in .charx archive")
}

func detectStubbedTavernHelperAPIs(code string) []string {
	var hit []string
	for _, api := range stubbedTavernHelperAPIs {
		if strings.Contains(code, api) {
			hit = append(hit, api)
		}
	}
	return hit
}

func hasBrowserDOMRefs(code string) bool {
	for _, token := range []string{"document.", "window.", "localStorage", "sessionStorage", "jQuery", "$(", "MutationObserver"} {
		if strings.Contains(code, token) {
			return true
		}
	}
	return false
}

// DiagnosePresetScripts performs static parse-time diagnostics on preset extension scripts
// (SPreset.FinalRequestProcessing, tavern_helper, LittleWhiteBox) for Direct HTTP vs Pi RPC.
func DiagnosePresetScripts(exts map[string]json.RawMessage) []ScriptDiagnostic {
	if len(exts) == 0 {
		return nil
	}
	var out []ScriptDiagnostic

	// 1. SPreset.FinalRequestProcessing
	frp := spResetFinalRequestState(exts)
	if frp.Active {
		d := ScriptDiagnostic{
			Source:  "preset_final_request_processing",
			Name:    "SPreset.FinalRequestProcessing",
			Enabled: true,
		}
		if frp.Executable {
			d.DirectStatus = "fallback_on_error"
			d.PiRPCStatus = "fallback_on_error"
			scriptBody := extractSPresetFinalRequestScript(exts)
			if strings.Contains(scriptBody, "TavernHelper") {
				d.StubbedAPIs = append(d.StubbedAPIs, "TavernHelper(empty_object)")
				d.Warnings = append(d.Warnings, "FinalRequestProcessing 在 goja 沙箱中仅暴露空 TavernHelper 对象，访问其方法会抛错并回退原请求")
			}
			if hasBrowserDOMRefs(scriptBody) {
				d.Warnings = append(d.Warnings, "脚本引用浏览器 DOM/window 对象，无 DOM 沙箱中可能抛错并回退原请求")
			}
		} else {
			d.DirectStatus = "skipped_browser_only"
			d.PiRPCStatus = "skipped_browser_only"
			d.Warnings = append(d.Warnings, "FinalRequestProcessing 为旧格式或非 script 字段，后端未接入执行")
		}
		out = append(out, d)
	}

	// 2. Preset tavern_helper scripts
	if rawTH, ok := exts["tavern_helper"]; ok && len(rawTH) > 2 {
		scripts, _ := parseModernTavernHelper(rawTH)
		if len(scripts) == 0 {
			scripts = parseLegacyTavernHelper(rawTH)
		}
		for _, s := range scripts {
			name := strings.TrimSpace(s.Name)
			if name == "" {
				name = s.ID
			}
			if name == "" {
				name = "unnamed_tavern_helper_script"
			}
			d := ScriptDiagnostic{
				Source:  "preset_tavern_helper",
				Name:    name,
				Enabled: s.Enabled,
			}
			if !s.Enabled {
				d.DirectStatus = "disabled"
				d.PiRPCStatus = "disabled"
				out = append(out, d)
				continue
			}
			stubbed := detectStubbedTavernHelperAPIs(s.Content)
			d.StubbedAPIs = stubbed
			hasSettingsHook := strings.Contains(s.Content, "CHAT_COMPLETION_SETTINGS_READY") || strings.Contains(s.Content, "chat_completion_settings_ready")
			if hasSettingsHook {
				if len(stubbed) > 0 {
					d.DirectStatus = "partial_noop_apis"
					d.Warnings = append(d.Warnings, fmt.Sprintf("直连路径执行请求钩子，但以下 TavernHelper API 在无 DOM goja 沙箱中为空操作 no-op：%s", strings.Join(stubbed, ", ")))
				} else {
					d.DirectStatus = "executed"
				}
				d.PiRPCStatus = "skipped_pi_rpc"
				d.Warnings = append(d.Warnings, "Pi RPC 路径不执行预设 TavernHelper 请求钩子（仅直连 HTTP 路径执行）")
			} else {
				d.DirectStatus = "skipped_browser_only"
				d.PiRPCStatus = "skipped_browser_only"
				d.Warnings = append(d.Warnings, "未检测到 CHAT_COMPLETION_SETTINGS_READY 钩子；浏览器 DOM/UI 脚本不在后端执行")
			}
			if hasBrowserDOMRefs(s.Content) {
				d.Warnings = append(d.Warnings, "脚本引用浏览器 DOM 对象，无 DOM 后端沙箱中无法操作页面")
			}
			out = append(out, d)
		}
	}

	// 3. LittleWhiteBox (小白X)
	if hasLittleWhiteBoxScript(exts) || hasCardLittleWhiteBoxExtension(exts) {
		out = append(out, ScriptDiagnostic{
			Source:       "preset_little_white_box",
			Name:         "LittleWhiteBox",
			Enabled:      true,
			DirectStatus: "skipped_browser_only",
			PiRPCStatus:  "skipped_browser_only",
			Warnings:     []string{"小白X 任务脚本依赖浏览器 DOM 宿主，直连 HTTP 与 Pi RPC 路径均不执行"},
		})
	}

	return out
}

func hasCardLittleWhiteBoxExtension(exts map[string]json.RawMessage) bool {
	for _, key := range []string{"LittleWhiteBox", "little_white_box", "xiaobaix"} {
		raw, ok := exts[key]
		if !ok {
			continue
		}
		trimmed := strings.TrimSpace(string(raw))
		if len(trimmed) > 2 && trimmed != "null" && trimmed != "{}" && trimmed != "[]" {
			return true
		}
	}
	return false
}

func extractSPresetFinalRequestScript(exts map[string]json.RawMessage) string {
	rawSP, ok := exts["SPreset"]
	if !ok {
		return ""
	}
	var sp struct {
		FinalRequestProcessing struct {
			Script string `json:"script"`
		} `json:"FinalRequestProcessing"`
	}
	if json.Unmarshal(rawSP, &sp) == nil {
		return sp.FinalRequestProcessing.Script
	}
	return ""
}

func collectStatDataPathsFromMap(prefix string, m map[string]any, dst map[string]bool) {
	for k, v := range m {
		if strings.HasPrefix(k, "$") || strings.TrimSpace(k) == "" {
			continue
		}
		p := k
		if prefix != "" {
			p = prefix + "." + k
		}
		if sub, ok := v.(map[string]any); ok && len(sub) > 0 {
			collectStatDataPathsFromMap(p, sub, dst)
		} else {
			dst[p] = true
		}
	}
}

func extractMVUStatPaths(pc *ParsedCard) []string {
	if pc == nil {
		return nil
	}
	found := make(map[string]bool)

	// 1. Inspect TavernScriptVars for stat_data map
	if sd, ok := pc.TavernScriptVars["stat_data"].(map[string]any); ok {
		collectStatDataPathsFromMap("stat_data", sd, found)
	}

	// 2. Inspect worldbook [initvar] JSON/YAML-like blocks and stat_data.<path> references
	for _, entry := range pc.LoreEntries {
		if strings.Contains(strings.ToLower(entry.Comment), "[initvar]") {
			trimmed := strings.TrimSpace(entry.Content)
			if strings.HasPrefix(trimmed, "{") {
				var obj map[string]any
				if json.Unmarshal([]byte(trimmed), &obj) == nil {
					if sd, ok := obj["stat_data"].(map[string]any); ok {
						collectStatDataPathsFromMap("stat_data", sd, found)
					} else {
						collectStatDataPathsFromMap("stat_data", obj, found)
					}
				}
			}
		}
		for _, m := range statDataPathRe.FindAllStringSubmatch(entry.Content, -1) {
			if len(m) >= 2 {
				found["stat_data."+m[1]] = true
			}
		}
	}

	// 3. Inspect TavernScripts for stat_data.<path> references
	for _, s := range pc.TavernScripts {
		for _, m := range statDataPathRe.FindAllStringSubmatch(s.Content, -1) {
			if len(m) >= 2 {
				found["stat_data."+m[1]] = true
			}
		}
	}

	if len(found) == 0 {
		return nil
	}
	paths := make([]string, 0, len(found))
	for p := range found {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

func buildCardCompatibilityReport(pc *ParsedCard, filePath string, extMap map[string]json.RawMessage, charx *charxInspection) *CardCompatibilityReport {
	ext := strings.ToLower(filepath.Ext(filePath))
	format := "unknown"
	switch ext {
	case ".png":
		format = "png"
	case ".json":
		format = "json"
	case ".charx":
		format = "charx"
	}

	rep := &CardCompatibilityReport{
		Format:            format,
		HasEmbeddedAvatar: format == "png",
	}

	// 1. .charx asset inventory & avatar status
	if charx != nil {
		rep.Format = "charx"
		rep.HasEmbeddedAvatar = charx.AvatarPath != ""
		rep.AvatarAssetPath = charx.AvatarPath
		rep.CharxAssets = append(rep.CharxAssets, charx.Assets...)
		rep.DroppedAssets = append(rep.DroppedAssets, charx.Dropped...)
		rep.Warnings = append(rep.Warnings, charx.Warnings...)
	}

	// 2. Unknown extension keys
	if len(extMap) > 0 {
		var unknown []string
		for k := range extMap {
			if !knownCardExtensions[k] {
				unknown = append(unknown, k)
			}
		}
		sort.Strings(unknown)
		rep.UnknownExtensions = unknown
		if len(unknown) > 0 {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("检测到 %d 个未识别的卡片扩展字段（已忽略，不影响原卡）：%s", len(unknown), strings.Join(unknown, ", ")))
		}
	}

	// 3. Card-level TavernHelper script diagnostics
	for _, s := range pc.TavernScripts {
		name := strings.TrimSpace(s.Name)
		if name == "" {
			name = s.ID
		}
		if name == "" {
			name = "unnamed_card_script"
		}
		d := ScriptDiagnostic{
			Source:  "card_tavern_helper",
			Name:    name,
			Enabled: s.Enabled,
		}
		if !s.Enabled {
			d.DirectStatus = "disabled"
			d.PiRPCStatus = "disabled"
			rep.ScriptDiagnostics = append(rep.ScriptDiagnostics, d)
			continue
		}
		stubbed := detectStubbedTavernHelperAPIs(s.Content)
		d.StubbedAPIs = stubbed
		if strings.Contains(s.Content, "CHAT_COMPLETION_SETTINGS_READY") || strings.Contains(s.Content, "chat_completion_settings_ready") {
			if len(stubbed) > 0 {
				d.DirectStatus = "partial_noop_apis"
			} else {
				d.DirectStatus = "executed"
			}
			d.PiRPCStatus = "skipped_pi_rpc"
			d.Warnings = append(d.Warnings, "卡片脚本监听请求钩子：Pi RPC 路径不执行 TavernHelper 请求钩子")
		} else {
			d.DirectStatus = "skipped_browser_only"
			d.PiRPCStatus = "skipped_browser_only"
			d.Warnings = append(d.Warnings, "卡片 TavernHelper 脚本运行在浏览器沙箱 iframe 中，不会转为宿主 Node 扩展")
		}
		if len(stubbed) > 0 {
			d.Warnings = append(d.Warnings, fmt.Sprintf("无 DOM 后端沙箱中以下 API 为空操作 no-op：%s", strings.Join(stubbed, ", ")))
		}
		rep.ScriptDiagnostics = append(rep.ScriptDiagnostics, d)
	}

	// 4. Card-level SPreset / LittleWhiteBox diagnostics if present in card extensions
	if len(extMap) > 0 {
		for _, sd := range DiagnosePresetScripts(extMap) {
			if sd.Source == "preset_tavern_helper" {
				// Already diagnosed from pc.TavernScripts above.
				continue
			}
			if sd.Source == "preset_little_white_box" {
				sd.Source = "card_little_white_box"
			}
			rep.ScriptDiagnostics = append(rep.ScriptDiagnostics, sd)
		}
	}

	// 5. MVU stat_data paths & migration hints
	rep.MVUStatPaths = extractMVUStatPaths(pc)
	if len(rep.MVUStatPaths) > 0 || pc.Summary.HasMVU {
		rep.MigrationHints = append(rep.MigrationHints, "检测到 MVU stat_data 状态字段：可通过受控 sidecar 声明式规则清单（world_rules.json）将时钟、物品、任务或信件迁移至世界账本，原卡文件保持不变")
	}
	if len(pc.LoreEntries) > 0 {
		rep.MigrationHints = append(rep.MigrationHints, "可使用只读工作区单向导出助手将世界书词条导出到 data/cards/<cardId>/workspace/（默认仍保持 legacy 模式，零额外工具跳数）")
	}
	if len(rep.DroppedAssets) > 0 {
		rep.MigrationHints = append(rep.MigrationHints, "存在未载入的 .charx 附加资源：静态设定文档可放入受控只读工作区目录供 hybrid / workspace_first 模式按需查阅")
	}

	return rep
}
