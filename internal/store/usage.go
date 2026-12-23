package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/meter"
)

// usageSchema is installed by the mainline migration. It keeps the usage
// ledger keyed per session/run/attempt, never stores prompt or reply bodies,
// and removes a session's rows inside SQLite when that session is deleted.
const usageSchema = `
CREATE TABLE IF NOT EXISTS usage_attempts (
 session_id TEXT NOT NULL,
 run_id TEXT NOT NULL,
 attempt INTEGER NOT NULL CHECK(attempt >= 1),
 purpose TEXT NOT NULL CHECK(purpose IN ('main','tool','retry','rollup','raw')),
 protocol TEXT NOT NULL CHECK(protocol IN ('chat','responses','gemini','pi')),
 status TEXT NOT NULL CHECK(status IN ('pending','success','error','cancelled')),
 input_tokens INTEGER CHECK(input_tokens IS NULL OR input_tokens >= 0),
 read_tokens INTEGER CHECK(read_tokens IS NULL OR read_tokens >= 0),
 write_tokens INTEGER CHECK(write_tokens IS NULL OR write_tokens >= 0),
 output_tokens INTEGER CHECK(output_tokens IS NULL OR output_tokens >= 0),
 cost_usd REAL CHECK(cost_usd IS NULL OR cost_usd >= 0),
 price_version TEXT NOT NULL DEFAULT '',
 created_at INTEGER NOT NULL CHECK(created_at >= 0),
 window_tokens INTEGER NOT NULL DEFAULT 0 CHECK(window_tokens >= 0),
 estimate_tokens INTEGER NOT NULL DEFAULT 0 CHECK(estimate_tokens >= 0),
 reserve_tokens INTEGER NOT NULL DEFAULT 0 CHECK(reserve_tokens >= 0),
 recalls_json TEXT NOT NULL DEFAULT '[]',
 PRIMARY KEY (session_id, run_id, attempt)
);
CREATE INDEX IF NOT EXISTS idx_usage_run ON usage_attempts(run_id);
CREATE INDEX IF NOT EXISTS idx_usage_session_created ON usage_attempts(session_id, created_at DESC);
CREATE TRIGGER IF NOT EXISTS usage_session_delete AFTER DELETE ON sessions BEGIN
 DELETE FROM usage_attempts WHERE session_id = OLD.id;
END;
CREATE TRIGGER IF NOT EXISTS usage_run_single_session BEFORE INSERT ON usage_attempts
WHEN EXISTS (SELECT 1 FROM usage_attempts WHERE run_id = NEW.run_id AND session_id <> NEW.session_id) BEGIN
 SELECT RAISE(ABORT, 'usage run belongs to another session');
END;
CREATE TRIGGER IF NOT EXISTS usage_no_replace_terminal BEFORE INSERT ON usage_attempts
WHEN EXISTS (SELECT 1 FROM usage_attempts WHERE session_id = NEW.session_id AND run_id = NEW.run_id AND attempt = NEW.attempt AND status <> 'pending') BEGIN
 SELECT RAISE(ABORT, 'usage attempt is immutable');
END;
CREATE TRIGGER IF NOT EXISTS usage_terminal_immutable BEFORE UPDATE ON usage_attempts
WHEN OLD.status <> 'pending' BEGIN
 SELECT RAISE(ABORT, 'usage attempt is immutable');
END;
`

// RecallRef identifies one memory row that was injected into a request and the
// short machine reason it matched. It never carries memory text.
type RecallRef struct {
	ID     int64  `json:"id"`
	Reason string `json:"reason"`
}

// UsageAttempt is one usage ledger entry per request attempt. Nil token
// counters and nil CostUSD mean the upstream did not report them; they are
// never coerced to zero. PriceVersion is empty when pricing is unknown.
type UsageAttempt struct {
	RunID    string `json:"runId"`
	Attempt  int    `json:"attempt"`
	Purpose  string `json:"purpose"`
	Protocol string `json:"protocol"`
	Status   string `json:"status"`
	meter.Usage
	CostUSD      *float64    `json:"costUsd"`
	PriceVersion string      `json:"priceVersion"`
	CreatedAt    int64       `json:"createdAt"`
	Window       int         `json:"window"`
	Estimate     int         `json:"estimate"`
	Reserve      int         `json:"reserve"`
	Recalls      []RecallRef `json:"recalls"`
}

