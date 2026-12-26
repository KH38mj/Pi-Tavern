package world

import (
	"errors"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	RuleVersion   = 1
	AdvanceClock  = "clock.advance"
	LeaveLetter   = "letter.left"
	RecallLetter  = "letter.returned"
	ScheduleTask  = "task.scheduled"
	CancelTask    = "task.cancelled"
	ChangeItem    = "item.changed"
	UndoItem      = "item.compensated"
	deliveryDelay = 48 * 60
)

var (
	ErrInvalidCommand     = errors.New("world: invalid command")
	ErrDuplicateTrigger   = errors.New("world: repeated trigger")
	ErrDuplicateOperation = errors.New("world: operation already recorded")
	ErrCorruptEvent       = errors.New("world: invalid event")
)

// Command is host input after authorization, not an API or script payload.
// Amount is elapsed minutes, task delay or signed stock delta, depending on Rule.
// Knowledge is an opaque canonical Note for RecordNote only. Never expose raw commands.
type Command struct {
	OperationID, TriggerID string
	TurnID                 int64
	CandidateID            string
	Rule, Subject          string
	Amount                 int64
	Knowledge              string `json:",omitempty"`
	Target                 string // original inventory event for UndoItem only
}

// A clock event owns its entire ordered settlement list. No candidate can
// point halfway through a tick. Minute on each effect is the actual due time.
type Effect struct {
	Kind, Subject string
	Minute        int64
	Source        string // scheduling event
}

type Event struct {
	Edge
	Version    int
	RecordedAt int64 // UTC millis; audit only
	Minute     int64
	Command    Command
	Effects    []Effect
}

type Projection struct {
	Minute int64
	Jobs   map[string]Job
	Items  map[string]int64
}

type trigger struct {
	turn                int64
	candidate, rule, id string
}

type replayState struct {
	profile RuleProfile
	notes   noteLog
	Projection
	scheduled map[string]Event
	lastItem  map[string]Event
	fired     map[trigger]bool
}

func validKey(k string) bool {
	return len(k) > 0 && len(k) <= 256 && utf8.ValidString(k) && strings.TrimSpace(k) == k && !strings.ContainsAny(k, "\x00\r\n")
}

// Plan returns exactly one append, never a replacement state. The caller must
// check its durable receipt before Plan and compare-and-swap the head on commit.
func Plan(session, head string, events []Event, c Command, id string, recordedAt int64) (Event, error) {
	return PlanWithProfile(session, head, events, c, id, recordedAt, DefaultRuleProfile())
}

// PlanWithProfile is like Plan but evaluates commands against a validated host RuleProfile.
func PlanWithProfile(session, head string, events []Event, c Command, id string, recordedAt int64, profile RuleProfile) (Event, error) {
	for i := range events {
		if events[i].ID == id {
			return Event{}, ErrDuplicateEventID
		}
		if events[i].Command.OperationID == c.OperationID {
			return Event{}, ErrDuplicateOperation
		}
	}
	s, err := restoreWithProfile(session, head, events, profile)
	if err != nil {
		return Event{}, err
	}
	return s.apply(session, head, c, id, recordedAt)
}

func Replay(session, head string, events []Event) (Projection, error) {
	return ReplayWithProfile(session, head, events, DefaultRuleProfile())
}

// ReplayWithProfile deterministically replays events against a validated host RuleProfile.
func ReplayWithProfile(session, head string, events []Event, profile RuleProfile) (Projection, error) {
	s, err := restoreWithProfile(session, head, events, profile)
	if err != nil {
		return Projection{}, err
	}
	return s.Projection, nil
}

func normalizeRuleProfile(p RuleProfile) RuleProfile {
	def := DefaultRuleProfile()
	if p.DeliveryDelay <= 0 || p.DeliveryDelay > MaxAdvanceMinutes {
		p.DeliveryDelay = def.DeliveryDelay
	}
	if p.MaxAdvanceMinutes <= 0 || p.MaxAdvanceMinutes > MaxAdvanceMinutes {
		p.MaxAdvanceMinutes = def.MaxAdvanceMinutes
	}
	if p.MaxSettlements <= 0 || p.MaxSettlements > MaxSettlements {
		p.MaxSettlements = def.MaxSettlements
	}
	if p.MaxTaskDelay <= 0 || p.MaxTaskDelay > MaxAdvanceMinutes {
		p.MaxTaskDelay = def.MaxTaskDelay
	}
	if p.MaxItemDelta <= 0 || p.MaxItemDelta > DefaultMaxItemDelta {
		p.MaxItemDelta = def.MaxItemDelta
	}
	return p
}

// Recompute all derived fields rather than trusting persisted timestamps,
// compensation links or claimed settlements. Sibling branches are never applied.
func restore(session, head string, events []Event) (*replayState, error) {
	return restoreWithProfile(session, head, events, DefaultRuleProfile())
}

