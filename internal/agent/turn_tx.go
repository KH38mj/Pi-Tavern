package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
)

type turnApprovalCheckKey struct{}
type turnResourceApprovalKey struct{}
type turnContextWindowKey struct{}

func withTurnContextWindow(ctx context.Context, window int) context.Context {
	if window <= 0 {
		return ctx
	}
	return context.WithValue(ctx, turnContextWindowKey{}, window)
}

func turnContextWindowFromContext(ctx context.Context) int {
	w, _ := ctx.Value(turnContextWindowKey{}).(int)
	return w
}

// withTurnResourceApproval attaches the turn's resource approval snapshot so
// the bundled Pi bridge can re-check it before executing any tool.
func withTurnResourceApproval(ctx context.Context, approval *pirpc.ResourceApproval) context.Context {
	if approval == nil {
		return ctx
	}
	return context.WithValue(ctx, turnResourceApprovalKey{}, approval)
}

func turnResourceApprovalFromContext(ctx context.Context) *pirpc.ResourceApproval {
	approval, _ := ctx.Value(turnResourceApprovalKey{}).(*pirpc.ResourceApproval)
	return approval
}

// withTurnApprovalCheck attaches a live approval check shared by every tool
// execution path and the final commit of one turn.
func withTurnApprovalCheck(ctx context.Context, check func() error) context.Context {
	return context.WithValue(ctx, turnApprovalCheckKey{}, check)
}

func checkTurnApproval(ctx context.Context) error {
	check, _ := ctx.Value(turnApprovalCheckKey{}).(func() error)
	if check == nil {
		return nil
	}
	return check()
}

// executeTool wraps the legacy tool implementation with per-turn authorization,
// durable call idempotency (runId+callId) and audit completion.
func (e *Engine) executeTool(ctx context.Context, sessionID, cardID string, pc *card.ParsedCard, allTurns []store.Turn, coldCutIdx int, currVarsJSON, lastUserMsg, userName string, tc toolCall, extraTools ...map[string]*presetToolRuntime) (string, TraceRecord, string) {
	name := tc.Function.Name
	if strictView := strictTurnViewFromContext(ctx); strictView != nil {
		if name == toolWorkspaceList || name == toolWorkspaceRead || name == toolWorkspaceSearch {
			reason := "严格视角模式禁用所有工具"
			out := "工具调用被拒绝: " + reason
			return out, TraceRecord{ToolName: name, Title: "工具调用被拒绝 · " + name, Detail: reason}, ""
		}
		if err := strictView.verify(ctx, e.store, sessionID); err != nil {
			out := "工具调用被拒绝: " + err.Error()
			return out, TraceRecord{ToolName: name, Title: "工具调用被拒绝 · " + name, Detail: err.Error()}, ""
		}
		if !toolcontract.IsStrictViewEligible(name) {
			reason := fmt.Sprintf("严格视角仅允许只读检索工具，已拒绝 %s", name)
			out := "工具调用被拒绝: " + reason
			return out, TraceRecord{ToolName: name, Title: "工具调用被拒绝 · " + name, Detail: reason}, ""
		}
		if name == toolcontract.ToolMemoryStore {
			var memArgs struct {
				Action string `json:"action"`
			}
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &memArgs); err != nil || !strings.EqualFold(strings.TrimSpace(memArgs.Action), "search") {
				reason := "严格视角仅允许 memory_store 的只读 search 操作"
				out := "工具调用被拒绝: " + reason
				return out, TraceRecord{ToolName: name, Title: "工具调用被拒绝 · " + name, Detail: reason}, ""
			}
		}
	}
	tx := store.TurnTransactionFromContext(ctx)
	if tx == nil {
		return e.executeToolInner(ctx, sessionID, cardID, pc, allTurns, coldCutIdx, currVarsJSON, lastUserMsg, userName, tc, extraTools...)
	}
	if err := checkTurnApproval(ctx); err != nil {
		_ = e.store.RevokeTurnTransaction(context.Background(), tx.RunID, "runtime resource approval revoked: "+err.Error())
		out := "工具调用被拒绝: " + err.Error()
		return out, TraceRecord{ToolName: name, Title: "工具调用被拒绝 · " + name, Detail: err.Error()}, ""
	}
	auth, err := e.store.AuthorizeTurnToolCall(ctx, tx, tc.ID, name, tc.Function.Arguments)
	if err != nil {
		out := "工具调用被拒绝: " + err.Error()
		return out, TraceRecord{ToolName: name, Title: "工具调用被拒绝 · " + name, Detail: err.Error()}, ""
	}
	if auth.Replayed {
		return auth.Result, TraceRecord{ToolName: name, Title: "重复工具调用（幂等重放） · " + name, Detail: "同一 runId+callId 不再重复执行"}, ""
	}
	out, trace, nextVars := e.executeToolInner(ctx, sessionID, cardID, pc, allTurns, coldCutIdx, currVarsJSON, lastUserMsg, userName, tc, extraTools...)
	status := "completed"
	if strings.HasPrefix(out, "工具调用被拒绝") || strings.Contains(out, "失败") || strings.Contains(out, "未找到属于当前角色卡") {
		status = "failed"
	}
	_ = e.store.CompleteTurnToolCall(context.Background(), tx, tc.ID, out, status)
	return out, trace, nextVars
}

