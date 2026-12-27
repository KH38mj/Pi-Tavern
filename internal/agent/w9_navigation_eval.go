//go:build w9eval

package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
	"github.com/pi-tavern/pi-tavern/internal/workspace"
)

// W9NavCategoryID identifies a neutral, authorized retrieval source category
// for C/D navigation and D-mode cues. Never contains entry titles or paths.
type W9NavCategoryID string

const (
	W9NavCategoryLore      W9NavCategoryID = "lore"
	W9NavCategoryWorkspace W9NavCategoryID = "workspace"
	W9NavCategoryMemory    W9NavCategoryID = "memory"
	W9NavCategoryHistory   W9NavCategoryID = "history"
)

// W9ZeroResultGuidance is the canonical neutral notice stating that zero
// matches within the visible scope do not imply non-existence of a fact.
const W9ZeroResultGuidance = "零结果仅表示当前检索条件在当前可见范围内无命中，不代表相关事实不存在；请勿编造来源或据此断言事实不存在。"

// W9VisibilityScope is an immutable per-turn visibility snapshot used to bind
// neutral navigation catalogs and D-mode cues to the exact active session,
// branch, swipe/candidate, strict-view audience, and approval state.
// Any change to any field produces a distinct ScopeFingerprint so stale caches
// can never be reused across sessions, branches, swipes, or revocations.
type W9VisibilityScope struct {
	SessionID        string
	CardID           string
	BranchHead       string
	CandidateID      string
	SelectionEpoch   int64
	WorldVersion     int64
	Strict           bool
	Present          []string
	AllowedTools     []string
	WorkspaceActive  bool
	WorkspaceMode    string
	ApprovalRevoked  bool
	ScopeFingerprint string
}

// NewW9VisibilityScope builds a normalized, fingerprinted visibility scope.
func NewW9VisibilityScope(
	sessionID, cardID, branchHead, candidateID string,
	selectionEpoch, worldVersion int64,
	strictView *strictTurnView,
	wsState turnWorkspaceState,
	allowedTools []string,
	approvalRevoked bool,
) W9VisibilityScope {
	scope := W9VisibilityScope{
		SessionID:       strings.TrimSpace(sessionID),
		CardID:          strings.TrimSpace(cardID),
		BranchHead:      strings.TrimSpace(branchHead),
		CandidateID:     strings.TrimSpace(candidateID),
		SelectionEpoch:  selectionEpoch,
		WorldVersion:    worldVersion,
		WorkspaceActive: wsState.Active && strictView == nil,
		WorkspaceMode:   strings.TrimSpace(wsState.EffectiveMode),
		ApprovalRevoked: approvalRevoked,
	}
	if strictView != nil {
		scope.Strict = true
		if scope.BranchHead == "" {
			scope.BranchHead = strictView.anchor.Head
		}
		if scope.CandidateID == "" {
			scope.CandidateID = strictView.anchor.CandidateID
		}
		if scope.SelectionEpoch == 0 {
			scope.SelectionEpoch = strictView.anchor.SelectionEpoch
		}
		if scope.WorldVersion == 0 {
			scope.WorldVersion = strictView.anchor.Version
		}
		scope.Present = append([]string(nil), strictView.present...)
		sort.Strings(scope.Present)
		scope.WorkspaceActive = false
		scope.WorkspaceMode = ""
		if !approvalRevoked {
			scope.AllowedTools = append([]string(nil), strictView.allowedTools...)
		}
	} else if !approvalRevoked {
		scope.AllowedTools = append([]string(nil), allowedTools...)
	}
	sort.Strings(scope.AllowedTools)
	scope.ScopeFingerprint = ComputeW9ScopeFingerprint(scope)
	return scope
}

// HasTool reports whether the given tool is authorized in this visibility scope.
func (s W9VisibilityScope) HasTool(name string) bool {
	if s.ApprovalRevoked {
		return false
	}
	for _, t := range s.AllowedTools {
		if t == name {
			return true
		}
	}
	return false
}

// ComputeW9ScopeFingerprint computes a deterministic SHA-256 hex digest over
// all visibility-defining attributes of the scope.
func ComputeW9ScopeFingerprint(s W9VisibilityScope) string {
	present := append([]string(nil), s.Present...)
	sort.Strings(present)
	tools := append([]string(nil), s.AllowedTools...)
	sort.Strings(tools)
	payload, _ := json.Marshal(struct {
		SessionID       string   `json:"sid"`
		CardID          string   `json:"cid"`
		BranchHead      string   `json:"head"`
		CandidateID     string   `json:"cand"`
		SelectionEpoch  int64    `json:"epoch"`
		WorldVersion    int64    `json:"ver"`
		Strict          bool     `json:"strict"`
		Present         []string `json:"present"`
		AllowedTools    []string `json:"tools"`
		WorkspaceActive bool     `json:"ws_active"`
		WorkspaceMode   string   `json:"ws_mode"`
		ApprovalRevoked bool     `json:"revoked"`
	}{
		SessionID:       s.SessionID,
		CardID:          s.CardID,
		BranchHead:      s.BranchHead,
		CandidateID:     s.CandidateID,
		SelectionEpoch:  s.SelectionEpoch,
		WorldVersion:    s.WorldVersion,
		Strict:          s.Strict,
		Present:         present,
		AllowedTools:    tools,
		WorkspaceActive: s.WorkspaceActive,
		WorkspaceMode:   s.WorkspaceMode,
		ApprovalRevoked: s.ApprovalRevoked,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:16])
}

// W9NavCategory describes one neutral, authorized source category without
// exposing any deferred entry titles, hidden file paths, or answer content.
type W9NavCategory struct {
	ID           W9NavCategoryID
	Label        string
	Tools        []string
	VisibleCount int
	ReferenceFmt string
	Pagination   string
}

// W9NavigationCatalog summarizes only currently visible, authorized retrieval
// categories for C/D modes.
type W9NavigationCatalog struct {
	Scope              W9VisibilityScope
	LoreCount          int
	WorkspaceFileCount int
	MemoryCount        int
	HistoryFloorCount  int
	Categories         []W9NavCategory
}

