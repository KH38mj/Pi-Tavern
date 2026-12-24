package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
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
	case toolcontract.ToolCardLore, toolcontract.ToolRecallHistory:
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
		runID, sessionID, callID, toolName, action, a, detail, now)
	return err
}
