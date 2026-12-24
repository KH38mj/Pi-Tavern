package activity

import "sort"

// Replay reduces a complete ordered event stream from an empty state.
func Replay(events []Event) (Snapshot, error) {
	r := NewReducer()
	for _, ev := range events {
		if _, err := r.Apply(ev); err != nil {
			return Snapshot{}, err
		}
	}
	return r.Snapshot(), nil
}

// ReplayFixture is a reusable local harness for collectors and reducer tests.
// It keeps only accepted events and can simulate duplicate delivery, cursor
// reconnects and a clean replay from scratch.
type ReplayFixture struct {
	reducer *Reducer
	events  map[string][]Event
}

// NewReplayFixture returns an empty replay fixture.
func NewReplayFixture() *ReplayFixture {
	return &ReplayFixture{reducer: NewReducer(), events: map[string][]Event{}}
}

// Apply feeds one event. Duplicate cursor delivery returns Duplicate=true and
// is not stored twice; conflicting delivery returns an error.
func (f *ReplayFixture) Apply(ev Event) (ApplyResult, error) {
	res, err := f.reducer.Apply(ev)
	if err != nil {
		return ApplyResult{}, err
	}
	if !res.Duplicate {
		f.events[ev.RunID] = append(f.events[ev.RunID], cloneEvent(ev))
	}
	return res, nil
}

// Feed applies events in order and stops at the first rejection.
func (f *ReplayFixture) Feed(events ...Event) error {
	for _, ev := range events {
		if _, err := f.Apply(ev); err != nil {
			return err
		}
	}
	return nil
}

// Snapshot returns the fixture's current projection.
func (f *ReplayFixture) Snapshot() Snapshot {
	return f.reducer.Snapshot()
}

// Events returns a flattened copy of accepted events ordered by run and seq.
func (f *ReplayFixture) Events() []Event {
	runIDs := make([]string, 0, len(f.events))
	for id := range f.events {
		runIDs = append(runIDs, id)
	}
	sort.Strings(runIDs)
	var out []Event
	for _, id := range runIDs {
		for _, ev := range f.events[id] {
			out = append(out, cloneEvent(ev))
		}
	}
	return out
}

// RunEvents returns accepted events for one run.
func (f *ReplayFixture) RunEvents(runID string) []Event {
	src := f.events[runID]
	out := make([]Event, 0, len(src))
	for _, ev := range src {
		out = append(out, cloneEvent(ev))
	}
	return out
}

// Reconnect returns only the missing suffix after a run cursor. A cursor that
// is invalid (negative or beyond the stored tail) returns the full run log so
// the caller rereads the current page instead of guessing.
func (f *ReplayFixture) Reconnect(runID string, afterSeq int64) []Event {
	src := f.events[runID]
	if afterSeq < 0 || (len(src) > 0 && afterSeq > src[len(src)-1].Seq) {
		return f.RunEvents(runID)
	}
	var out []Event
	for _, ev := range src {
		if ev.Seq > afterSeq {
			out = append(out, cloneEvent(ev))
		}
	}
	return out
}

// ReplayFresh replays the accepted log into a new reducer and returns the
// resulting projection, proving deterministic reduction.
func (f *ReplayFixture) ReplayFresh() (Snapshot, error) {
	return Replay(f.Events())
}
