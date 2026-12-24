package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/activity"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

var (
	ErrTurnConflict    = errors.New("turn transaction state version conflict")
	ErrTurnRevoked     = errors.New("turn transaction is no longer active")
	ErrToolNotAllowed  = errors.New("tool is not allowed for this turn")
	ErrCallIDConflict  = errors.New("duplicate tool call id with different arguments")
	ErrTurnTransaction = errors.New("turn transaction error")
)

type TurnTransaction struct {
	RunID        string   `json:"runId"`
	SessionID    string   `json:"sessionId"`
	Kind         string   `json:"kind"`
	Status       string   `json:"status"`
	BaseRevision int64    `json:"baseRevision"`
	BaseVarsJSON string   `json:"baseVarsJson,omitempty"`
	BaseWIState  string   `json:"baseWiStateJson,omitempty"`
	AllowedTools []string `json:"allowedTools"`
	TurnID       int64    `json:"turnId,omitempty"`
	Reason       string   `json:"reason,omitempty"`
	CreatedAt    int64    `json:"createdAt"`
	UpdatedAt    int64    `json:"updatedAt"`
	RevokedAt    int64    `json:"revokedAt,omitempty"`
}

type ToolCallAuthorization struct {
	Replayed bool
	Result   string
}

type TurnOperation struct {
	ID          int64  `json:"id"`
	RunID       string `json:"runId"`
	CallID      string `json:"callId"`
	OpType      string `json:"opType"`
	PayloadJSON string `json:"payloadJson"`
	CreatedAt   int64  `json:"createdAt"`
}

type TurnAudit struct {
	ID        int64  `json:"id"`
	RunID     string `json:"runId"`
	SessionID string `json:"sessionId"`
	CallID    string `json:"callId,omitempty"`
	ToolName  string `json:"toolName,omitempty"`
	Action    string `json:"action"`
	Allowed   bool   `json:"allowed"`
	Detail    string `json:"detail,omitempty"`
	CreatedAt int64  `json:"createdAt"`
}

type StagedMemoryPayload struct {
	Category        string  `json:"category"`
	Content         string  `json:"content"`
	Importance      int     `json:"importance"`
	Confidence      float64 `json:"confidence"`
	SourceSessionID string  `json:"sourceSessionId"`
	SourceTurnID    int64   `json:"sourceTurnId"`
	MemoryID        int64   `json:"memoryId,omitempty"`
}

type TurnCommitPayload struct {
	WorldCommands   []world.Command `json:"-"`
	Message         MessageCommit   `json:"-"`
	Content         string          `json:"content"`
	StateJSON       string          `json:"stateJson"`
	Regenerate      bool            `json:"regenerate"`
	TracesRaw       json.RawMessage `json:"traces,omitempty"`
	PreVarsJSON     string          `json:"preVarsJson"`
	PreWIStateJSON  string          `json:"preWiStateJson"`
	PostVarsJSON    string          `json:"postVarsJson"`
	PostWIStateJSON string          `json:"postWiStateJson"`
	VarsJSON        string          `json:"varsJson"`
	WIStateJSON     string          `json:"wiStateJson"`
	VarsSource      string          `json:"varsSource"`
	VarsReason      string          `json:"varsReason"`
}

type ephemeralToolCall struct {
	ToolName  string
	ArgsHash  string
	ArgsJSON  string
	Status    string
	Result    string
	CreatedAt int64
	UpdatedAt int64
}

type ephemeralTurnTx struct {
	tx     TurnTransaction
	ops    []TurnOperation
	calls  map[string]*ephemeralToolCall
	audits []TurnAudit
}

type turnTxContextKey struct{}

// WithTurnTransaction attaches an active transaction to the tool execution context.
func WithTurnTransaction(ctx context.Context, tx *TurnTransaction) context.Context {
	return context.WithValue(ctx, turnTxContextKey{}, tx)
}

// TurnTransactionFromContext returns the active turn transaction, or nil for direct unit calls.
func TurnTransactionFromContext(ctx context.Context) *TurnTransaction {
	tx, _ := ctx.Value(turnTxContextKey{}).(*TurnTransaction)
	return tx
}

func newTurnRunID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "tx_" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("tx_%d", time.Now().UnixNano())
}

func turnArgsHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func normalizeAllowedTools(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, t := range in {
		t = strings.TrimSpace(t)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	if out == nil {
		out = []string{}
	}
	return out
}

func toolAllowed(tx *TurnTransaction, tool string) bool {
	for _, t := range tx.AllowedTools {
		if t == tool || t == "*" {
			return true
		}
	}
	return false
}

// BeginTurnTransaction captures the session revision and snapshots at the turn boundary.
func (s *Store) BeginTurnTransaction(ctx context.Context, sessionID, kind string, allowedTools []string) (*TurnTransaction, error) {
	now := time.Now().UnixMilli()
	allowed := normalizeAllowedTools(allowedTools)
	if kind == "" {
		kind = "send"
	}
	if IsEphemeralSession(sessionID) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		entry, ok := s.ephSessions[sessionID]
		if !ok {
			return nil, sql.ErrNoRows
		}
		if entry.turnTxs == nil {
			entry.turnTxs = make(map[string]*ephemeralTurnTx)
		}
		tx := &TurnTransaction{
			RunID:        newTurnRunID(),
			SessionID:    sessionID,
			Kind:         kind,
			Status:       "staging",
			BaseRevision: entry.revision,
			BaseVarsJSON: entry.session.VarsJSON,
			BaseWIState:  entry.wiStateJSON,
			AllowedTools: allowed,
			CreatedAt:    now,
			UpdatedAt:    now,
		}
		st := &ephemeralTurnTx{tx: *tx, calls: make(map[string]*ephemeralToolCall)}
		entry.turnTxs[tx.RunID] = st
		entry.turnAudit = append(entry.turnAudit, TurnAudit{RunID: tx.RunID, SessionID: sessionID, Action: "begin", Allowed: true, CreatedAt: now})
		return tx, nil
	}

	var revision int64
	var vars, wi string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(state_revision,0), COALESCE(vars_json,'{}'), COALESCE(wi_state_json,'{}') FROM sessions WHERE id=?`, sessionID).Scan(&revision, &vars, &wi)
	if err != nil {
		return nil, err
	}
	tx := &TurnTransaction{
		RunID:        newTurnRunID(),
		SessionID:    sessionID,
		Kind:         kind,
		Status:       "staging",
		BaseRevision: revision,
		BaseVarsJSON: vars,
		BaseWIState:  wi,
		AllowedTools: allowed,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	allowedJSON, _ := json.Marshal(allowed)
	dbtx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dbtx.Rollback() }()
	_, err = dbtx.ExecContext(ctx, `INSERT INTO turn_transactions(run_id,session_id,kind,status,base_revision,base_vars_json,base_wi_state_json,allowed_tools_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		tx.RunID, tx.SessionID, tx.Kind, tx.Status, tx.BaseRevision, tx.BaseVarsJSON, tx.BaseWIState, string(allowedJSON), now, now)
	if err != nil {
		return nil, err
	}
	if _, err := dbtx.ExecContext(ctx, `INSERT INTO turn_audit(run_id,session_id,call_id,tool_name,action,allowed,detail,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		tx.RunID, sessionID, "", "", "begin", 1, "", now); err != nil {
		return nil, err
	}
	if err := linkCatchupPlan(ctx, dbtx, sessionID, tx.RunID); err != nil {
		return nil, err
	}
	if err := appendStoryStage(ctx, dbtx, sessionID, tx.RunID); err != nil {
		return nil, err
	}
	if err := dbtx.Commit(); err != nil {
		return nil, err
	}
	return tx, nil
}

func (s *Store) recordTurnAudit(ctx context.Context, sessionID, runID, callID, toolName, action string, allowed bool, detail string) error {
	now := time.Now().UnixMilli()
	if IsEphemeralSession(sessionID) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		if entry, ok := s.ephSessions[sessionID]; ok {
			entry.turnAudit = append(entry.turnAudit, TurnAudit{RunID: runID, SessionID: sessionID, CallID: auditReference(callID), ToolName: auditTool(toolName), Action: action, Allowed: allowed, Detail: auditDetail(action, detail), CreatedAt: now})
		}
		return nil
	}
	a, _ := boolInt(allowed)
	_, err := s.db.ExecContext(ctx, `INSERT INTO turn_audit(run_id,session_id,call_id,tool_name,action,allowed,detail,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		runID, sessionID, auditReference(callID), auditTool(toolName), action, a, auditDetail(action, detail), now)
	return err
}

func boolInt(v bool) (int, bool) {
	if v {
		return 1, true
	}
	return 0, false
}

// AuthorizeTurnToolCall validates authority and enforces runId+callId idempotency.
func (s *Store) AuthorizeTurnToolCall(ctx context.Context, tx *TurnTransaction, callID, toolName, argsJSON string) (ToolCallAuthorization, error) {
	if tx == nil {
		return ToolCallAuthorization{}, nil
	}
	if strings.TrimSpace(callID) == "" {
		callID = "call_" + newTurnRunID()
	}
	hash := turnArgsHash(argsJSON)
	deny := func(err error, detail string) (ToolCallAuthorization, error) {
		_ = s.recordTurnAudit(context.Background(), tx.SessionID, tx.RunID, callID, toolName, "tool_denied", false, detail)
		return ToolCallAuthorization{}, err
	}
	if IsEphemeralSession(tx.SessionID) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		entry, ok := s.ephSessions[tx.SessionID]
		if !ok {
			return ToolCallAuthorization{}, ErrTurnRevoked
		}
		st, ok := entry.turnTxs[tx.RunID]
		if !ok || st.tx.Status != "staging" {
			entry.turnAudit = append(entry.turnAudit, TurnAudit{RunID: tx.RunID, SessionID: tx.SessionID, CallID: auditReference(callID), ToolName: auditTool(toolName), Action: "tool_denied", Allowed: false, Detail: "transaction not staging", CreatedAt: time.Now().UnixMilli()})
			return ToolCallAuthorization{}, ErrTurnRevoked
		}
		if !toolAllowed(&st.tx, toolName) {
			st.audits = append(st.audits, TurnAudit{RunID: tx.RunID, SessionID: tx.SessionID, CallID: auditReference(callID), ToolName: auditTool(toolName), Action: "tool_denied", Allowed: false, Detail: "not allowed", CreatedAt: time.Now().UnixMilli()})
			return ToolCallAuthorization{}, ErrToolNotAllowed
		}
		now := time.Now().UnixMilli()
		if prev, exists := st.calls[callID]; exists {
			if prev.ArgsHash != hash || prev.ToolName != toolName {
				st.audits = append(st.audits, TurnAudit{RunID: tx.RunID, SessionID: tx.SessionID, CallID: auditReference(callID), ToolName: auditTool(toolName), Action: "call_id_conflict", Allowed: false, Detail: "different args for duplicate call id", CreatedAt: now})
				return ToolCallAuthorization{}, ErrCallIDConflict
			}
			return ToolCallAuthorization{Replayed: true, Result: prev.Result}, nil
		}
		st.calls[callID] = &ephemeralToolCall{ToolName: toolName, ArgsHash: hash, ArgsJSON: argsJSON, Status: "running", CreatedAt: now, UpdatedAt: now}
		st.audits = append(st.audits, TurnAudit{RunID: tx.RunID, SessionID: tx.SessionID, CallID: auditReference(callID), ToolName: auditTool(toolName), Action: "tool_allowed", Allowed: true, CreatedAt: now})
		return ToolCallAuthorization{}, nil
	}

	dbtx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ToolCallAuthorization{}, err
	}
	defer func() { _ = dbtx.Rollback() }()
	var dbSession, status, allowedJSON string
	err = dbtx.QueryRowContext(ctx, `SELECT session_id,status,allowed_tools_json FROM turn_transactions WHERE run_id=?`, tx.RunID).Scan(&dbSession, &status, &allowedJSON)
	if err != nil || dbSession != tx.SessionID || status != "staging" {
		_ = dbtx.Rollback()
		return deny(ErrTurnRevoked, "transaction not staging")
	}
	var allowed []string
	_ = json.Unmarshal([]byte(allowedJSON), &allowed)
	allowedTx := *tx
	allowedTx.AllowedTools = allowed
	if !toolAllowed(&allowedTx, toolName) {
		if _, local := runActivityToolKinds[toolName]; local {
			if err := recordLocalDenialTx(ctx, dbtx, tx, callID, toolName, argsJSON, hash); err != nil {
				return ToolCallAuthorization{}, err
			}
			if err := dbtx.Commit(); err != nil {
				return ToolCallAuthorization{}, err
			}
			return ToolCallAuthorization{}, ErrToolNotAllowed
		}
		_ = dbtx.Rollback()
		return deny(ErrToolNotAllowed, "tool not in allowed list")
	}
	var prevTool, prevHash, prevResult, prevStatus string
	err = dbtx.QueryRowContext(ctx, `SELECT tool_name,args_hash,result_json,status FROM turn_tool_calls WHERE run_id=? AND call_id=?`, tx.RunID, callID).Scan(&prevTool, &prevHash, &prevResult, &prevStatus)
	if err == nil {
		if prevStatus == "denied" || prevTool != toolName || prevHash != hash {
			_ = dbtx.Rollback()
			return deny(ErrCallIDConflict, "different args for duplicate call id")
		}
		if err := insertTurnAuditTx(ctx, dbtx, tx.SessionID, tx.RunID, callID, toolName, "tool_replayed", true, "same args duplicate call", time.Now().UnixMilli()); err != nil {
			return ToolCallAuthorization{}, err
		}
		if err := dbtx.Commit(); err != nil {
			return ToolCallAuthorization{}, err
		}
		return ToolCallAuthorization{Replayed: true, Result: prevResult}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ToolCallAuthorization{}, err
	}
	now := time.Now().UnixMilli()
	_, err = dbtx.ExecContext(ctx, `INSERT INTO turn_tool_calls(run_id,call_id,tool_name,args_hash,args_json,status,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		tx.RunID, callID, toolName, hash, argsJSON, "running", now, now)
	if err != nil {
		return ToolCallAuthorization{}, err
	}
	if err := appendToolAuthorizedTx(ctx, dbtx, tx.SessionID, tx.RunID, callID, toolName, argsJSON, hash, now); err != nil {
		return ToolCallAuthorization{}, err
	}
	if err := insertTurnAuditTx(ctx, dbtx, tx.SessionID, tx.RunID, callID, toolName, "tool_allowed", true, "", now); err != nil {
		return ToolCallAuthorization{}, err
	}
	if err := dbtx.Commit(); err != nil {
		return ToolCallAuthorization{}, err
	}
	return ToolCallAuthorization{}, nil
}

func (s *Store) CompleteTurnToolCall(ctx context.Context, tx *TurnTransaction, callID, result, status string) error {
	if tx == nil {
		return nil
	}
	if status == "" {
		status = "completed"
	}
	now := time.Now().UnixMilli()
	if IsEphemeralSession(tx.SessionID) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		entry, ok := s.ephSessions[tx.SessionID]
		if !ok {
			return nil
		}
		if st, ok := entry.turnTxs[tx.RunID]; ok {
			if st.tx.Status != "staging" {
				return ErrTurnRevoked
			}
			if _, _, ok := toolTerminalActivity(status); !ok {
				return ErrTurnTransaction
			}
			if c := st.calls[callID]; c != nil && c.Status == "running" {
				c.Result = result
				c.Status = status
				c.UpdatedAt = now
			} else {
				return ErrTurnTransaction
			}
			st.audits = append(st.audits, TurnAudit{RunID: tx.RunID, SessionID: tx.SessionID, CallID: auditReference(callID), ToolName: "", Action: "tool_complete", Allowed: true, Detail: status, CreatedAt: now})
		}
		return nil
	}
	dbtx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = dbtx.Rollback() }()
	var dbSession, txStatus string
	if err := dbtx.QueryRowContext(ctx, `SELECT session_id,status FROM turn_transactions WHERE run_id=?`, tx.RunID).Scan(&dbSession, &txStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTurnRevoked
		}
		return err
	}
	if dbSession != tx.SessionID || txStatus != "staging" {
		return ErrTurnRevoked
	}
	var toolName, argsHash, argsJSON, callStatus string
	var startedAt int64
	err = dbtx.QueryRowContext(ctx, `SELECT tool_name,args_hash,args_json,status,created_at FROM turn_tool_calls WHERE run_id=? AND call_id=?`, tx.RunID, callID).Scan(&toolName, &argsHash, &argsJSON, &callStatus, &startedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: tool call not found", ErrTurnTransaction)
	}
	if err != nil {
		return err
	}
	if callStatus != "running" {
		return fmt.Errorf("%w: tool call already %s", ErrTurnTransaction, callStatus)
	}
	if _, _, ok := toolTerminalActivity(status); !ok {
		return fmt.Errorf("%w: unknown tool status %q", ErrTurnTransaction, status)
	}
	res, err := dbtx.ExecContext(ctx, `UPDATE turn_tool_calls SET status=?, result_json=?, updated_at=? WHERE run_id=? AND call_id=? AND status='running'`, status, result, now, tx.RunID, callID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return fmt.Errorf("%w: tool call is no longer running", ErrTurnTransaction)
	}
	if err := appendToolTerminalTx(ctx, dbtx, tx.SessionID, tx.RunID, callID, toolName, argsJSON, argsHash, status, startedAt); err != nil {
		return err
	}
	if err := insertTurnAuditTx(ctx, dbtx, tx.SessionID, tx.RunID, callID, "", "tool_complete", true, status, now); err != nil {
		return err
	}
	return dbtx.Commit()
}

// StageTurnOperation records an intent (variable patch or memory mutation) to be applied at commit.
func (s *Store) StageTurnOperation(ctx context.Context, tx *TurnTransaction, callID, opType string, payload any) error {
	if tx == nil {
		return ErrTurnRevoked
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	if IsEphemeralSession(tx.SessionID) {
		s.ephMu.Lock()
		defer s.ephMu.Unlock()
		entry, ok := s.ephSessions[tx.SessionID]
		if !ok {
			return sql.ErrNoRows
		}
		st, ok := entry.turnTxs[tx.RunID]
		if !ok || st.tx.Status != "staging" {
			return ErrTurnRevoked
		}
		st.ops = append(st.ops, TurnOperation{RunID: tx.RunID, CallID: callID, OpType: opType, PayloadJSON: string(raw), CreatedAt: now})
		st.audits = append(st.audits, TurnAudit{RunID: tx.RunID, SessionID: tx.SessionID, CallID: auditReference(callID), ToolName: auditTool(opType), Action: "stage", Allowed: true, CreatedAt: now})
		return nil
	}
	var status string
	if err := s.db.QueryRowContext(ctx, `SELECT status FROM turn_transactions WHERE run_id=?`, tx.RunID).Scan(&status); err != nil {
		return err
	}
	if status != "staging" {
		return ErrTurnRevoked
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO turn_transaction_ops(run_id,call_id,op_type,payload_json,created_at) VALUES(?,?,?,?,?)`, tx.RunID, callID, opType, string(raw), now)
	if err == nil {
		_ = s.recordTurnAudit(ctx, tx.SessionID, tx.RunID, callID, opType, "stage", true, "")
	}
	return err
}