// searchMemoriesForTurn overlays staged memory operations onto committed
// findings so the model sees its own not-yet-committed intent within the turn,
// without exposing it to other sessions before commit.
func (e *Engine) searchMemoriesForTurn(ctx context.Context, tx *store.TurnTransaction, cardID, sessionID, query string, limit int) ([]store.MemoryItem, error) {
	if tx == nil {
		return e.store.SearchMemoriesVisible(ctx, cardID, sessionID, query, limit)
	}
	scopeSession := sessionID
	if tx.SessionID != "" {
		scopeSession = tx.SessionID
	}
	excludeTurnID := int64(0)
	if tx.Kind == "regenerate" {
		latest, err := e.store.LatestAssistantTurnID(ctx, tx.SessionID)
		if err != nil {
			return nil, err
		}
		excludeTurnID = latest
	}
	scopedSearch := func(query string, limit int) ([]store.MemoryItem, error) {
		return e.store.SearchMemoriesVisibleExcludingTurn(ctx, cardID, scopeSession, excludeTurnID, query, limit)
	}
	ops, err := e.store.ListTurnOperations(ctx, tx.RunID)
	if err != nil {
		return nil, err
	}
	forgotten := map[int64]bool{}
	staged := map[string]bool{}
	var stagedItems []store.MemoryItem
	q := strings.ToLower(strings.TrimSpace(query))
	for _, op := range ops {
		var p struct {
			Content  string `json:"content"`
			Category string `json:"category"`
			MemoryID int64  `json:"memoryId"`
		}
		if json.Unmarshal([]byte(op.PayloadJSON), &p) != nil {
			continue
		}
		switch op.OpType {
		case "memory_forget":
			if p.MemoryID > 0 {
				forgotten[p.MemoryID] = true
			}
		case "memory_save":
			c := strings.TrimSpace(p.Content)
			if c == "" {
				continue
			}
			staged[c] = true
			if q == "" || strings.Contains(strings.ToLower(c), q) {
				cat := p.Category
				if cat == "" {
					cat = "story"
				}
				stagedItems = append(stagedItems, store.MemoryItem{Category: cat, Content: c})
			}
		}
	}
	committed, err := scopedSearch(query, limit+len(forgotten)+len(staged))
	if err != nil {
		return nil, err
	}
	out := make([]store.MemoryItem, 0, limit)
	for _, m := range committed {
		if forgotten[m.ID] || staged[m.Content] {
			continue
		}
		out = append(out, m)
		if len(out) >= limit {
			return out, nil
		}
	}
	for _, m := range stagedItems {
		if len(out) >= limit {
			break
		}
		out = append(out, m)
	}
	return out, nil
}

func turnTxAllowedTools(presetTools []*presetToolRuntime) []string {
	allowed := []string{
		"card_lore", "update_vars", "memory_store", "recall_history",
		"workspace_list", "workspace_read", "workspace_search",
	}
	for _, rt := range presetTools {
		if rt != nil && rt.name != "" {
			allowed = append(allowed, rt.name)
		}
	}
	for _, d := range presetToolDefs(presetTools) {
		if fn, ok := d["function"].(map[string]any); ok {
			if name, ok := fn["name"].(string); ok && name != "" {
				allowed = append(allowed, name)
			}
		}
	}
	return allowed
}

func formatStagedStageError(err error) string {
	return fmt.Sprintf("暂存状态变更失败: %v", err)
}
