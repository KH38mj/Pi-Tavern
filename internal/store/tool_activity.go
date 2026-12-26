package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/activity"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
)

const toolActivitySourceVersion = "v1"

// toolActivityCallID hashes the untrusted model-supplied callId into a fixed
// opaque host token before it enters the append-only activity log.
func toolActivityCallID(callID string) string {
	sum := sha256.Sum256([]byte(callID))
	return "call:" + hex.EncodeToString(sum[:])
}

// toolActivityOperationID derives a per-call operation identity; the tool name
// is deliberately excluded so one tool used twice never aliases operations.
func toolActivityOperationID(runID, callID string) string {
	sum := sha256.Sum256([]byte(runID + "\x00" + callID))
	return "tool:" + hex.EncodeToString(sum[:])
}

// toolPermissionClass maps local host tools to read/write capability. Unknown
// or preset tools are conservative writes; arguments are parsed only to split
// memory_store search from save/forget and are never stored in activity.
func toolPermissionClass(toolName, argsJSON string) activity.PermissionClass {
	switch toolName {
	case toolcontract.ToolCardLore, toolcontract.ToolRecallHistory, toolcontract.ToolWorkspaceList, toolcontract.ToolWorkspaceRead, toolcontract.ToolWorkspaceSearch:
		return activity.PermissionRead
	case toolcontract.ToolMemoryStore:
		var args struct {
			Action string `json:"action"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &args); err == nil && strings.EqualFold(strings.TrimSpace(args.Action), "search") {
			return activity.PermissionRead
		}
		return activity.PermissionWrite
	default:
		return activity.PermissionWrite
	}
}

func newToolActivityEvent(sessionID, runID, rawCallID, toolName, argsJSON, argsDigest string, action activity.Action, result activity.ResultClass, startedAt, endedAt int64) activity.Event {
	return activity.Event{
		SessionID:       sessionID,
		RunID:           runID,
		OperationID:     toolActivityOperationID(runID, rawCallID),
		CallID:          toolActivityCallID(rawCallID),
		SourceKind:      activity.SourceTool,
		SourceVersion:   toolActivitySourceVersion,
		PermissionClass: toolPermissionClass(toolName, argsJSON),
		Action:          action,
		ResultClass:     result,
		ArgsDigest:      argsDigest,
		StartedAt:       startedAt,
		EndedAt:         endedAt,
	}
}

func appendToolAuthorizedTx(ctx context.Context, tx *sql.Tx, sessionID, runID, callID, toolName, argsJSON, argsDigest string, now int64) error {
	auth := newToolActivityEvent(sessionID, runID, callID, toolName, argsJSON, argsDigest, activity.ActionAuthorize, activity.ResultAuthorized, now, 0)
	if err := appendActivityTx(ctx, tx, auth); err != nil {
		return err
	}
	start := newToolActivityEvent(sessionID, runID, callID, toolName, argsJSON, argsDigest, activity.ActionStart, activity.ResultRunning, now, 0)
	return appendActivityTx(ctx, tx, start)
}

func toolTerminalActivity(status string) (activity.Action, activity.ResultClass, bool) {
	switch status {
	case "completed":
		return activity.ActionReturn, activity.ResultReturned, true
	case "failed":
		return activity.ActionFail, activity.ResultFailed, true
	default:
		return "", "", false
	}
}

func appendToolTerminalTx(ctx context.Context, tx *sql.Tx, sessionID, runID, callID, toolName, argsJSON, argsDigest, status string, startedAt int64) error {
	action, result, ok := toolTerminalActivity(status)
	if !ok {
		return ErrTurnTransaction
	}
	now := time.Now().UnixMilli()
	if startedAt <= 0 {
		startedAt = now
	}
	endedAt := now
	if endedAt < startedAt {
		endedAt = startedAt
	}
	ev := newToolActivityEvent(sessionID, runID, callID, toolName, argsJSON, argsDigest, action, result, startedAt, endedAt)
	return appendActivityTx(ctx, tx, ev)
}

// insertTurnAuditTx writes one audit row inside the caller's transaction so
// formal turn writes never open a second connection while holding the lock.
func insertTurnAuditTx(ctx context.Context, tx *sql.Tx, sessionID, runID, callID, toolName, action string, allowed bool, detail string, now int64) error {
	a, _ := boolInt(allowed)
	_, err := tx.ExecContext(ctx, `INSERT INTO turn_audit(run_id,session_id,call_id,tool_name,action,allowed,detail,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		runID, sessionID, auditReference(callID), auditTool(toolName), action, a, auditDetail(action, detail), now)
	return err
}

// interruptLocalToolsTx closes only local operations whose start was recorded.
// Legacy call rows have no activity stream; don't invent a start or a result.
func interruptLocalToolsTx(ctx context.Context, tx *sql.Tx, sid, run string, result activity.ResultClass, now int64) error {
	rows, err := tx.QueryContext(ctx, `UPDATE turn_tool_calls SET status='interrupted',updated_at=? WHERE run_id=? AND status='running' RETURNING call_id`, now, run)
	if err != nil {
		return err
	}
	defer rows.Close()
	var calls []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		calls = append(calls, toolActivityCallID(id))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	sort.Strings(calls)
	for _, id := range calls {
		ev, err := scanActivityEvent(tx.QueryRowContext(ctx, `SELECT `+activityColumns+` FROM activity WHERE session_id=? AND run_id=? AND call_id=? AND action='execute.start'`, sid, run, id))
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return err
		}
		ev.Seq = 0
		ev.Action = activity.ActionCancel
		ev.ResultClass = result
		ev.EndedAt = max(ev.StartedAt, now)
		if err := appendActivityTx(ctx, tx, ev); err != nil {
			return err
		}
	}
	return nil
}

// Record only known local denials. Bind the call identity without persisting
// its arguments; retrying a denial must never look like a successful replay.
func recordLocalDenialTx(ctx context.Context, dbtx *sql.Tx, tx *TurnTransaction, callID, tool, args, hash string) error {
	now := time.Now().UnixMilli()
	res, err := dbtx.ExecContext(ctx, `INSERT INTO turn_tool_calls(run_id,call_id,tool_name,args_hash,status,created_at,updated_at) VALUES(?,?,?,?,'denied',?,?) ON CONFLICT(run_id,call_id) DO NOTHING`, tx.RunID, callID, tool, hash, now, now)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var same bool
		if err := dbtx.QueryRowContext(ctx, `SELECT status='denied' AND tool_name=? AND args_hash=? FROM turn_tool_calls WHERE run_id=? AND call_id=?`, tool, hash, tx.RunID, callID).Scan(&same); err != nil {
			return err
		}
		if !same {
			return ErrCallIDConflict
		}
	} else {
		ev := newToolActivityEvent(tx.SessionID, tx.RunID, callID, tool, args, hash, activity.ActionDeny, activity.ResultDenied, now, now)
		if err := appendActivityTx(ctx, dbtx, ev); err != nil {
			return err
		}
	}
	return insertTurnAuditTx(ctx, dbtx, tx.SessionID, tx.RunID, callID, tool, "tool_denied", false, "tool not in allowed list", now)
}