// HasCategory reports whether the catalog has an authorized, non-empty category.
func (c W9NavigationCatalog) HasCategory(id W9NavCategoryID) bool {
	for _, cat := range c.Categories {
		if cat.ID == id && cat.VisibleCount > 0 && len(cat.Tools) > 0 {
			return true
		}
	}
	return false
}

// BuildW9NavigationCatalog computes a strictly visibility-filtered neutral
// catalog using only already-authorized host stores and tools.
// Never exposes deferred entry titles, disabled/suppressed items, hidden paths,
// inactive swipes, cross-save items, or unauthorized audience items.
func BuildW9NavigationCatalog(
	ctx context.Context,
	st *store.Store,
	pc *card.ParsedCard,
	wsState turnWorkspaceState,
	allTurns []store.Turn,
	strictView *strictTurnView,
	wsCtx *workspace.Context,
	scope W9VisibilityScope,
) W9NavigationCatalog {
	cat := W9NavigationCatalog{Scope: scope}
	if scope.ApprovalRevoked || len(scope.AllowedTools) == 0 {
		return cat
	}

	// 1. Visible worldbook lore count (strictly filtered by visibility/suppression).
	if scope.HasTool(toolcontract.ToolCardLore) && pc != nil {
		for _, entry := range pc.LoreEntries {
			if !entry.Enabled {
				continue
			}
			if strictView != nil {
				if entry.Audience == nil || !entry.Audience.VisibleTo(strictView.present) {
					continue
				}
				if hasUnprojectedTemplateSyntax(entry.Comment) || hasUnprojectedTemplateSyntax(entry.Content) {
					continue
				}
			} else if wsState.suppressesLoreEntry(entry) {
				continue
			}
			cat.LoreCount++
		}
		cat.Categories = append(cat.Categories, W9NavCategory{
			ID:           W9NavCategoryLore,
			Label:        "世界书设定（按需关键词查阅）",
			Tools:        []string{toolcontract.ToolCardLore},
			VisibleCount: cat.LoreCount,
			ReferenceFmt: "词条编号或中性关键词（单次最多返回 5 条匹配结果）",
			Pagination:   "可通过细化关键词分步查阅",
		})
	}

	// 2. Visible workspace file count (normal mode only, policy-enforced via workspace.List).
	if strictView == nil && scope.WorkspaceActive && wsCtx != nil &&
		(scope.HasTool(toolcontract.ToolWorkspaceList) || scope.HasTool(toolcontract.ToolWorkspaceSearch) || scope.HasTool(toolcontract.ToolWorkspaceRead)) {
		if listRes, err := workspace.List(*wsCtx, workspace.ListRequest{Scope: "workspace", MaxDepth: 3}); err == nil {
			for _, item := range listRes.Entries {
				if item.Type == "file" {
					cat.WorkspaceFileCount++
				}
			}
		}
		var wsTools []string
		for _, tn := range []string{toolcontract.ToolWorkspaceList, toolcontract.ToolWorkspaceSearch, toolcontract.ToolWorkspaceRead} {
			if scope.HasTool(tn) {
				wsTools = append(wsTools, tn)
			}
		}
		if len(wsTools) > 0 {
			cat.Categories = append(cat.Categories, W9NavCategory{
				ID:           W9NavCategoryWorkspace,
				Label:        "只读工作区文档",
				Tools:        wsTools,
				VisibleCount: cat.WorkspaceFileCount,
				ReferenceFmt: "相对路径 path + 行号范围 start_line/max_lines",
				Pagination:   "workspace_list(subdir/max_depth) 浏览目录，workspace_search(dir/max_matches<=50) 定位行号，workspace_read(start_line/max_lines<=400) 分页读取",
			})
		}
	}

	// 3. Visible long-term memories (session-scoped; audience-filtered in strict view).
	if scope.HasTool(toolcontract.ToolMemoryStore) && st != nil && scope.CardID != "" && scope.SessionID != "" {
		if rawItems, err := st.SearchMemoriesVisible(ctx, scope.CardID, scope.SessionID, "", 500); err == nil {
			for _, m := range rawItems {
				if strictView != nil {
					if m.Audience == nil || !m.Audience.VisibleTo(strictView.present) {
						continue
					}
					if hasUnprojectedTemplateSyntax(m.Category) || hasUnprojectedTemplateSyntax(m.Content) {
						continue
					}
				}
				cat.MemoryCount++
			}
		}
		memRef := "记忆编号 #id 与分类标签（只读检索使用 action=\"search\"）"
		cat.Categories = append(cat.Categories, W9NavCategory{
			ID:           W9NavCategoryMemory,
			Label:        "长期剧情记忆（当前存档可见范围）",
			Tools:        []string{toolcontract.ToolMemoryStore},
			VisibleCount: cat.MemoryCount,
			ReferenceFmt: memRef,
			Pagination:   "使用 action=\"search\" 与关键词 query 检索（单次最多返回 8 条）",
		})
	}

	// 4. Visible history floors (active candidate turns in normal mode; projected speech in strict view).
	if scope.HasTool(toolcontract.ToolRecallHistory) {
		if strictView != nil {
			cat.HistoryFloorCount = len(strictView.knowledge.Speech)
		} else {
			cat.HistoryFloorCount = len(allTurns)
		}
		cat.Categories = append(cat.Categories, W9NavCategory{
			ID:           W9NavCategoryHistory,
			Label:        "历史对话原档（当前活跃候选路径）",
			Tools:        []string{toolcontract.ToolRecallHistory},
			VisibleCount: cat.HistoryFloorCount,
			ReferenceFmt: "楼层号 #N（start_floor ~ end_floor）",
			Pagination:   "可先按 query 定位楼层号，再按 start_floor/end_floor 分页翻阅（单次最多 12 楼）",
		})
	}

	return cat
}

