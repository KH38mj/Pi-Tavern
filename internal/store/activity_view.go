package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/activity"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
)

const (
	runActivityRunLimit  = 100
	runActivityToolLimit = 100
	runActivityCallScan  = runActivityToolLimit*3 + 1
	runActivityEventScan = runActivityToolLimit*4 + 1
	runActivityStoryScan = 16
)

// runActivityToolKinds is the fixed allowlist of local tools shown in the
// activity projection. Anything else (external MCP, Pi builtins, spoofed
// names) is omitted without echoing the raw name.
var runActivityToolKinds = map[string]string{
	toolcontract.ToolCardLore:      "card_lore",
	toolcontract.ToolRecallHistory: "recall_history",
	toolcontract.ToolMemoryStore:   "memory_store",
	toolcontract.ToolUpdateVars:      "update_vars",
	toolcontract.ToolWorkspaceList:   "workspace_list",
	toolcontract.ToolWorkspaceRead:   "workspace_read",
	toolcontract.ToolWorkspaceSearch: "workspace_search",
	toolcontract.ToolPresetTool:      "other",
}

// RunActivity is one story.stage run projected for the usage activity panel.
// It never carries usage counters, call IDs, arguments or tool results.
type RunActivity struct {
	ExternalPending  int               `json:"externalPending,omitempty"`
	ExternalReturned int               `json:"externalReturned,omitempty"`
	ExternalUnknown  int               `json:"externalUnknown,omitempty"`
	RunID            string            `json:"runId"`
	Story            string            `json:"story"`
	TurnID           int64             `json:"turnId"`
	VarEventID       int64             `json:"varEventId,omitempty"`
	CandidateID      string            `json:"candidateId"`
	StartedAt        int64             `json:"startedAt"`
	EndedAt          int64             `json:"endedAt"`
	Tools            []RunActivityTool `json:"tools"`
	Truncated        bool              `json:"truncated"`
}

// RunActivityTool is a sanitized view of one local tool attempt in a run.
type RunActivityTool struct {
	Seq        int64  `json:"seq"`
	Kind       string `json:"kind"`
	Permission string `json:"permission"`
	Status     string `json:"status"`
	StartedAt  int64  `json:"startedAt"`
	EndedAt    int64  `json:"endedAt"`
}

type runActivityLocalCall struct {
	tool string
	kind string
}

func runActivityPermission(tool, class string) string {
	switch class {
	case "read", "write":
		return class
	}
	if tool == toolcontract.ToolCardLore || tool == toolcontract.ToolRecallHistory || toolcontract.IsWorkspaceToolName(tool) {
		return "read"
	}
	return "write"
}