// RevokeTurnTransaction aborts a staged transaction and leaves an audit record. Facts are never applied.
func (s *Store) RevokeTurnTransaction(ctx context.Context, runID, reason string) error {
	reason = auditReason(reason)
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now().UnixMilli()
	var sessionID, status string
	if err := s.db.QueryRowContext(ctx, `SELECT session_id,status FROM turn_transactions WHERE run_id=?`, runID).Scan(&sessionID, &status); err == nil {
		if status == "committed" {
			return nil
		}
		dbtx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = dbtx.Rollback() }()
		var cur string
		if err := dbtx.QueryRowContext(ctx, `SELECT status FROM turn_transactions WHERE run_id=?`, runID).Scan(&cur); err != nil {
			return err
		}
		if cur == "committed" {
			return nil
		}
		if cur == "staging" {
			res, err := dbtx.ExecContext(ctx, `UPDATE turn_transactions SET status='revoked', reason=?, revoked_at=?, updated_at=? WHERE run_id=? AND status='staging'`, reason, now, now, runID)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n == 1 {
				if _, err := dbtx.ExecContext(ctx, `INSERT INTO turn_audit(run_id,session_id,call_id,tool_name,action,allowed,detail,created_at) VALUES(?,?,?,?,?,?,?,?)`,
					runID, sessionID, "", "", "revoke", 1, reason, now); err != nil {
					return err
				}
			}
		}
		if err := interruptExternalEffects(ctx, dbtx, sessionID, runID); err != nil {
			return err
		}
		if err := interruptLocalToolsTx(ctx, dbtx, sessionID, runID, activity.ResultCancelled, now); err != nil {
			return err
		}
		if err := appendStoryRevoke(ctx, dbtx, sessionID, runID); err != nil {
			return err
		}
		return dbtx.Commit()
	}
	// Ephemeral transaction lookup.
	isEph := false
	s.ephMu.Lock()
	for sid, entry := range s.ephSessions {
		if st, ok := entry.turnTxs[runID]; ok {
			isEph = true
			if st.tx.Status == "staging" {
				for _, c := range st.calls {
					if c.Status == "running" {
						c.Status = "interrupted"
						c.UpdatedAt = now
					}
				}
				st.tx.Status = "revoked"
				st.tx.Reason = reason
				st.tx.RevokedAt = now
				st.tx.UpdatedAt = now
				entry.turnAudit = append(entry.turnAudit, TurnAudit{RunID: runID, SessionID: sid, Action: "revoke", Allowed: true, Detail: reason, CreatedAt: now})
			}
			break
		}
	}
	s.ephMu.Unlock()
	if isEph {
		return nil
	}
	return nil
}