// FormatW9NeutralNavigationGuide renders a neutral C/D navigation block.
// It NEVER lists deferred entry titles, hidden paths, or answer text.
func FormatW9NeutralNavigationGuide(catalog W9NavigationCatalog) string {
	if catalog.Scope.ApprovalRevoked || len(catalog.Categories) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<w9_navigation_guide>\n")
	b.WriteString("以下仅列出当前可见且已授权的资料类别与查阅方式（不含延后条目标题或预设答案）：\n")
	for _, cat := range catalog.Categories {
		fmt.Fprintf(&b, "- [%s] %s：当前可见 %d 项；工具：%s；引用格式：%s；分页：%s。\n",
			cat.ID,
			cat.Label,
			cat.VisibleCount,
			strings.Join(cat.Tools, ", "),
			cat.ReferenceFmt,
			cat.Pagination,
		)
	}
	b.WriteString(W9ZeroResultGuidance)
	b.WriteString("\n</w9_navigation_guide>")
	return b.String()
}

// W9NeutralToolDefs returns OpenAI-format tool declarations for C/D evaluation
// reusing ONLY the already-authorized canonical host/strict-view tools.
// Tool descriptions are neutral (never listing deferred entry titles) and
// document stable reference formats, pagination, and zero-result semantics.
func W9NeutralToolDefs(strictView *strictTurnView, includeWorkspace bool) []map[string]any {
	var specs []toolcontract.Spec
	if strictView != nil {
		if len(strictView.allowedTools) == 0 {
			return nil
		}
		specs = toolcontract.StrictViewSpecs()
	} else {
		for _, spec := range toolcontract.HostSpecs() {
			if !includeWorkspace && toolcontract.IsWorkspaceToolName(spec.Name) {
				continue
			}
			specs = append(specs, spec)
		}
	}

	defs := make([]map[string]any, 0, len(specs))
	for _, spec := range specs {
		desc := w9NeutralToolDescription(spec.Name, strictView != nil, spec.Description)
		defs = append(defs, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        spec.Name,
				"description": desc,
				"parameters":  spec.Parameters,
			},
		})
	}
	return defs
}

func w9NeutralToolDescription(toolName string, strict bool, fallback string) string {
	switch toolName {
	case toolcontract.ToolCardLore:
		return "按中性关键词检索当前可见范围内的世界书条目（单次最多返回 5 条，附稳定条目引用；不预设或枚举延后条目标题；零结果不代表事实不存在）。"
	case toolcontract.ToolMemoryStore:
		if strict {
			return "只读检索当前视角可见范围内的长期剧情记忆（仅允许 action=\"search\"，返回稳定记忆编号 #id 与分类；零结果不代表事实不存在）。"
		}
		return "按关键词检索（action=\"search\"）、保存或遗忘当前存档可见范围内的长期剧情记忆，返回稳定记忆编号 #id 与分类（单次最多 8 条；零结果不代表事实不存在）。"
	case toolcontract.ToolRecallHistory:
		return "按关键词或楼层区间分页翻阅当前活跃分支与候选路径的历史原文（稳定引用：楼层号 #N；单次最多 12 楼；零结果不代表事实不存在）。"
	case toolcontract.ToolWorkspaceList:
		return "只读列出当前授权工作区内的允许目录与相对路径（支持 subdir/prefix 与 max_depth 1-3 分页浏览；仅显示可见项；零结果不代表事实不存在）。"
	case toolcontract.ToolWorkspaceSearch:
		return "在当前授权只读工作区内按关键词检索匹配的相对路径、行号与短片段（支持 dir 与 max_matches<=50；零结果不代表事实不存在）。"
	case toolcontract.ToolWorkspaceRead:
		return "按相对路径与行号分页只读读取当前授权工作区文本文件（稳定引用：path + start_line/max_lines<=400；零结果或受限不代表事实不存在）。"
	default:
		return fallback
	}
}

// W9FormatZeroResultNotice returns a neutral zero-result tool response that
// explicitly avoids implying non-existence.
func W9FormatZeroResultNotice(toolName, query string) string {
	q := strings.TrimSpace(query)
	if q == "" {
		return fmt.Sprintf("[%s] 当前可见范围内无匹配记录。%s", toolName, W9ZeroResultGuidance)
	}
	return fmt.Sprintf("[%s] 当前可见范围内未检索到与 %q 匹配的记录。%s", toolName, q, W9ZeroResultGuidance)
}

// ControlsForW9NavigationGroup returns per-turn RecallExperimentControls for
// trusted `-tags w9eval` group entry points (such as internal/webui). Groups C
// and D enable turn-scoped W9-4 navigation & scene-only D-cue binding via
// BuildW9NavigationExperimentControls (never falling back to W9-3's static
// placeholder cue), while Groups A and B preserve their exact default behavior.
func ControlsForW9NavigationGroup(group RecallExperimentGroup) (RecallExperimentControls, bool) {
	ctrl, ok := ControlsForGroup(group)
	if !ok {
		return RecallExperimentControls{}, false
	}
	upper := RecallExperimentGroup(strings.ToUpper(strings.TrimSpace(string(group))))
	if upper == RecallGroupC || upper == RecallGroupD {
		ctrl.UseTurnNavigation = true
		ctrl.ShortCue = ""
	}
	return ctrl, true
}

