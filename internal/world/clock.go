// Package world holds deterministic world-state rules with no storage dependency.
package world

import (
	"errors"
	"math"
	"sort"
)

const (
	MaxAdvanceMinutes = 525600
	MaxSettlements    = 128
)

// Job is a scheduled world task. Status is pending, settled, or cancelled.
type Job struct {
	ID          string
	DueAt       int64
	StableOrder int64
	Status      string
}

const (
	statusPending   = "pending"
	statusSettled   = "settled"
	statusCancelled = "cancelled"
)

var (
	errNegativeNow     = errors.New("world: now must be non-negative")
	errInvalidDelta    = errors.New("world: delta must be positive and within cap")
	errClockOverflow   = errors.New("world: clock advance overflows")
	errEmptyJobID      = errors.New("world: job id is empty")
	errDuplicateJobID  = errors.New("world: duplicate job id")
	errInvalidOrder    = errors.New("world: stable order must be positive")
	errDuplicateOrder  = errors.New("world: duplicate stable order")
	errInvalidDueAt    = errors.New("world: due minute must be positive")
	errInvalidStatus   = errors.New("world: unknown job status")
	errOverduePending  = errors.New("world: pending job is overdue")
	errFutureSettled   = errors.New("world: settled job is in the future")
	errSettlementLimit = errors.New("world: settlement limit exceeded")
)

// DueBetween validates jobs and advances the story clock from now by delta minutes.
// It returns the new minute and an independent pending-job copy due in (now, new],
// ordered by DueAt then StableOrder. Any rejection returns the old minute and nil.
func DueBetween(now, delta int64, jobs []Job) (int64, []Job, error) {
	return DueBetweenWithLimits(now, delta, jobs, MaxAdvanceMinutes, MaxSettlements)
}

// DueBetweenWithLimits is like DueBetween but enforces caller-provided caps
// bounded by the host constants MaxAdvanceMinutes and MaxSettlements.
func DueBetweenWithLimits(now, delta int64, jobs []Job, maxDelta int64, maxSettlements int) (int64, []Job, error) {
	if maxDelta <= 0 || maxDelta > MaxAdvanceMinutes {
		maxDelta = MaxAdvanceMinutes
	}
	if maxSettlements <= 0 || maxSettlements > MaxSettlements {
		maxSettlements = MaxSettlements
	}
	if now < 0 {
		return now, nil, errNegativeNow
	}
	if delta <= 0 || delta > maxDelta {
		return now, nil, errInvalidDelta
	}
	if now > math.MaxInt64-delta {
		return now, nil, errClockOverflow
	}
	newMinute := now + delta
	seenID := make(map[string]struct{}, len(jobs))
	seenOrder := make(map[int64]struct{}, len(jobs))
	due := make([]Job, 0)
	for _, job := range jobs {
		if job.ID == "" {
			return now, nil, errEmptyJobID
		}
		if _, ok := seenID[job.ID]; ok {
			return now, nil, errDuplicateJobID
		}
		seenID[job.ID] = struct{}{}
		if job.StableOrder <= 0 {
			return now, nil, errInvalidOrder
		}
		if _, ok := seenOrder[job.StableOrder]; ok {
			return now, nil, errDuplicateOrder
		}
		seenOrder[job.StableOrder] = struct{}{}
		if job.DueAt <= 0 {
			return now, nil, errInvalidDueAt
		}
		switch job.Status {
		case statusPending:
			if job.DueAt <= now {
				return now, nil, errOverduePending
			}
			if job.DueAt <= newMinute {
				due = append(due, job)
				if len(due) > maxSettlements {
					return now, nil, errSettlementLimit
				}
			}
		case statusSettled:
			if job.DueAt > now {
				return now, nil, errFutureSettled
			}
		case statusCancelled:
		default:
			return now, nil, errInvalidStatus
		}
	}
	sort.Slice(due, func(i, j int) bool {
		if due[i].DueAt != due[j].DueAt {
			return due[i].DueAt < due[j].DueAt
		}
		return due[i].StableOrder < due[j].StableOrder
	})
	return newMinute, due, nil
}
