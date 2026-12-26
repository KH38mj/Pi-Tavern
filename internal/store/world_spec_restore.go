package store

import "github.com/pi-tavern/pi-tavern/internal/world"

// stripRestoredOwnedVars removes world-owned stat_data fields from a variable
// snapshot restored from a swipe candidate, pre/post turn state, legacy row or
// direct commit, so the same session never revives values only the world ledger
// may own. Non-owned fields are preserved; callers load the session's fixed
// spec first so a corrupt snapshot fails closed.
func stripRestoredOwnedVars(spec *world.Spec, rawVarsJSON string) string {
	return world.StripOwnedPathsJSON(spec, rawVarsJSON)
}