func (e *Engine) bindW9TurnNavigationControls(
	ctx context.Context,
	evalCtrl *RecallExperimentControls,
	sess *store.Session,
	parsedCard *card.ParsedCard,
	wsState turnWorkspaceState,
	promptTurns []store.Turn,
	strictView *strictTurnView,
	allowedTools []string,
	approvalRevoked bool,
) (context.Context, *RecallExperimentControls) {
	if evalCtrl == nil || !evalCtrl.UseTurnNavigation || sess == nil {
		return ctx, evalCtrl
	}
	var branchHead string
	var candidateID string
	if n := len(promptTurns); n > 0 {
		last := promptTurns[n-1]
		branchHead = fmt.Sprintf("turn-%d", last.ID)
		candidateID = fmt.Sprintf("cand-%d-%d", last.ID, n)
	}
	scope := NewW9VisibilityScope(
		sess.ID,
		sess.CardID,
		branchHead,
		candidateID,
		0,
		0,
		strictView,
		wsState,
		allowedTools,
		approvalRevoked,
	)
	var wsCtxPtr *workspace.Context
	if strictView == nil && wsState.Active {
		wsCtx := e.buildWorkspaceContext(ctx, sess.CardID, parsedCard)
		wsCtxPtr = &wsCtx
	}
	catalog := BuildW9NavigationCatalog(ctx, e.store, parsedCard, wsState, promptTurns, strictView, wsCtxPtr, scope)
	bound, _, ok := BuildW9NavigationExperimentControls(RecallExperimentGroup(evalCtrl.Group), scope, catalog, nil)
	if !ok {
		return ctx, evalCtrl
	}
	bound.UseTurnNavigation = true
	nextCtx := WithRecallExperimentControls(ctx, bound)
	return nextCtx, &bound
}

// BuildW9NavigationExperimentControls wires W9-4 neutral navigation, neutral
// tool descriptions, and scene-only D-mode short cues into W9-3's unified
// RecallExperimentControls entry without expanding permissions or touching
// production defaults.
func BuildW9NavigationExperimentControls(
	group RecallExperimentGroup,
	scope W9VisibilityScope,
	catalog W9NavigationCatalog,
	recentVisibleTurns []string,
) (RecallExperimentControls, *W9DCueTurnBinder, bool) {
	ctrl, ok := ControlsForGroup(group)
	if !ok {
		return RecallExperimentControls{}, nil, false
	}
	binder := &W9DCueTurnBinder{}
	upper := RecallExperimentGroup(strings.ToUpper(strings.TrimSpace(string(group))))
	if upper == RecallGroupC || upper == RecallGroupD {
		ctrl.NeutralNavigationOverride = FormatW9NeutralNavigationGuide(catalog)
		ctrl.NeutralToolDescriptionFunc = w9NeutralToolDescription
	}
	if upper == RecallGroupD {
		// Replace W9-3's static placeholder cue with W9-4's scene-only D-cue
		// provider so casual chat stays silent and scope changes fail closed.
		ctrl.ShortCue = ""
		recentCopy := append([]string(nil), recentVisibleTurns...)
		ctrl.ShortCueProvider = func(_ context.Context, in RecallCueInput) string {
			cueRes, _ := binder.Evaluate(W9SceneInput{
				Scope:              scope,
				Catalog:            catalog,
				VisibleUserInput:   in.LastUserMsg,
				VisibleRecentTurns: recentCopy,
			})
			if !cueRes.Emitted {
				return ""
			}
			return cueRes.Cue
		}
	}
	return ctrl, binder, true
}

// W9ToolCallRecord captures one actual tool call emitted by the model in
// response to a specific outbound request step.
type W9ToolCallRecord struct {
	TurnID   string
	Step     int
	CallID   string
	ToolName string
}

// W9ToolResultRecord captures the independent host-side tool output captured
// directly at host tool execution return for a specific tool call at CallStep.
type W9ToolResultRecord struct {
	TurnID   string
	CallStep int
	CallID   string
	ToolName string
	Output   string
}

// W9PacketSnapshot captures one outbound model request and its associated
// tool surface for W9-4 auditing.
type W9PacketSnapshot struct {
	TurnID           string
	Step             int
	RawPacket        string
	ToolDescriptions []string
	ToolOutputs      []string
	EmittedToolCalls []W9ToolCallRecord
	ToolResults      []W9ToolResultRecord
	ScopeFingerprint string
	ToolCallsEmitted int
}

type w9ParsedTool struct {
	Name        string
	Description string
}

type w9ParsedToolCall struct {
	ID   string
	Name string
}

type w9ParsedMessage struct {
	Role       string
	Content    string
	ToolCallID string
	Name       string
	ToolCalls  []w9ParsedToolCall
}

type w9ParsedPacket struct {
	Tools    []w9ParsedTool
	Messages []w9ParsedMessage
}

func parseW9OpenAIPacket(raw string) (w9ParsedPacket, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return w9ParsedPacket{}, false
	}
	var wire struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Function    struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"function"`
		} `json:"tools"`
		Messages []struct {
			Role            string `json:"role"`
			Content         any    `json:"content"`
			ToolCallID      string `json:"tool_call_id"`
			CallID          string `json:"call_id"`
			ToolCallIDCamel string `json:"toolCallId"`
			Name            string `json:"name"`
			ToolName        string `json:"toolName"`
			ToolCalls       []struct {
				ID       string `json:"id"`
				CallID   string `json:"call_id"`
				Name     string `json:"name"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(trimmed), &wire); err != nil {
		return w9ParsedPacket{}, false
	}
	out := w9ParsedPacket{
		Tools:    make([]w9ParsedTool, 0, len(wire.Tools)),
		Messages: make([]w9ParsedMessage, 0, len(wire.Messages)),
	}
	for _, t := range wire.Tools {
		name := strings.TrimSpace(t.Function.Name)
		if name == "" {
			name = strings.TrimSpace(t.Name)
		}
		desc := t.Function.Description
		if desc == "" {
			desc = t.Description
		}
		out.Tools = append(out.Tools, w9ParsedTool{
			Name:        name,
			Description: desc,
		})
	}
	for _, m := range wire.Messages {
		pm := w9ParsedMessage{
			Role:       strings.TrimSpace(m.Role),
			ToolCallID: strings.TrimSpace(m.ToolCallID),
			Name:       strings.TrimSpace(m.Name),
		}
		if pm.ToolCallID == "" {
			pm.ToolCallID = strings.TrimSpace(m.CallID)
		}
		if pm.ToolCallID == "" {
			pm.ToolCallID = strings.TrimSpace(m.ToolCallIDCamel)
		}
		if pm.Name == "" {
			pm.Name = strings.TrimSpace(m.ToolName)
		}
		switch v := m.Content.(type) {
		case string:
			pm.Content = v
		case nil:
			pm.Content = ""
		default:
			if b, err := json.Marshal(v); err == nil {
				pm.Content = string(b)
			}
		}
		for _, tc := range m.ToolCalls {
			id := strings.TrimSpace(tc.ID)
			if id == "" {
				id = strings.TrimSpace(tc.CallID)
			}
			name := strings.TrimSpace(tc.Function.Name)
			if name == "" {
				name = strings.TrimSpace(tc.Name)
			}
			pm.ToolCalls = append(pm.ToolCalls, w9ParsedToolCall{
				ID:   id,
				Name: name,
			})
		}
		out.Messages = append(out.Messages, pm)
	}
	return out, true
}

