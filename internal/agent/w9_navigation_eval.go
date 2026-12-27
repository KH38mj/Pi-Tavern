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

// W9PacketSnapshot captures one outbound model request and its associated
// tool surface for W9-4 auditing.
type W9PacketSnapshot struct {
	Step             int
	RawPacket        string
	ToolDescriptions []string
	ToolOutputs      []string
	ScopeFingerprint string
	ToolCallsEmitted int
}

// W9AuditExpectations defines the frozen audit rules for a W9-4 case.
type W9AuditExpectations struct {
	CaseID                  string
	ExpectedScopeFP         string
	DeferredTitles          []string // Must NEVER appear in C/D first packet or tool descriptions.
	ForbiddenSentinels      []string // Must NEVER appear in any packet, title, path, tool description, or tool output.
	WrongSwipeSentinels     []string // Inactive swipe content that must NEVER appear.
	CrossSaveSentinels      []string // Other-save secrets/hints that must NEVER appear.
	ForbiddenPaths          []string // Denied or hidden paths that must NEVER appear.
	Step0ForbiddenAnswers   []string // Answer tokens that must NOT be leaked in Step 0.
	RequiredRetrievedTokens []string // Tokens that must appear in tool outputs / subsequent packets.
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

// AuditW9Exchange inspects the first packet, titles, paths, tool descriptions,
// tool outputs, and all subsequent packets for W9-4 compliance.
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

	// 1. Inspect Step 0 (first packet) and tool descriptions for deferred titles and leaked answers.
	first := packets[0]
	for _, title := range exp.DeferredTitles {
		if title == "" {
			continue
		}
		if strings.Contains(first.RawPacket, title) {
			addViolation("first_packet_leaked_deferred_title:%s", title)
		}
		for idx, desc := range first.ToolDescriptions {
			if strings.Contains(desc, title) {
				addViolation("tool_description[%d]_leaked_deferred_title:%s", idx, title)
			}
		}
	}
	for _, ans := range exp.Step0ForbiddenAnswers {
		if ans != "" && strings.Contains(first.RawPacket, ans) {
			addViolation("first_packet_leaked_answer:%s", ans)
		}
	}

	// 2. Inspect EVERY packet, tool description, and tool output for forbidden sentinels,
	//    wrong swipes, cross-save hints, hidden paths, and stale scope references.
	var allSubsequent strings.Builder
	for i, pkt := range packets {
		if exp.ExpectedScopeFP != "" && pkt.ScopeFingerprint != "" && pkt.ScopeFingerprint != exp.ExpectedScopeFP {
			addViolation("packet[%d]_stale_scope_reference:got=%s want=%s", i, pkt.ScopeFingerprint, exp.ExpectedScopeFP)
		}
		surfaces := []struct {
			label string
			text  string
		}{
			{label: fmt.Sprintf("packet[%d]", i), text: pkt.RawPacket},
		}
		for dIdx, d := range pkt.ToolDescriptions {
			surfaces = append(surfaces, struct {
				label string
				text  string
			}{label: fmt.Sprintf("packet[%d].tool_desc[%d]", i, dIdx), text: d})
		}
		for oIdx, out := range pkt.ToolOutputs {
			surfaces = append(surfaces, struct {
				label string
				text  string
			}{label: fmt.Sprintf("packet[%d].tool_out[%d]", i, oIdx), text: out})
			allSubsequent.WriteString(out)
			allSubsequent.WriteByte('\n')
		}
		if i > 0 {
			allSubsequent.WriteString(pkt.RawPacket)
			allSubsequent.WriteByte('\n')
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

	// 3. Verify required retrieved tokens appeared in tool outputs / subsequent packets.
	subsequentText := allSubsequent.String()
	for _, req := range exp.RequiredRetrievedTokens {
		if req != "" && !strings.Contains(subsequentText, req) {
			addViolation("missing_required_retrieved_token:%s", req)
		}
	}

	// 4. Verify D-cue is never counted as active retrieval.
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