func restoreWithProfile(session, head string, events []Event, profile RuleProfile) (*replayState, error) {
	if session == "" {
		return nil, ErrInvalidCommand
	}
	edges := make([]Edge, len(events))
	ops := make(map[string]bool, len(events))
	for i, e := range events {
		if ops[e.Command.OperationID] {
			return nil, ErrDuplicateOperation
		}
		ops[e.Command.OperationID] = true
		edges[i] = e.Edge
	}
	chain, err := Ancestors(session, head, edges)
	if err != nil {
		return nil, err
	}
	s := &replayState{
		profile:    normalizeRuleProfile(profile),
		Projection: Projection{Jobs: map[string]Job{}, Items: map[string]int64{}},
		scheduled:  map[string]Event{},
		lastItem:   map[string]Event{},
		fired:      map[trigger]bool{},
	}
	for _, i := range chain {
		e := events[i]
		if e.Version != RuleVersion {
			return nil, ErrCorruptEvent
		}
		want, err := s.apply(session, e.Parent, e.Command, e.ID, e.RecordedAt)
		if err != nil || want.Minute != e.Minute || want.CompensationOf != e.CompensationOf || !slices.Equal(want.Causes, e.Causes) || !slices.Equal(want.Effects, e.Effects) {
			return nil, ErrCorruptEvent
		}
	}
	return s, nil
}

func (s *replayState) apply(session, head string, c Command, id string, at int64) (Event, error) {
	if !validKey(id) || !validKey(c.OperationID) || !validKey(c.TriggerID) || !validKey(c.CandidateID) || c.TurnID <= 0 || at <= 0 ||
		(!isPrivateRule(c.Rule) && c.Knowledge != "") || (c.Rule != AdvanceClock && !isPrivateRule(c.Rule) && !validKey(c.Subject)) || (c.Rule != UndoItem && c.Target != "") {
		return Event{}, ErrInvalidCommand
	}
	key := trigger{c.TurnID, c.CandidateID, c.Rule, c.TriggerID}
	if s.fired[key] {
		return Event{}, ErrDuplicateTrigger
	}
	e := Event{Edge: Edge{SessionID: session, ID: id, Parent: head}, Command: c, RecordedAt: at, Version: RuleVersion, Minute: s.Minute}
	name := c.Subject
	switch c.Rule {
	case RecordNote:
		if err := s.notes.append(&e); err != nil {
			return Event{}, err
		}
	case RecordProposal:
		if err := s.notes.appendProposal(&e); err != nil {
			return Event{}, err
		}
	case DecideProposal:
		if err := s.notes.appendDecision(&e); err != nil {
			return Event{}, err
		}
	case AdvanceClock:
		if name != "" {
			return Event{}, ErrInvalidCommand
		}
		jobs := make([]Job, 0, len(s.Jobs))
		for _, job := range s.Jobs {
			jobs = append(jobs, job)
		}
		next, due, err := DueBetweenWithLimits(s.Minute, c.Amount, jobs, s.profile.MaxAdvanceMinutes, s.profile.MaxSettlements)
		if err != nil {
			return Event{}, err
		}
		for _, j := range due {
			source := s.scheduled[j.ID]
			kind := "task.settled"
			if source.Command.Rule == LeaveLetter {
				kind = "letter.delivered"
			}
			e.Causes = append(e.Causes, source.ID)
			e.Effects = append(e.Effects, Effect{Kind: kind, Subject: j.ID, Minute: j.DueAt, Source: source.ID})
			j.Status = statusSettled
			s.Jobs[j.ID] = j
		}
		e.Minute = next
		s.Minute = next
	case ScheduleTask, LeaveLetter:
		if _, exists := s.Jobs[name]; exists {
			return Event{}, ErrInvalidCommand
		}
		delay := c.Amount
		if c.Rule == LeaveLetter {
			if delay != 0 {
				return Event{}, ErrInvalidCommand
			}
			delay = s.profile.DeliveryDelay
		} else if delay > s.profile.MaxTaskDelay {
			return Event{}, ErrInvalidCommand
		}
		if delay <= 0 || delay > math.MaxInt64-s.Minute {
			return Event{}, ErrInvalidCommand
		}
		s.Jobs[name] = Job{ID: name, DueAt: s.Minute + delay, StableOrder: int64(len(s.Jobs)) + 1, Status: statusPending}
		s.scheduled[name] = e
	case CancelTask, RecallLetter:
		j := s.Jobs[name]
		source := s.scheduled[name]
		if j.Status != statusPending || c.Amount != 0 || (c.Rule == RecallLetter) != (source.Command.Rule == LeaveLetter) {
			return Event{}, ErrInvalidCommand
		}
		e.Causes = []string{source.ID}
		j.Status = statusCancelled
		s.Jobs[name] = j
	case ChangeItem, UndoItem:
		previous, ok := s.lastItem[name]
		delta := c.Amount
		if c.Rule == UndoItem {
			if !ok || previous.Command.Rule != ChangeItem || c.Target != previous.ID || delta != 0 {
				return Event{}, ErrInvalidCommand
			}
			delta = -previous.Command.Amount
			e.CompensationOf = previous.ID
		}
		if ok {
			e.Causes = []string{previous.ID}
		}
		stock := s.Items[name]
		if delta == 0 || delta < -stock || delta > math.MaxInt64-stock {
			return Event{}, ErrInvalidCommand
		}
		s.Items[name] = stock + delta
		s.lastItem[name] = e
	default:
		return Event{}, ErrInvalidCommand
	}
	s.fired[key] = true
	return e, nil
}