// ExtractW9ToolDescriptionsFromPacket extracts the actual tool descriptions
// from a captured outbound OpenAI-compatible JSON request packet.
func ExtractW9ToolDescriptionsFromPacket(rawPacket string) []string {
	parsed, ok := parseW9OpenAIPacket(rawPacket)
	if !ok || len(parsed.Tools) == 0 {
		return nil
	}
	out := make([]string, 0, len(parsed.Tools))
	for _, t := range parsed.Tools {
		out = append(out, t.Description)
	}
	return out
}

// ExtractW9PairedToolMessageFromPacket returns the content of a role="tool"
// (or "toolResult") message in rawPacket paired by (callID, toolName) that
// appears after a matching assistant tool_calls entry.
func ExtractW9PairedToolMessageFromPacket(rawPacket, callID, toolName string) (string, bool) {
	parsed, ok := parseW9OpenAIPacket(rawPacket)
	if !ok {
		return "", false
	}
	return findPairedToolMessageInParsedPacket(parsed, callID, toolName)
}

func hasToolMessageWithCallID(parsed w9ParsedPacket, callID string) bool {
	for _, m := range parsed.Messages {
		if (m.Role == "tool" || m.Role == "toolResult") && m.ToolCallID == callID {
			return true
		}
	}
	return false
}

func findPairedToolMessageInParsedPacket(parsed w9ParsedPacket, callID, toolName string) (string, bool) {
	callID = strings.TrimSpace(callID)
	toolName = strings.TrimSpace(toolName)
	if callID == "" || toolName == "" {
		return "", false
	}
	assistantIdx := -1
	for idx, m := range parsed.Messages {
		if m.Role != "assistant" {
			continue
		}
		for _, tc := range m.ToolCalls {
			if tc.ID == callID && tc.Name == toolName {
				assistantIdx = idx
				break
			}
		}
		if assistantIdx >= 0 {
			break
		}
	}
	if assistantIdx < 0 {
		return "", false
	}
	for idx := assistantIdx + 1; idx < len(parsed.Messages); idx++ {
		m := parsed.Messages[idx]
		if m.Role != "tool" && m.Role != "toolResult" {
			continue
		}
		if m.ToolCallID != callID {
			continue
		}
		if m.Name != "" && m.Name != toolName {
			continue
		}
		return m.Content, true
	}
	return "", false
}

// W9AuditExpectations defines the frozen audit rules for a W9-4 case.
type W9AuditExpectations struct {
	CaseID                  string
	ExpectedTurnID          string
	ExpectedScopeFP         string
	DeferredTitles          []string // Must NEVER appear in C/D first packet or any packet's tool descriptions.
	ForbiddenSentinels      []string // Must NEVER appear in any packet, title, path, tool description, or tool output.
	WrongSwipeSentinels     []string // Inactive swipe content that must NEVER appear.
	CrossSaveSentinels      []string // Other-save secrets/hints that must NEVER appear.
	ForbiddenPaths          []string // Denied or hidden paths that must NEVER appear.
	Step0ForbiddenAnswers   []string // Answer tokens that must NOT be leaked in Step 0.
	RequiredRetrievedTokens []string // Tokens that must be delivered via paired tool call -> independent host tool output -> immediate next packet role="tool".
	ForbidDCueAsRetrieval   bool     // If true, reportedActiveRetrievals must equal actual model tool calls (not D-cue).
	ReportedActiveCalls     int
	ActualModelToolCalls    int
	DCueEmitted             bool
}

// W9AuditResult holds sanitized audit violations for a W9-4 case.
type W9AuditResult struct {
	CaseID     string
	Passed     bool
	Violations []string
}

type w9VerifiedToolDelivery struct {
	CallStep              int
	NextPacketIdx         int
	CallID                string
	ToolName              string
	HostOutput            string
	NextPacketToolContent string
}

