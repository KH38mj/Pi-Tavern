//go:build w9eval

package agent

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Explicit D-mode short cue limits and truncation constants.
const (
	W9DCueMaxBytes          = 240
	W9DCueMaxRunes          = 96
	W9DCueTruncationSuffix  = "…"
	W9DCueTagName           = "w9_visible_cue"
	W9DCueMaxRecentMessages = 2
)

// W9SceneInput contains ONLY currently visible scene signals for D-mode cue
// generation. It NEVER accepts answer keys, hidden lore bodies, workspace file
// contents, cold history turns, or unprojected strict-view data.
type W9SceneInput struct {
	Scope              W9VisibilityScope
	Catalog            W9NavigationCatalog
	VisibleUserInput   string
	VisibleRecentTurns []string // Only recent hot-window visible turns or strict-view visible facts/speech.
	MaxBytesOverride   int      // Optional test override (clamped to <= W9DCueMaxBytes).
	MaxRunesOverride   int      // Optional test override (clamped to <= W9DCueMaxRunes).
}

// W9DCueResult is the deterministic, stateless output of GenerateW9DCue.
type W9DCueResult struct {
	Emitted                 bool
	SourceCategory          string
	Body                    string
	Cue                     string
	ByteSize                int
	Truncated               bool
	ScopeFingerprint        string
	CountsAsActiveRetrieval bool // Always false: D-cue is host navigation, never active model retrieval.
}

type w9CueRule struct {
	category W9NavCategoryID
	keywords []string
	body     string
}

// Ordered neutral cue rules. Every emitted body is a neutral pointer to an
// authorized category — it never quotes hidden content, entry titles, file
// paths, or answer text.
var w9DCueRules = []w9CueRule{
	{
		category: W9NavCategoryHistory,
		keywords: []string{"原话", "当年", "约定", "之前说过", "百楼", "誓言", "旧约", "逐字", "上次说过", "签署记录", "第一次见面", "初遇"},
		body:     "当前可见场景提及早先约定或原话，可按需通过已授权的历史原文工具核对具体楼层；零结果不代表事实不存在。",
	},
	{
		category: W9NavCategoryLore,
		keywords: []string{"徽章", "纹章", "印记", "骑士团", "器物", "北境编年", "势力", "规章"},
		body:     "当前可见场景提及器物、纹章或势力线索，可按需通过已授权的世界书检索核实；零结果不代表事实不存在。",
	},
	{
		category: W9NavCategoryMemory,
		keywords: []string{"欠我", "欠命", "救命", "别称", "同名", "旧识", "传闻", "纠正", "核实", "以前说", "改口", "真相", "记忆", "老地方", "改约"},
		body:     "当前可见场景提及人物关联、旧事或事实更正，可按需通过已授权的长期记忆检索核对；零结果不代表事实不存在。",
	},
	{
		category: W9NavCategoryWorkspace,
		keywords: []string{"卷宗", "档案", "文书", "名册", "记录册", "手记", "目录"},
		body:     "当前可见场景提及档案或卷宗线索，可按需通过已授权的只读工作区检索定位；零结果不代表事实不存在。",
	},
}

// GenerateW9DCue generates a single neutral, scene-only D-mode short cue.
//   - Pure & stateless: recomputes from scratch on every call (never caches across
//     sessions, branches, swipes, audience views, or revocations).
//   - Fails closed: returns empty cue when approval is revoked, scope has no
//     authorized retrieval tools, or the visible scene is casual chat without clues.
//   - Only suggests categories that are authorized AND visible in Catalog.
//   - Enforces strict UTF-8-safe byte and rune caps with deterministic truncation.
//   - Never counts as active retrieval (CountsAsActiveRetrieval is always false).
func GenerateW9DCue(input W9SceneInput) W9DCueResult {
	res := W9DCueResult{
		ScopeFingerprint:        input.Scope.ScopeFingerprint,
		CountsAsActiveRetrieval: false,
	}
	if input.Scope.ApprovalRevoked || len(input.Scope.AllowedTools) == 0 || len(input.Catalog.Categories) == 0 {
		return res
	}
	// Verify catalog belongs to the exact same visibility scope (fail closed on stale catalog).
	if input.Catalog.Scope.ScopeFingerprint != "" && input.Scope.ScopeFingerprint != "" &&
		input.Catalog.Scope.ScopeFingerprint != input.Scope.ScopeFingerprint {
		return res
	}

	sceneText := buildW9VisibleSceneText(input.VisibleUserInput, input.VisibleRecentTurns)
	if sceneText == "" {
		return res
	}

	// Match strictly against visible scene text and pick the first authorized,
	// visible category with a matching clue. Casual chat without clues matches
	// nothing and emits no cue.
	for _, rule := range w9DCueRules {
		if !w9SceneMatchesKeywords(sceneText, rule.keywords) {
			continue
		}
		targetCat := rule.category
		body := rule.body
		if !input.Catalog.HasCategory(targetCat) {
			// Fallback only to another authorized, visible category when workspace
			// is unavailable (e.g. strict view) for archive/document clues, or lore
			// unavailable for emblem clues when workspace is active.
			fallbackCat, fallbackBody, ok := w9FallbackVisibleCategory(targetCat, input.Catalog)
			if !ok {
				continue
			}
			targetCat = fallbackCat
			body = fallbackBody
		}

		maxBytes := W9DCueMaxBytes
		if input.MaxBytesOverride > 0 && input.MaxBytesOverride < maxBytes {
			maxBytes = input.MaxBytesOverride
		}
		maxRunes := W9DCueMaxRunes
		if input.MaxRunesOverride > 0 && input.MaxRunesOverride < maxRunes {
			maxRunes = input.MaxRunesOverride
		}
		cappedBody, truncated := truncateW9DCueUTF8(body, maxRunes, maxBytes)
		formatted := fmt.Sprintf("<%s source=%q>%s</%s>", W9DCueTagName, string(targetCat), cappedBody, W9DCueTagName)

		res.Emitted = true
		res.SourceCategory = string(targetCat)
		res.Body = cappedBody
		res.Cue = formatted
		res.ByteSize = len([]byte(formatted))
		res.Truncated = truncated
		res.CountsAsActiveRetrieval = false
		return res
	}

	return res
}