// ListTurnOperations returns staged operations for a run (for tests and staged-memory reads).
func (s *Store) ListTurnOperations(ctx context.Context, runID string) ([]TurnOperation, error) {
	s.ephMu.RLock()
	for _, entry := range s.ephSessions {
		if st, ok := entry.turnTxs[runID]; ok {
			out := append([]TurnOperation(nil), st.ops...)
			s.ephMu.RUnlock()
			return out, nil
		}
	}
	s.ephMu.RUnlock()
	rows, err := s.db.QueryContext(ctx, `SELECT id,run_id,call_id,op_type,payload_json,created_at FROM turn_transaction_ops WHERE run_id=? ORDER BY id ASC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]TurnOperation, 0)
	for rows.Next() {
		var op TurnOperation
		if err := rows.Scan(&op.ID, &op.RunID, &op.CallID, &op.OpType, &op.PayloadJSON, &op.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

// ListTurnAudit returns audit events for one session (or all sessions if empty).
func (s *Store) ListTurnAudit(ctx context.Context, sessionID string, limit int) ([]TurnAudit, error) {
	if limit <= 0 {
		limit = 200
	}
	out := make([]TurnAudit, 0)
	if IsEphemeralSession(sessionID) {
		s.ephMu.RLock()
		if entry, ok := s.ephSessions[sessionID]; ok {
			start := 0
			if len(entry.turnAudit) > limit {
				start = len(entry.turnAudit) - limit
			}
			for i := start; i < len(entry.turnAudit); i++ {
				a := entry.turnAudit[i]
				a.ID = int64(i + 1)
				out = append(out, a.public())
			}
		}
		s.ephMu.RUnlock()
		return out, nil
	}
	q := `SELECT id,run_id,session_id,call_id,tool_name,action,allowed,detail,created_at FROM turn_audit`
	args := []any{}
	if sessionID != "" {
		q += ` WHERE session_id=?`
		args = append(args, sessionID)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var a TurnAudit
		var allowed int
		if err := rows.Scan(&a.ID, &a.RunID, &a.SessionID, &a.CallID, &a.ToolName, &a.Action, &allowed, &a.Detail, &a.CreatedAt); err != nil {
			return nil, err
		}
		a.Allowed = allowed != 0
		out = append(out, a.public())
	}
	return out, rows.Err()
}

// ListTurnTransactions returns recent turn transactions for one session.
func (s *Store) ListTurnTransactions(ctx context.Context, sessionID string, limit int) ([]TurnTransaction, error) {
	if limit <= 0 {
		limit = 100
	}
	if IsEphemeralSession(sessionID) {
		s.ephMu.RLock()
		defer s.ephMu.RUnlock()
		out := make([]TurnTransaction, 0)
		if entry, ok := s.ephSessions[sessionID]; ok {
			for _, st := range entry.turnTxs {
				out = append(out, st.tx)
			}
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT run_id,session_id,kind,status,base_revision,base_vars_json,base_wi_state_json,allowed_tools_json,turn_id,reason,created_at,updated_at,revoked_at FROM turn_transactions WHERE session_id=? ORDER BY created_at DESC LIMIT ?`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]TurnTransaction, 0)
	for rows.Next() {
		var tx TurnTransaction
		var allowedJSON string
		if err := rows.Scan(&tx.RunID, &tx.SessionID, &tx.Kind, &tx.Status, &tx.BaseRevision, &tx.BaseVarsJSON, &tx.BaseWIState, &allowedJSON, &tx.TurnID, &tx.Reason, &tx.CreatedAt, &tx.UpdatedAt, &tx.RevokedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(allowedJSON), &tx.AllowedTools)
		out = append(out, tx)
	}
	return out, rows.Err()
}