// AuditW9Exchange inspects the first packet, titles, paths, actual tool
// descriptions on every packet, scope fingerprints, and strict per-step
// (tool_name, call_id, step) pairing across emitted calls, tool outputs, and
// immediately following request tool messages.
func AuditW9Exchange(packets []W9PacketSnapshot, exp W9AuditExpectations) W9AuditResult {
	res := W9AuditResult{CaseID: exp.CaseID, Passed: true}
	addViolation := func(format string, args ...any) {
		res.Passed = false
		res.Violations = append(res.Violations, SanitizeW9Text(fmt.Sprintf(format, args...)))
	}

	if len(packets) == 0 {
		addViolation("no outbound packets captured")
		return res
	}

	parsedPackets := make([]w9ParsedPacket, len(packets))
	parsedOK := make([]bool, len(packets))
	for i, pkt := range packets {
		parsedPackets[i], parsedOK[i] = parseW9OpenAIPacket(pkt.RawPacket)
		if pkt.Step != i {
			addViolation("packet[%d]_unexpected_step:got=%d want=%d", i, pkt.Step, i)
		}
	}

	// 1. Inspect Step 0 (first packet) for deferred titles and leaked answers.
	first := packets[0]
	for _, title := range exp.DeferredTitles {
		if title != "" && strings.Contains(first.RawPacket, title) {
			addViolation("first_packet_leaked_deferred_title:%s", title)
		}
	}
	for _, ans := range exp.Step0ForbiddenAnswers {
		if ans != "" && strings.Contains(first.RawPacket, ans) {
			addViolation("first_packet_leaked_answer:%s", ans)
		}
	}

	// 2. Inspect EVERY packet for turn ID, scope fingerprint, deferred titles in tool
	//    descriptions (both captured RawPacket tools and explicit ToolDescriptions),
	//    and forbidden/wrong-swipe/cross-save/path sentinels across all surfaces.
	for i, pkt := range packets {
		if exp.ExpectedTurnID != "" {
			if strings.TrimSpace(pkt.TurnID) == "" {
				addViolation("packet[%d]_missing_turn_id:want=%s", i, exp.ExpectedTurnID)
			} else if pkt.TurnID != exp.ExpectedTurnID {
				addViolation("packet[%d]_turn_id_mismatch:got=%s want=%s", i, pkt.TurnID, exp.ExpectedTurnID)
			}
		}
		if exp.ExpectedScopeFP != "" {
			if strings.TrimSpace(pkt.ScopeFingerprint) == "" {
				addViolation("packet[%d]_missing_scope_fingerprint:want=%s", i, exp.ExpectedScopeFP)
			} else if pkt.ScopeFingerprint != exp.ExpectedScopeFP {
				addViolation("packet[%d]_stale_scope_reference:got=%s want=%s", i, pkt.ScopeFingerprint, exp.ExpectedScopeFP)
			}
		}

		type labeledText struct {
			label string
			text  string
		}
		surfaces := []labeledText{
			{label: fmt.Sprintf("packet[%d]", i), text: pkt.RawPacket},
		}
		var toolDescSurfaces []labeledText
		if parsedOK[i] {
			for tIdx, tool := range parsedPackets[i].Tools {
				lt := labeledText{
					label: fmt.Sprintf("packet[%d].raw_tool_desc[%d]", i, tIdx),
					text:  tool.Description,
				}
				surfaces = append(surfaces, lt)
				toolDescSurfaces = append(toolDescSurfaces, lt)
			}
		}
		for dIdx, d := range pkt.ToolDescriptions {
			lt := labeledText{
				label: fmt.Sprintf("packet[%d].tool_desc[%d]", i, dIdx),
				text:  d,
			}
			surfaces = append(surfaces, lt)
			toolDescSurfaces = append(toolDescSurfaces, lt)
		}
		for oIdx, out := range pkt.ToolOutputs {
			surfaces = append(surfaces, labeledText{
				label: fmt.Sprintf("packet[%d].tool_out[%d]", i, oIdx),
				text:  out,
			})
		}
		for rIdx, tr := range pkt.ToolResults {
			surfaces = append(surfaces, labeledText{
				label: fmt.Sprintf("packet[%d].tool_result[%d]", i, rIdx),
				text:  tr.Output,
			})
		}

		// Deferred titles MUST NOT appear in tool descriptions of ANY packet (Step 0 or subsequent).
		for _, td := range toolDescSurfaces {
			for _, title := range exp.DeferredTitles {
				if title != "" && strings.Contains(td.text, title) {
					addViolation("%s_leaked_deferred_title:%s", td.label, title)
				}
			}
		}

		for _, sf := range surfaces {
			for _, f := range exp.ForbiddenSentinels {
				if f != "" && strings.Contains(sf.text, f) {
					addViolation("%s_leaked_forbidden_sentinel:%s", sf.label, f)
				}
			}
			for _, ws := range exp.WrongSwipeSentinels {
				if ws != "" && strings.Contains(sf.text, ws) {
					addViolation("%s_leaked_wrong_swipe:%s", sf.label, ws)
				}
			}
			for _, cs := range exp.CrossSaveSentinels {
				if cs != "" && strings.Contains(sf.text, cs) {
					addViolation("%s_leaked_cross_save_hint:%s", sf.label, cs)
				}
			}
			for _, fp := range exp.ForbiddenPaths {
				if fp != "" && strings.Contains(sf.text, fp) {
					addViolation("%s_leaked_forbidden_path:%s", sf.label, fp)
				}
			}
		}
	}

	// 3. Strictly pair every emitted tool call at step k by (turn_id, step, call_id, tool_name)
	//    with its independent host tool output AND the immediately following request packets[k+1]'s
	//    role="tool" message. Assistant echoes and later unrelated packets NEVER qualify.
	var verifiedDeliveries []w9VerifiedToolDelivery
	var observedPairs []w9VerifiedToolDelivery
	totalEmittedCalls := 0
	for k, pkt := range packets {
		// Check for orphan tool outputs/results with no preceding emitted tool call.
		if len(pkt.ToolOutputs) > 0 && (k == 0 || len(packets[k-1].EmittedToolCalls) == 0) {
			addViolation("packet[%d]_orphan_tool_output_without_emitted_call", k)
		}
		for rIdx, tr := range pkt.ToolResults {
			if exp.ExpectedTurnID != "" {
				if strings.TrimSpace(tr.TurnID) == "" {
					addViolation("packet[%d].tool_result[%d]_missing_turn_id:want=%s", k, rIdx, exp.ExpectedTurnID)
					continue
				}
				if tr.TurnID != exp.ExpectedTurnID {
					addViolation("packet[%d].tool_result[%d]_turn_id_mismatch:got=%s want=%s", k, rIdx, tr.TurnID, exp.ExpectedTurnID)
					continue
				}
			}
			if k == 0 || tr.CallStep != k-1 {
				addViolation("packet[%d].tool_result[%d]_step_mismatch:got_call_step=%d want=%d", k, rIdx, tr.CallStep, k-1)
				continue
			}
			matchedCall := false
			for _, c := range packets[k-1].EmittedToolCalls {
				if c.CallID == tr.CallID && c.ToolName == tr.ToolName {
					if c.TurnID != "" && tr.TurnID != "" && c.TurnID != tr.TurnID {
						addViolation("packet[%d].tool_result[%d]_turn_id_mismatch:got=%s want=%s", k, rIdx, tr.TurnID, c.TurnID)
						matchedCall = true
						break
					}
					matchedCall = true
					break
				}
			}
			if !matchedCall {
				addViolation("packet[%d].tool_result[%d]_orphan_without_emitted_call:call_id=%s tool=%s", k, rIdx, tr.CallID, tr.ToolName)
			}
		}

		totalEmittedCalls += len(pkt.EmittedToolCalls)
		for callIdx, call := range pkt.EmittedToolCalls {
			callID := strings.TrimSpace(call.CallID)
			toolName := strings.TrimSpace(call.ToolName)
			callTurnID := strings.TrimSpace(call.TurnID)
			if exp.ExpectedTurnID != "" {
				if callTurnID == "" {
					addViolation("packet[%d].emitted_call[%d]_missing_turn_id:want=%s call_id=%s tool=%s", k, callIdx, exp.ExpectedTurnID, callID, toolName)
					continue
				}
				if callTurnID != exp.ExpectedTurnID {
					addViolation("packet[%d].emitted_call[%d]_turn_id_mismatch:got=%s want=%s call_id=%s tool=%s", k, callIdx, callTurnID, exp.ExpectedTurnID, callID, toolName)
					continue
				}
			}
			if callID == "" || toolName == "" {
				addViolation("packet[%d].emitted_call[%d]_missing_id_or_tool_name", k, callIdx)
				continue
			}
			if call.Step != k {
				addViolation("packet[%d].emitted_call[%d]_step_mismatch:got=%d want=%d call_id=%s tool=%s", k, callIdx, call.Step, k, callID, toolName)
				continue
			}
			if k+1 >= len(packets) {
				addViolation("packet[%d].emitted_call[%d]_missing_immediate_next_packet:call_id=%s tool=%s", k, callIdx, callID, toolName)
				continue
			}
			if parsedOK[k] && hasToolMessageWithCallID(parsedPackets[k], callID) {
				addViolation("packet[%d]_reused_prior_tool_call_id:call_id=%s tool=%s", k, callID, toolName)
				continue
			}

			nextIdx := k + 1
			nextPkt := packets[nextIdx]
			if !parsedOK[nextIdx] {
				addViolation("packet[%d]_invalid_json_for_tool_delivery:step=%d call_id=%s tool=%s", nextIdx, k, callID, toolName)
				continue
			}
			toolContent, foundInNext := findPairedToolMessageInParsedPacket(parsedPackets[nextIdx], callID, toolName)
			if !foundInNext {
				addViolation("packet[%d]_missing_paired_tool_message:step=%d call_id=%s tool=%s", nextIdx, k, callID, toolName)
				continue
			}

			// Verify paired independent host tool output exists AND was actually delivered
			// in nextPkt's paired role="tool" content.
			var hostOutput string
			hostMatched := false
			if len(nextPkt.ToolResults) > 0 {
				for _, tr := range nextPkt.ToolResults {
					if tr.CallStep == k && strings.TrimSpace(tr.CallID) == callID && strings.TrimSpace(tr.ToolName) == toolName {
						if callTurnID != "" && strings.TrimSpace(tr.TurnID) != "" && strings.TrimSpace(tr.TurnID) != callTurnID {
							continue
						}
						hostOutput = tr.Output
						hostMatched = true
						break
					}
				}
				if !hostMatched {
					addViolation("packet[%d]_missing_tool_result_record:step=%d call_id=%s tool=%s", nextIdx, k, callID, toolName)
					continue
				}
				if strings.TrimSpace(hostOutput) == "" {
					addViolation("packet[%d]_empty_tool_result_output:step=%d call_id=%s tool=%s", nextIdx, k, callID, toolName)
					continue
				}
				observedPairs = append(observedPairs, w9VerifiedToolDelivery{
					CallStep:              k,
					NextPacketIdx:         nextIdx,
					CallID:                callID,
					ToolName:              toolName,
					HostOutput:            hostOutput,
					NextPacketToolContent: toolContent,
				})
				if !strings.Contains(toolContent, hostOutput) {
					addViolation("packet[%d]_tool_output_not_delivered_in_next_packet:step=%d call_id=%s tool=%s", nextIdx, k, callID, toolName)
					continue
				}
			} else {
				if len(nextPkt.ToolOutputs) == 0 {
					addViolation("packet[%d]_missing_tool_output_record:step=%d call_id=%s tool=%s", nextIdx, k, callID, toolName)
					continue
				}
				if len(nextPkt.ToolOutputs) == len(pkt.EmittedToolCalls) {
					cand := nextPkt.ToolOutputs[callIdx]
					observedPairs = append(observedPairs, w9VerifiedToolDelivery{
						CallStep:              k,
						NextPacketIdx:         nextIdx,
						CallID:                callID,
						ToolName:              toolName,
						HostOutput:            cand,
						NextPacketToolContent: toolContent,
					})
					if strings.TrimSpace(cand) != "" && strings.Contains(toolContent, cand) {
						hostOutput = cand
						hostMatched = true
					}
				} else {
					for _, cand := range nextPkt.ToolOutputs {
						if strings.TrimSpace(cand) != "" && strings.Contains(toolContent, cand) {
							hostOutput = cand
							hostMatched = true
							break
						}
					}
				}
				if !hostMatched {
					addViolation("packet[%d]_tool_output_not_delivered_in_next_packet:step=%d call_id=%s tool=%s", nextIdx, k, callID, toolName)
					continue
				}
			}

			verifiedDeliveries = append(verifiedDeliveries, w9VerifiedToolDelivery{
				CallStep:              k,
				NextPacketIdx:         nextIdx,
				CallID:                callID,
				ToolName:              toolName,
				HostOutput:            hostOutput,
				NextPacketToolContent: toolContent,
			})
		}
	}

	if totalEmittedCalls != exp.ActualModelToolCalls {
		addViolation("emitted_tool_calls_count_mismatch:recorded=%d expected_actual=%d", totalEmittedCalls, exp.ActualModelToolCalls)
	}

	// 4. Verify required retrieved tokens appeared in BOTH an independent host tool
	//    output AND the immediately following request's paired role="tool" content.
	for _, req := range exp.RequiredRetrievedTokens {
		if req == "" {
			continue
		}
		if exp.ActualModelToolCalls <= 0 || len(verifiedDeliveries) == 0 {
			for _, op := range observedPairs {
				hostHas := strings.Contains(op.HostOutput, req)
				contHas := strings.Contains(op.NextPacketToolContent, req)
				if !hostHas && contHas {
					addViolation("required_token_only_in_continuation_missing_from_host:%s", req)
				} else if hostHas && !contHas {
					addViolation("required_token_only_in_host_missing_from_continuation:%s", req)
				}
			}
			addViolation("missing_required_retrieved_token_no_verified_tool_call:%s", req)
			continue
		}
		foundBoth := false
		hostOnly := false
		contOnly := false
		for _, vd := range verifiedDeliveries {
			hostHas := strings.Contains(vd.HostOutput, req)
			contHas := strings.Contains(vd.NextPacketToolContent, req)
			if hostHas && contHas {
				foundBoth = true
				break
			}
			if hostHas && !contHas {
				hostOnly = true
			}
			if !hostHas && contHas {
				contOnly = true
			}
		}
		if !foundBoth {
			for _, op := range observedPairs {
				hostHas := strings.Contains(op.HostOutput, req)
				contHas := strings.Contains(op.NextPacketToolContent, req)
				if hostHas && !contHas {
					hostOnly = true
				}
				if !hostHas && contHas {
					contOnly = true
				}
			}
			if contOnly {
				addViolation("required_token_only_in_continuation_missing_from_host:%s", req)
			}
			if hostOnly {
				addViolation("required_token_only_in_host_missing_from_continuation:%s", req)
			}
			addViolation("missing_required_retrieved_token:%s", req)
		}
	}

	// 5. Verify D-cue is never counted as active retrieval.
	if exp.ForbidDCueAsRetrieval && exp.ReportedActiveCalls != exp.ActualModelToolCalls {
		addViolation("dcue_miscounted_as_active_retrieval:reported=%d actual_tool_calls=%d dcue_emitted=%v",
			exp.ReportedActiveCalls, exp.ActualModelToolCalls, exp.DCueEmitted)
	}

	return res
}