var (
	usagePurposes  = []string{"main", "tool", "retry", "rollup", "raw"}
	usageProtocols = []string{"chat", "responses", "gemini", "pi"}
	usageStatuses  = []string{"pending", "success", "error", "cancelled"}
)

func normalizeUsageAttempt(sessionID string, a UsageAttempt) (UsageAttempt, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return UsageAttempt{}, errors.New("usage: session id is required")
	}
	a.RunID = strings.TrimSpace(a.RunID)
	if a.RunID == "" {
		return UsageAttempt{}, errors.New("usage: run id is required")
	}
	if a.Attempt < 1 {
		return UsageAttempt{}, fmt.Errorf("usage: attempt must be >= 1, got %d", a.Attempt)
	}
	if !slices.Contains(usagePurposes, a.Purpose) {
		return UsageAttempt{}, fmt.Errorf("usage: unexpected purpose %q", a.Purpose)
	}
	if !slices.Contains(usageProtocols, a.Protocol) {
		return UsageAttempt{}, fmt.Errorf("usage: unexpected protocol %q", a.Protocol)
	}
	if !slices.Contains(usageStatuses, a.Status) {
		return UsageAttempt{}, fmt.Errorf("usage: unexpected status %q", a.Status)
	}
	for _, check := range []struct {
		name  string
		value *int64
	}{
		{"input", a.Input},
		{"read", a.Read},
		{"write", a.Write},
		{"output", a.Output},
	} {
		if check.value != nil && *check.value < 0 {
			return UsageAttempt{}, fmt.Errorf("usage: %s must not be negative, got %d", check.name, *check.value)
		}
	}
	if a.CostUSD != nil {
		if math.IsNaN(*a.CostUSD) || math.IsInf(*a.CostUSD, 0) || *a.CostUSD < 0 {
			return UsageAttempt{}, fmt.Errorf("usage: costUsd must be a non-negative finite number, got %v", *a.CostUSD)
		}
		v := *a.CostUSD
		a.CostUSD = &v
	}
	if a.CreatedAt < 0 {
		return UsageAttempt{}, fmt.Errorf("usage: createdAt must not be negative, got %d", a.CreatedAt)
	}
	if a.CreatedAt == 0 {
		a.CreatedAt = time.Now().UnixMilli()
	}
	if a.Window < 0 || a.Estimate < 0 || a.Reserve < 0 {
		return UsageAttempt{}, fmt.Errorf("usage: window/estimate/reserve must not be negative, got %d/%d/%d", a.Window, a.Estimate, a.Reserve)
	}
	recalls := make([]RecallRef, 0, len(a.Recalls))
	for _, r := range a.Recalls {
		if !slices.Contains([]string{"term", "phrase", "category", "cjk_bigram"}, r.Reason) {
			return UsageAttempt{}, errors.New("unknown recall reason")
		}
		if r.ID < 0 {
			return UsageAttempt{}, fmt.Errorf("usage: recall id must not be negative, got %d", r.ID)
		}
		recalls = append(recalls, r)
	}
	a.Recalls = recalls
	return a, nil
}

func sameReportedCount(existing, incoming *int64) bool {
	if incoming == nil {
		return true
	}
	return existing != nil && *existing == *incoming
}

