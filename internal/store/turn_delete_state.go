package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

// rollbackSnapshotTarget selects the variable/WI snapshot that should become
// active after removing turns. Prefer the earliest removed turn's pre-state
// (atomic rollback), then fall back to the latest surviving turn's post-state.
func rollbackSnapshotTarget(remaining, removed []Turn, currentVars, currentWI string) (string, string, bool, bool) {
	vars, wi := currentVars, currentWI
	varsSet, wiSet := false, false
	for i := range removed {
		if v, w, hasV, hasW := turnSnapshotFromState(removed[i].StateJSON, true); hasV || hasW {
			if hasV {
				vars = v
				varsSet = true
			}
			if hasW {
				wi = w
				wiSet = true
			}
			break
		}
	}
	if !varsSet && !wiSet {
		for i := len(remaining) - 1; i >= 0; i-- {
			if v, w, hasV, hasW := turnSnapshotFromState(remaining[i].StateJSON, false); hasV || hasW {
				if hasV {
					vars = v
					varsSet = true
				}
				if hasW {
					wi = w
					wiSet = true
				}
				break
			}
		}
	}
	return vars, wi, varsSet, wiSet
}

func turnSnapshotFromState(stateJSON string, pre bool) (string, string, bool, bool) {
	if strings.TrimSpace(stateJSON) == "" {
		return "", "", false, false
	}
	var st TurnState
	if json.Unmarshal([]byte(stateJSON), &st) != nil {
		return "", "", false, false
	}
	vars, wi := st.PostVarsJSON, st.PostWIStateJSON
	if pre {
		vars, wi = st.PreVarsJSON, st.PreWIStateJSON
	}
	hasV := strings.TrimSpace(vars) != ""
	hasW := strings.TrimSpace(wi) != ""
	return vars, wi, hasV, hasW
}

func deleteReason(turnID int64) string {
	return fmt.Sprintf("delete turn #%d", turnID)
}

// deleteMemoriesForTurnTx removes long-term memories whose provenance points at
// turns being deleted, so deleting/truncating a floor also rolls back memory
// distilled from that floor without touching other sessions or card-wide facts.
func deleteMemoriesForTurnTx(ctx context.Context, tx *sql.Tx, sessionID string, turnIDs []int64) error {
	if sessionID == "" || len(turnIDs) == 0 {
		return nil
	}
	// SQLite default max variables is usually 999; chunk conservatively.
	const chunk = 200
	for start := 0; start < len(turnIDs); start += chunk {
		end := start + chunk
		if end > len(turnIDs) {
			end = len(turnIDs)
		}
		args := make([]any, 0, end-start+1)
		args = append(args, sessionID)
		placeholders := make([]string, 0, end-start)
		for _, id := range turnIDs[start:end] {
			if id <= 0 {
				continue
			}
			args = append(args, id)
			placeholders = append(placeholders, "?")
		}
		if len(placeholders) == 0 {
			continue
		}
		q := "DELETE FROM memories WHERE source_session_id = ? AND source_turn_id IN (" + strings.Join(placeholders, ",") + ")"
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return err
		}
	}
	return nil
}

func turnIDsOf(turns []Turn) []int64 {
	ids := make([]int64, 0, len(turns))
	for _, t := range turns {
		ids = append(ids, t.ID)
	}
	return ids
}