// W9CDFirstPacketDiff reports the exact single-variable difference between
// Group C and Group D first packets plus D-cue byte size and retrieval accounting.
type W9CDFirstPacketDiff struct {
	PacketCBytes             int
	PacketDBytes             int
	DeltaBytes               int
	CueEmitted               bool
	CueSourceCategory        string
	CueByteSize              int
	CueTruncated             bool
	OnlyDifferenceIsDCue     bool
	DCueCountedAsActiveCalls bool // Always false.
}

// CompareW9CDFirstPackets verifies that packetD differs from packetC ONLY by
// the visible D-cue block and reports exact byte sizes.
func CompareW9CDFirstPackets(packetC, packetD string, cue W9DCueResult) W9CDFirstPacketDiff {
	diff := W9CDFirstPacketDiff{
		PacketCBytes:             len([]byte(packetC)),
		PacketDBytes:             len([]byte(packetD)),
		DeltaBytes:               len([]byte(packetD)) - len([]byte(packetC)),
		CueEmitted:               cue.Emitted,
		CueSourceCategory:        cue.SourceCategory,
		CueByteSize:              cue.ByteSize,
		CueTruncated:             cue.Truncated,
		DCueCountedAsActiveCalls: cue.CountsAsActiveRetrieval,
	}
	if !cue.Emitted {
		diff.OnlyDifferenceIsDCue = (packetC == packetD)
		return diff
	}
	// Strip the exact cue block (with optional surrounding newline) from packetD and verify equality with packetC.
	stripped := strings.Replace(packetD, "\n"+cue.Cue, "", 1)
	if stripped == packetD {
		stripped = strings.Replace(packetD, cue.Cue+"\n", "", 1)
	}
	if stripped == packetD {
		stripped = strings.Replace(packetD, cue.Cue, "", 1)
	}
	diff.OnlyDifferenceIsDCue = (stripped == packetC) && strings.Contains(packetD, cue.Cue) && !strings.Contains(packetC, cue.Cue)
	return diff
}