// terminalReplayMatches reports whether incoming only restates fields already
// recorded on a terminal attempt. Omitted (nil/empty/zero) fields are ignored
// so replaying the same terminal event is idempotent; any provided field that
// differs rejects the rewrite.
func terminalReplayMatches(existing, incoming UsageAttempt) bool {
	if existing.Status != incoming.Status {
		return false
	}
	if !sameReportedCount(existing.Input, incoming.Input) ||
		!sameReportedCount(existing.Read, incoming.Read) ||
		!sameReportedCount(existing.Write, incoming.Write) ||
		!sameReportedCount(existing.Output, incoming.Output) {
		return false
	}
	if incoming.CostUSD != nil {
		if existing.CostUSD == nil || *existing.CostUSD != *incoming.CostUSD {
			return false
		}
	}
	if incoming.PriceVersion != "" && existing.PriceVersion != incoming.PriceVersion {
		return false
	}
	if (incoming.Window > 0 && existing.Window != incoming.Window) ||
		(incoming.Estimate > 0 && existing.Estimate != incoming.Estimate) ||
		(incoming.Reserve > 0 && existing.Reserve != incoming.Reserve) {
		return false
	}
	if len(incoming.Recalls) > 0 && !slices.Equal(existing.Recalls, incoming.Recalls) {
		return false
	}
	return true
}

// RecordUsage stores one request attempt for a persisted session. Pending rows
// may transition to a terminal status once; terminal rows are immutable and
// replaying an identical terminal record is a no-op. Ephemeral sessions are
// never written to the formal table and return nil.
func (s *Store) RecordUsage(ctx context.Context, sessionID string, a UsageAttempt) error {
	sessionID = strings.TrimSpace(sessionID)
	normalized, err := normalizeUsageAttempt(sessionID, a)
	if err != nil {
		return err
	}
	if IsEphemeralSession(sessionID) {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var foundSession int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id=?`, sessionID).Scan(&foundSession); err != nil {
		return err
	}
	var otherSession string
	err = tx.QueryRowContext(ctx, `SELECT session_id FROM usage_attempts WHERE run_id = ? AND session_id <> ? LIMIT 1`, normalized.RunID, sessionID).Scan(&otherSession)
	if err == nil {
		return fmt.Errorf("usage: run %q already belongs to another session", normalized.RunID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	existing, found, err := getUsageAttemptTx(ctx, tx, sessionID, normalized.RunID, normalized.Attempt)
	if err != nil {
		return err
	}
	if !found {
		if err := insertUsageAttemptTx(ctx, tx, sessionID, normalized); err != nil {
			return err
		}
		return tx.Commit()
	}

	if existing.Purpose != normalized.Purpose || existing.Protocol != normalized.Protocol {
		return fmt.Errorf("usage: run %q attempt %d cannot change purpose/protocol", normalized.RunID, normalized.Attempt)
	}
	if existing.Status != "pending" {
		if normalized.Status == "pending" || !terminalReplayMatches(existing, normalized) {
			return fmt.Errorf("usage: run %q attempt %d is already terminal (%s)", normalized.RunID, normalized.Attempt, existing.Status)
		}
		return nil
	}

	// Both pending refreshes and pending->terminal transitions overlay every
	// reported field while keeping the original attempt creation time and any
	// unreported fields from the pending snapshot.
	merged := existing
	merged.Status = normalized.Status
	merged.Usage.Merge(normalized.Usage)
	if normalized.CostUSD != nil {
		merged.CostUSD = normalized.CostUSD
	}
	if normalized.PriceVersion != "" {
		merged.PriceVersion = normalized.PriceVersion
	}
	if normalized.Window > 0 {
		merged.Window = normalized.Window
	}
	if normalized.Estimate > 0 {
		merged.Estimate = normalized.Estimate
	}
	if normalized.Reserve > 0 {
		merged.Reserve = normalized.Reserve
	}
	if len(normalized.Recalls) > 0 {
		merged.Recalls = normalized.Recalls
	}
	if err := updateUsageAttemptTx(ctx, tx, sessionID, merged); err != nil {
		return err
	}
	return tx.Commit()
}

func insertUsageAttemptTx(ctx context.Context, tx *sql.Tx, sessionID string, a UsageAttempt) error {
	recallsJSON, err := json.Marshal(a.Recalls)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO usage_attempts (
			session_id, run_id, attempt, purpose, protocol, status,
			input_tokens, read_tokens, write_tokens, output_tokens,
			cost_usd, price_version, created_at,
			window_tokens, estimate_tokens, reserve_tokens, recalls_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, sessionID, a.RunID, a.Attempt, a.Purpose, a.Protocol, a.Status,
		nullInt64(a.Input), nullInt64(a.Read), nullInt64(a.Write), nullInt64(a.Output),
		nullFloat64(a.CostUSD), a.PriceVersion, a.CreatedAt,
		a.Window, a.Estimate, a.Reserve, string(recallsJSON))
	return err
}

func updateUsageAttemptTx(ctx context.Context, tx *sql.Tx, sessionID string, a UsageAttempt) error {
	recallsJSON, err := json.Marshal(a.Recalls)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE usage_attempts SET
			status = ?, input_tokens = ?, read_tokens = ?, write_tokens = ?, output_tokens = ?,
			cost_usd = ?, price_version = ?, window_tokens = ?, estimate_tokens = ?, reserve_tokens = ?, recalls_json = ?
		WHERE session_id = ? AND run_id = ? AND attempt = ? AND status = 'pending'
	`, a.Status, nullInt64(a.Input), nullInt64(a.Read), nullInt64(a.Write), nullInt64(a.Output),
		nullFloat64(a.CostUSD), a.PriceVersion, a.Window, a.Estimate, a.Reserve, string(recallsJSON),
		sessionID, a.RunID, a.Attempt)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return fmt.Errorf("usage: run %q attempt %d is no longer pending", a.RunID, a.Attempt)
	}
	return nil
}