// ListRunActivity returns up to the most recent 100 story.stage runs of one
// formal, non-scratch session, newest first. Ephemeral and scratch sessions
// always project an empty array.
func (s *Store) ListRunActivity(ctx context.Context, sid string) ([]RunActivity, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	out := make([]RunActivity, 0)
	sid = strings.TrimSpace(sid)
	if sid == "" || IsEphemeralSession(sid) {
		return out, nil
	}
	var cardID string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(card_id,'') FROM sessions WHERE id=?`, sid).Scan(&cardID)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if cardID == ScratchCardID {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT run_id FROM activity WHERE session_id=? AND action=? ORDER BY rowid DESC LIMIT ?`,
		sid, string(activity.ActionStage), runActivityRunLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	runIDs := make([]string, 0, runActivityRunLimit)
	seen := make(map[string]bool, runActivityRunLimit)
	for rows.Next() {
		var runID string
		if err := rows.Scan(&runID); err != nil {
			return nil, err
		}
		if runID == "" || seen[runID] {
			continue
		}
		seen[runID] = true
		runIDs = append(runIDs, runID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for _, runID := range runIDs {
		item, err := s.loadRunActivity(ctx, sid, runID)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

func (s *Store) loadRunActivity(ctx context.Context, sid, runID string) (RunActivity, error) {
	item := RunActivity{RunID: runID, Story: "staging", Tools: make([]RunActivityTool, 0)}
	if err := s.loadRunActivityStory(ctx, sid, runID, &item); err != nil {
		return RunActivity{}, err
	}
	if err := s.loadRunActivityVarEvent(ctx, sid, runID, &item); err != nil {
		return RunActivity{}, err
	}
	if err := s.loadRunActivityTools(ctx, sid, runID, &item); err != nil {
		return RunActivity{}, err
	}
	var err error
	item.ExternalPending, item.ExternalReturned, item.ExternalUnknown, err = s.ExternalEffectCounts(ctx, sid, runID)
	return item, err
}

func (s *Store) loadRunActivityStory(ctx context.Context, sid, runID string, item *RunActivity) error {
	rows, err := s.db.QueryContext(ctx, `SELECT action,turn_id,candidate_id,started_at,ended_at FROM activity WHERE session_id=? AND run_id=? AND action IN (?,?,?,?) ORDER BY seq ASC LIMIT ?`,
		sid, runID, string(activity.ActionStage), string(activity.ActionCommit), string(activity.ActionReject), string(activity.ActionRevoke), runActivityStoryScan)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var action string
		var turnID, startedAt, endedAt int64
		var candidateID string
		if err := rows.Scan(&action, &turnID, &candidateID, &startedAt, &endedAt); err != nil {
			return err
		}
		switch activity.Action(action) {
		case activity.ActionStage:
			if item.StartedAt == 0 && startedAt > 0 {
				item.StartedAt = startedAt
			}
		case activity.ActionCommit:
			item.Story = "committed"
			item.EndedAt = endedAt
		case activity.ActionReject:
			item.Story = "rejected"
			item.EndedAt = endedAt
		case activity.ActionRevoke:
			item.Story = "revoked"
			item.EndedAt = endedAt
		default:
			continue
		}
		if turnID > 0 {
			item.TurnID = turnID
		}
		if candidateID != "" {
			item.CandidateID = candidateID
		}
	}
	return rows.Err()
}

func (s *Store) loadRunActivityLocalCalls(ctx context.Context, runID string) (map[string]runActivityLocalCall, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT call_id,tool_name FROM turn_tool_calls WHERE run_id=? LIMIT ?`, runID, runActivityCallScan)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	local := make(map[string]runActivityLocalCall)
	for rows.Next() {
		var raw, name string
		if err := rows.Scan(&raw, &name); err != nil {
			return nil, err
		}
		kind, ok := runActivityToolKinds[name]
		if !ok || raw == "" {
			continue
		}
		local[toolActivityCallID(raw)] = runActivityLocalCall{tool: name, kind: kind}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return local, nil
}

func (s *Store) loadRunActivityTools(ctx context.Context, sid, runID string, item *RunActivity) error {
	local, err := s.loadRunActivityLocalCalls(ctx, runID)
	if err != nil {
		return err
	}
	if len(local) == 0 {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT seq,call_id,action,permission_class,started_at,ended_at FROM activity WHERE session_id=? AND run_id=? AND action IN (?,?,?,?,?) ORDER BY seq ASC LIMIT ?`,
		sid, runID,
		string(activity.ActionStart), string(activity.ActionDeny), string(activity.ActionReturn), string(activity.ActionFail), string(activity.ActionCancel),
		runActivityEventScan)
	if err != nil {
		return err
	}
	defer rows.Close()
	indexByCall := make(map[string]int)
	for rows.Next() {
		var seq, startedAt, endedAt int64
		var callID, action, class string
		if err := rows.Scan(&seq, &callID, &action, &class, &startedAt, &endedAt); err != nil {
			return err
		}
		call, ok := local[callID]
		if !ok || callID == "" {
			continue
		}
		idx, exists := indexByCall[callID]
		act := activity.Action(action)
		switch act {
		case activity.ActionStart, activity.ActionDeny:
			if !exists {
				if len(item.Tools) >= runActivityToolLimit {
					item.Truncated = true
					continue
				}
				tool := RunActivityTool{
					Seq:        seq,
					Kind:       call.kind,
					Permission: runActivityPermission(call.tool, class),
					Status:     "running",
					StartedAt:  startedAt,
				}
				if act == activity.ActionDeny {
					tool.Status = "denied"
					tool.EndedAt = endedAt
				}
				idx = len(item.Tools)
				item.Tools = append(item.Tools, tool)
				indexByCall[callID] = idx
				continue
			}
			if act == activity.ActionDeny {
				item.Tools[idx].Status = "denied"
				item.Tools[idx].EndedAt = endedAt
				item.Tools[idx].Permission = runActivityPermission(call.tool, class)
			}
		case activity.ActionReturn, activity.ActionFail, activity.ActionCancel:
			if !exists {
				continue
			}
			tool := &item.Tools[idx]
			tool.Permission = runActivityPermission(call.tool, class)
			switch act {
			case activity.ActionReturn:
				tool.Status = "returned"
			case activity.ActionFail:
				tool.Status = "failed"
			case activity.ActionCancel:
				tool.Status = "cancelled"
			}
			tool.EndedAt = endedAt
		}
	}
	return rows.Err()
}
