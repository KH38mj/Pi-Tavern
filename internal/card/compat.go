package card

import (
	"encoding/json"
	"fmt"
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

var (
	knownCardExtensions = map[string]bool{
		"world":                                 true,
		"extra_worlds":                          true,
		"depth_prompt":                          true,
		"regex_scripts":                         true,
		"tavern_helper":                         true,
		"TavernHelper_scripts":                  true,
		"TavernHelper_characterScriptVariables": true,
		"fav":                                   true,
		"talkativeness":                         true,
		"chub":                                  true,
		"SPreset":                               true,
		"LittleWhiteBox":                        true,
		"little_white_box":                      true,
		"xiaobaix":                              true,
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
			// Direct HTTP runs FinalRequestProcessing through goja; the Pi RPC path
			// returns before the request-rewrite step, so it never runs there.
			d.DirectStatus = "fallback_on_error"
			d.PiRPCStatus = "skipped_pi_rpc"
			d.Warnings = append(d.Warnings, "Pi RPC 路径不执行 FinalRequestProcessing 请求改写脚本（仅直连 HTTP 路径在 goja 中执行）")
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
		// Card TavernHelper scripts only run in the browser sandbox iframe, where
		// window.TavernHelper is provided by the sandbox bridge. Neither Direct
		// HTTP nor Pi RPC executes card scripts in a backend goja sandbox.
		d.DirectStatus = "executed"
		d.PiRPCStatus = "executed"
		d.Warnings = append(d.Warnings, "卡片 TavernHelper 脚本运行在浏览器沙箱 iframe 中（window.TavernHelper 由沙箱桥接提供），直连与 Pi RPC 路径行为一致，不会转为宿主 Node 扩展")
		if strings.Contains(s.Content, "CHAT_COMPLETION_SETTINGS_READY") || strings.Contains(s.Content, "chat_completion_settings_ready") {
			d.Warnings = append(d.Warnings, "脚本监听 CHAT_COMPLETION_SETTINGS_READY 请求钩子：当前宿主（直连与 Pi RPC）均不向浏览器沙箱发射该事件，请求钩子不会触发")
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

	// 5. MVU stat_data paths & migration hints (read-only report only: this build
	// never rewrites the source card or migrates stat_data automatically)
	rep.MVUStatPaths = extractMVUStatPaths(pc)
	if len(rep.MVUStatPaths) > 0 || pc.Summary.HasMVU {
		rep.MigrationHints = append(rep.MigrationHints, "检测到 MVU stat_data 状态字段：当前仅做只读报告，不改写原卡；跨回合可变状态仍由 update_vars / memory_store 账本管理")
	}
	if len(rep.DroppedAssets) > 0 {
		rep.MigrationHints = append(rep.MigrationHints, "存在未载入运行时的 .charx 附加资源：当前仅解析 card.json 与嵌入头像，原文件保持只读不变")
	}

	return rep
}