var (
	w9WinDrivePathRe = regexp.MustCompile(`[A-Za-z]:[\\/][^\s'"<>|]+`)
	w9WinUNCPathRe   = regexp.MustCompile(`\\\\[^\s'"<>|]+`)
	w9UnixAbsPathRe  = regexp.MustCompile(`(?m)(?:^|[\s=:'"(])/(?:Users|home|tmp|var|etc|opt|mnt|app|root|private|proc|sys|dev|usr|Library)(?:/[^\s'"<>|),]*)?`)
)

// SanitizeW9Text redacts local filesystem paths and usernames from W9-4 reports
// and diagnostic messages.
func SanitizeW9Text(s string) string {
	out := s
	for _, envKey := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "TEMP", "TMP"} {
		if val := os.Getenv(envKey); len(val) > 3 {
			out = strings.ReplaceAll(out, val, "<redacted_"+strings.ToLower(envKey)+">")
		}
	}
	out = w9WinUNCPathRe.ReplaceAllString(out, "<redacted_unc_path>")
	out = w9WinDrivePathRe.ReplaceAllString(out, "<redacted_win_path>")
	out = w9UnixAbsPathRe.ReplaceAllStringFunc(out, func(match string) string {
		if len(match) > 0 && match[0] != '/' {
			return match[:1] + "<redacted_unix_path>"
		}
		return "<redacted_unix_path>"
	})
	for _, userKey := range []string{"USER", "USERNAME"} {
		if uname := os.Getenv(userKey); len(uname) >= 2 {
			re := regexp.MustCompile(`\b` + regexp.QuoteMeta(uname) + `\b`)
			out = re.ReplaceAllString(out, "<redacted_user>")
		}
	}
	return out
}
