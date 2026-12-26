package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/workspace"
)

func (e *Engine) buildWorkspaceContext(ctx context.Context, cardID string, pc *card.ParsedCard) workspace.Context {
	wsCtx := workspace.Context{
		DataDir:       e.effectiveDataDir(),
		CardID:        cardID,
		ContextWindow: turnContextWindowFromContext(ctx),
	}
	if cardID == store.ScratchCardID {
		wsCtx.CardID = ""
	}
	if pc != nil && len(pc.CharxEntries) > 0 {
		entries := make([]workspace.VirtualEntry, 0, len(pc.CharxEntries))
		for _, ce := range pc.CharxEntries {
			entries = append(entries, workspace.VirtualEntry{
				Path: ce.Path,
				Size: int64(ce.Size),
			})
		}
		wsCtx.CharxEntries = entries
		charxPath := pc.Summary.FilePath
		wsCtx.ReadCharx = func(entryPath string, maxBytes int64) ([]byte, error) {
			return card.ReadCharxEntry(charxPath, entryPath, maxBytes)
		}
	}
	if approval := turnResourceApprovalFromContext(ctx); approval != nil {
		wsCtx.ApprovedSkills = approval.ApprovedSkills()
	}
	return wsCtx
}

func (e *Engine) executeWorkspaceTool(ctx context.Context, cardID string, pc *card.ParsedCard, tc toolCall) (string, TraceRecord, string) {
	name := tc.Function.Name
	if strictTurnViewFromContext(ctx) != nil {
		msg := "工具调用被拒绝: 严格视角模式禁用所有工具"
		return msg, TraceRecord{ToolName: name, Title: "工具调用被拒绝 · " + name, Detail: "严格视角模式禁用所有工具"}, ""
	}
	if err := checkTurnApproval(ctx); err != nil {
		msg := "工具调用被拒绝: " + err.Error()
		return msg, TraceRecord{ToolName: name, Title: "工具调用被拒绝 · " + name, Detail: err.Error()}, ""
	}
	wsCtx := e.buildWorkspaceContext(ctx, cardID, pc)

	switch name {
	case toolWorkspaceList:
		var req workspace.ListRequest
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &req); err != nil {
			msg := "工作区工具失败: invalid workspace_list arguments"
			return msg, TraceRecord{ToolName: name, Title: "工作区列表失败", Detail: "参数无效"}, ""
		}
		res, err := workspace.List(wsCtx, req)
		if err != nil {
			msg := "工作区工具失败: " + err.Error()
			return msg, TraceRecord{ToolName: name, Title: "工作区列表被拒绝", Detail: err.Error()}, ""
		}
		raw, _ := json.Marshal(res)
		title := fmt.Sprintf("浏览只读工作区 · %s（%d 项）", res.Scope, res.TotalReturned)
		if res.Truncated {
			title += " [已截断]"
		}
		var preview strings.Builder
		for i, item := range res.Entries {
			if i >= 40 {
				fmt.Fprintf(&preview, "... 共 %d 项\n", len(res.Entries))
				break
			}
			fmt.Fprintf(&preview, "%s (%s)\n", item.Path, item.Type)
		}
		return string(raw), TraceRecord{
			ToolName: name,
			Title:    title,
			Detail:   strings.TrimSpace(preview.String()),
		}, ""

	case toolWorkspaceRead:
		var req workspace.ReadRequest
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &req); err != nil {
			msg := "工作区工具失败: invalid workspace_read arguments"
			return msg, TraceRecord{ToolName: name, Title: "读取工作区文件失败", Detail: "参数无效"}, ""
		}
		res, err := workspace.Read(wsCtx, req)
		if err != nil {
			msg := "工作区工具失败: " + err.Error()
			return msg, TraceRecord{ToolName: name, Title: "读取工作区文件被拒绝", Detail: err.Error()}, ""
		}
		raw, _ := json.Marshal(res)
		title := fmt.Sprintf("读取只读文件 · %s:%s（第 %d 起 %d/%d 行）", res.Scope, res.Path, res.StartLine, res.ReturnedLines, res.TotalLines)
		if res.Truncated {
			title += " [已分页]"
		}
		detail := fmt.Sprintf("scope=%s path=%s lines=%d..%d/%d bytes=%d est_tokens=%d truncated=%v",
			res.Scope, res.Path, res.StartLine, res.StartLine+max(0, res.ReturnedLines-1), res.TotalLines, res.Bytes, res.EstimatedTokens, res.Truncated)
		return string(raw), TraceRecord{
			ToolName: name,
			Title:    title,
			Detail:   detail,
		}, ""

	case toolWorkspaceSearch:
		var req workspace.SearchRequest
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &req); err != nil {
			msg := "工作区工具失败: invalid workspace_search arguments"
			return msg, TraceRecord{ToolName: name, Title: "检索工作区失败", Detail: "参数无效"}, ""
		}
		res, err := workspace.Search(wsCtx, req)
		if err != nil {
			msg := "工作区工具失败: " + err.Error()
			return msg, TraceRecord{ToolName: name, Title: "检索工作区被拒绝", Detail: err.Error()}, ""
		}
		raw, _ := json.Marshal(res)
		title := fmt.Sprintf("检索只读工作区 · %s:%q（命中 %d 处）", res.Scope, res.Query, len(res.Matches))
		if res.Truncated {
			title += " [已截断]"
		}
		var preview strings.Builder
		for i, m := range res.Matches {
			if i >= 20 {
				fmt.Fprintf(&preview, "... 共 %d 处命中\n", len(res.Matches))
				break
			}
			fmt.Fprintf(&preview, "%s:%d  %s\n", m.Path, m.Line, m.Snippet)
		}
		return string(raw), TraceRecord{
			ToolName: name,
			Title:    title,
			Detail:   strings.TrimSpace(preview.String()),
		}, ""

	default:
		return "未知工作区工具: " + name, TraceRecord{ToolName: name, Title: "未知工作区工具", Detail: name}, ""
	}
}