func nullInt64(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullFloat64(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func getUsageAttemptTx(ctx context.Context, tx *sql.Tx, sessionID, runID string, attempt int) (UsageAttempt, bool, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT run_id, attempt, purpose, protocol, status,
			input_tokens, read_tokens, write_tokens, output_tokens,
			cost_usd, price_version, created_at,
			window_tokens, estimate_tokens, reserve_tokens, recalls_json
		FROM usage_attempts WHERE session_id = ? AND run_id = ? AND attempt = ?
	`, sessionID, runID, attempt)
	a, err := scanUsageAttempt(row)
	if errors.Is(err, sql.ErrNoRows) {
		return UsageAttempt{}, false, nil
	}
	if err != nil {
		return UsageAttempt{}, false, err
	}
	return a, true, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanUsageAttempt(row rowScanner) (UsageAttempt, error) {
	var a UsageAttempt
	var input, read, write, output sql.NullInt64
	var cost sql.NullFloat64
	var recallsJSON string
	if err := row.Scan(
		&a.RunID, &a.Attempt, &a.Purpose, &a.Protocol, &a.Status,
		&input, &read, &write, &output,
		&cost, &a.PriceVersion, &a.CreatedAt,
		&a.Window, &a.Estimate, &a.Reserve, &recallsJSON,
	); err != nil {
		return UsageAttempt{}, err
	}
	a.Input = nullToCount(input)
	a.Read = nullToCount(read)
	a.Write = nullToCount(write)
	a.Output = nullToCount(output)
	if cost.Valid {
		v := cost.Float64
		a.CostUSD = &v
	}
	if err := json.Unmarshal([]byte(recallsJSON), &a.Recalls); err != nil {
		return UsageAttempt{}, fmt.Errorf("usage: invalid recalls for run %q attempt %d: %w", a.RunID, a.Attempt, err)
	}
	if a.Recalls == nil {
		a.Recalls = []RecallRef{}
	}
	return a, nil
}

func nullToCount(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

// ListUsage returns a session's usage attempts newest first. Unknown or
// ephemeral sessions return an empty slice.
func (s *Store) ListUsage(ctx context.Context, sessionID string, limit int) ([]UsageAttempt, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, errors.New("usage: session id is required")
	}
	if limit <= 0 {
		limit = 50
	}
	if IsEphemeralSession(sessionID) {
		return []UsageAttempt{}, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT run_id, attempt, purpose, protocol, status,
			input_tokens, read_tokens, write_tokens, output_tokens,
			cost_usd, price_version, created_at,
			window_tokens, estimate_tokens, reserve_tokens, recalls_json
		FROM usage_attempts WHERE session_id = ?
		ORDER BY created_at DESC, rowid DESC LIMIT ?
	`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]UsageAttempt, 0)
	for rows.Next() {
		a, err := scanUsageAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