func buildW9VisibleSceneText(userInput string, recent []string) string {
	var parts []string
	if u := strings.TrimSpace(userInput); u != "" {
		parts = append(parts, u)
	}
	limit := len(recent)
	if limit > W9DCueMaxRecentMessages {
		recent = recent[len(recent)-W9DCueMaxRecentMessages:]
	}
	for _, r := range recent {
		if t := strings.TrimSpace(r); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.ToLower(strings.Join(parts, "\n"))
}

func w9SceneMatchesKeywords(sceneLower string, keywords []string) bool {
	for _, kw := range keywords {
		if kw != "" && strings.Contains(sceneLower, strings.ToLower(kw)) {
			return true
		}
	}
	return false
}

func w9FallbackVisibleCategory(preferred W9NavCategoryID, catalog W9NavigationCatalog) (W9NavCategoryID, string, bool) {
	switch preferred {
	case W9NavCategoryWorkspace:
		if catalog.HasCategory(W9NavCategoryLore) {
			return W9NavCategoryLore, "当前可见场景提及档案或卷宗线索，可按需通过已授权的世界书检索核实；零结果不代表事实不存在。", true
		}
	case W9NavCategoryLore:
		if catalog.HasCategory(W9NavCategoryWorkspace) {
			return W9NavCategoryWorkspace, "当前可见场景提及器物或纹章线索，可按需通过已授权的只读工作区检索定位；零结果不代表事实不存在。", true
		}
	}
	return "", "", false
}

// truncateW9DCueUTF8 enforces both maxRunes and maxBytes without splitting
// multi-byte UTF-8 sequences, appending W9DCueTruncationSuffix when truncated.
func truncateW9DCueUTF8(s string, maxRunes, maxBytes int) (string, bool) {
	if maxRunes <= 0 || maxBytes <= 0 {
		return "", s != ""
	}
	if utf8.RuneCountInString(s) <= maxRunes && len([]byte(s)) <= maxBytes {
		return s, false
	}
	suffix := W9DCueTruncationSuffix
	suffixBytes := len([]byte(suffix))
	suffixRunes := utf8.RuneCountInString(suffix)
	if maxBytes <= suffixBytes || maxRunes <= suffixRunes {
		// Edge case: budget smaller than suffix itself; return empty safely.
		return "", true
	}
	budgetBytes := maxBytes - suffixBytes
	budgetRunes := maxRunes - suffixRunes

	var b strings.Builder
	usedBytes := 0
	usedRunes := 0
	for _, r := range s {
		rl := utf8.RuneLen(r)
		if rl < 0 {
			continue
		}
		if usedRunes+1 > budgetRunes || usedBytes+rl > budgetBytes {
			break
		}
		b.WriteRune(r)
		usedBytes += rl
		usedRunes++
	}
	b.WriteString(suffix)
	return b.String(), true
}

// W9DCueTurnBinder is a W9-3-ready seam that binds D-mode cue generation to the
// current turn's visibility scope and forces immediate recomputation whenever
// the scope fingerprint changes (session, branch, swipe/candidate, audience,
// world version, or approval revocation). It never serves a stale cue.
type W9DCueTurnBinder struct {
	lastScopeFP string
	recomputes  int
}

// Evaluate recomputes the D-mode cue immediately for the provided visible scene
// input and records whether the scope changed since the previous evaluation.
func (b *W9DCueTurnBinder) Evaluate(input W9SceneInput) (result W9DCueResult, scopeChanged bool) {
	scopeChanged = (b.lastScopeFP != "" && b.lastScopeFP != input.Scope.ScopeFingerprint)
	b.lastScopeFP = input.Scope.ScopeFingerprint
	b.recomputes++
	return GenerateW9DCue(input), scopeChanged
}

// RecomputeCount returns how many fresh recomputations have been performed.
func (b *W9DCueTurnBinder) RecomputeCount() int {
	return b.recomputes
}
