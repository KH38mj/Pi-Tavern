package store

// Ephemeral world events are anchored to stable turn IDs and candidate IDs.
// Destructive edits are rejected when the affected suffix still holds events,
// because those events would lose their evidence turn or selected candidate.
// Deleting the whole session and tail-only candidate operations keep every
// existing identity, so they stay allowed.
func (e *ephemeralEntry) worldEventsAtOrAfter(turnID int64) bool {
	if e == nil || len(e.world.events) == 0 {
		return false
	}
	affected := make(map[int64]bool)
	started := false
	for _, t := range e.turns {
		if t.ID == turnID {
			started = true
		}
		if started {
			affected[t.ID] = true
		}
	}
	if !started {
		return false
	}
	for _, ev := range e.world.events {
		if affected[ev.Command.TurnID] {
			return true
		}
	}
	return false
}

func (e *ephemeralEntry) guardWorldSuffix(turnID int64) error {
	if e.worldEventsAtOrAfter(turnID) {
		return ErrHistoricalSwipeNeedsFork
	}
	return nil
}

// Switching a historical floor changes the active path after that floor; the
// tail floor has no suffix to invalidate.
func (e *ephemeralEntry) guardWorldHistorySuffix(turnID int64, tail bool) error {
	if tail {
		return nil
	}
	return e.guardWorldSuffix(turnID)
}

func (e *ephemeralEntry) guardWorldAny() error {
	if e != nil && len(e.world.events) > 0 {
		return ErrHistoricalSwipeNeedsFork
	}
	return nil
}
