package store

import (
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
