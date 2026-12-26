package agent

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

const defaultMaxConcurrentIdleRollups = 2

type idleTimerEntry struct {
	timer *time.Timer
	seq   uint64
}

type idleRollupRun struct {
	id     uint64
	cancel context.CancelFunc
}

// idleRollupScheduler owns per-session idle timers and single-flight background
// chapter rollup workers for an Engine. Timers are only armed for sessions that
// commit a non-regenerate assistant turn in this process, preserving prefix-cache
// supremacy (never rolling up before CacheTTLSeconds of inactivity) and bounding
// background token spend.
type idleRollupScheduler struct {
	mu             sync.Mutex
	baseCtx        context.Context
	baseCancel     context.CancelFunc
	closed         bool
	nextSeq        uint64
	timers         map[string]idleTimerEntry
	inFlight       map[string]*idleRollupRun
	activeSessions map[string]int
	activePiTurns  int
	piBgSem        chan struct{}
	directBgSem    chan struct{}
	wg             sync.WaitGroup
}

func newIdleRollupScheduler() *idleRollupScheduler {
	return newIdleRollupSchedulerWithLimit(defaultMaxConcurrentIdleRollups)
}

func newIdleRollupSchedulerWithLimit(maxDirect int) *idleRollupScheduler {
	if maxDirect <= 0 {
		maxDirect = defaultMaxConcurrentIdleRollups
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	return &idleRollupScheduler{
		baseCtx:        baseCtx,
		baseCancel:     baseCancel,
		timers:         make(map[string]idleTimerEntry),
		inFlight:       make(map[string]*idleRollupRun),
		activeSessions: make(map[string]int),
		piBgSem:        make(chan struct{}, 1),
		directBgSem:    make(chan struct{}, maxDirect),
	}
}

// beginInteractive marks an interactive turn as active for sessionID, stops any
// pending idle timer for sessionID, and cancels any in-flight background rollup
// for sessionID (or for all sessions when allSessions is true, e.g. Pi RPC mode
// where a shared process mutex pirpc.Client.runMu serializes turns).
func (s *idleRollupScheduler) beginInteractive(sessionID string, allSessions bool) func() {
	if s == nil {
		return func() {}
	}
	var cancels []context.CancelFunc
	s.mu.Lock()
	if sessionID != "" {
		s.activeSessions[sessionID]++
		if entry, ok := s.timers[sessionID]; ok {
			entry.timer.Stop()
			delete(s.timers, sessionID)
		}
	}
	if allSessions {
		s.activePiTurns++
		for _, run := range s.inFlight {
			cancels = append(cancels, run.cancel)
		}
	} else if sessionID != "" {
		if run, ok := s.inFlight[sessionID]; ok {
			cancels = append(cancels, run.cancel)
		}
	}
	s.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			if sessionID != "" {
				if n := s.activeSessions[sessionID] - 1; n <= 0 {
					delete(s.activeSessions, sessionID)
				} else {
					s.activeSessions[sessionID] = n
				}
			}
			if allSessions && s.activePiTurns > 0 {
				s.activePiTurns--
			}
			s.mu.Unlock()
		})
	}
}

// schedule arms or resets the per-session idle timer to delay.
func (s *idleRollupScheduler) schedule(e *Engine, sessionID string, delay time.Duration) {
	if s == nil || e == nil || e.store == nil || sessionID == "" || delay <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if prev, ok := s.timers[sessionID]; ok {
		prev.timer.Stop()
		delete(s.timers, sessionID)
	}
	s.nextSeq++
	seq := s.nextSeq
	timer := time.AfterFunc(delay, func() {
		s.onTimer(e, sessionID, seq)
	})
	s.timers[sessionID] = idleTimerEntry{timer: timer, seq: seq}
}

func (s *idleRollupScheduler) onTimer(e *Engine, sessionID string, seq uint64) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	entry, ok := s.timers[sessionID]
	if !ok || entry.seq != seq {
		s.mu.Unlock()
		return
	}
	delete(s.timers, sessionID)
	if s.activeSessions[sessionID] > 0 {
		s.mu.Unlock()
		return
	}
	if _, running := s.inFlight[sessionID]; running {
		s.mu.Unlock()
		return
	}
	s.nextSeq++
	runID := s.nextSeq
	bgCtx, cancel := context.WithCancel(s.baseCtx)
	s.inFlight[sessionID] = &idleRollupRun{id: runID, cancel: cancel}
	s.wg.Add(1)
	s.mu.Unlock()

	go s.runBackground(e, sessionID, runID, bgCtx, cancel)
}

func (s *idleRollupScheduler) runBackground(e *Engine, sessionID string, runID uint64, bgCtx context.Context, cancel context.CancelFunc) {
	defer s.wg.Done()
	defer func() {
		cancel()
		s.mu.Lock()
		if cur, ok := s.inFlight[sessionID]; ok && cur.id == runID {
			delete(s.inFlight, sessionID)
		}
		s.mu.Unlock()
	}()

	if bgCtx.Err() != nil || e == nil || e.store == nil {
		return
	}

	cfg, err := e.store.GetSettings(bgCtx, true)
	if err != nil || !cfg.MagicContextEnabled || !cfg.IdleRollupEnabled || cfg.CacheTTLSeconds <= 0 {
		return
	}

	// Pre-trigger quota check: if the session has an active rollup/catchup grant
	// for its current scope, never trigger or occupy a worker slot when quota is
	// exhausted, expired, or pending.
	if _, _, scope := e.CatchupScope(bgCtx, sessionID); scope != "" {
		grant, hasGrant, gErr := e.store.ActiveCatchupGrant(bgCtx, sessionID, scope)
		if gErr != nil {
			return
		}
		if hasGrant {
			remCalls, remInput, bErr := e.store.CatchupBalance(bgCtx, grant)
			if bErr != nil || remCalls <= 0 || remInput <= 0 {
				return
			}
		}
	}

	usePi := e.UsePiRPC(cfg)
	if usePi {
		// In Pi RPC mode, yield immediately to any interactive turn and allow at
		// most one background rollup at a time on the shared RPC process.
		s.mu.Lock()
		busy := s.closed || s.activePiTurns > 0 || s.activeSessions[sessionID] > 0
		s.mu.Unlock()
		if busy {
			return
		}
		select {
		case <-bgCtx.Done():
			return
		case s.piBgSem <- struct{}{}:
			defer func() { <-s.piBgSem }()
		}
		s.mu.Lock()
		busy = s.closed || s.activePiTurns > 0 || s.activeSessions[sessionID] > 0
		s.mu.Unlock()
		if busy || bgCtx.Err() != nil {
			return
		}
	} else {
		// In direct-LLM mode, bound global cross-session background rollup
		// concurrency so simultaneous idle expirations cannot burst model calls.
		s.mu.Lock()
		busy := s.closed || s.activeSessions[sessionID] > 0
		s.mu.Unlock()
		if busy {
			return
		}
		select {
		case <-bgCtx.Done():
			return
		case s.directBgSem <- struct{}{}:
			defer func() { <-s.directBgSem }()
		}
		s.mu.Lock()
		busy = s.closed || s.activeSessions[sessionID] > 0
		s.mu.Unlock()
		if busy || bgCtx.Err() != nil {
			return
		}
	}

	// Re-check opt-in setting after waiting for a concurrency slot in case the
	// user toggled background idle rollup OFF while queued.
	cfg, err = e.store.GetSettings(bgCtx, true)
	if err != nil || !cfg.MagicContextEnabled || !cfg.IdleRollupEnabled || cfg.CacheTTLSeconds <= 0 {
		return
	}

	turns, err := e.store.ListTurns(bgCtx, sessionID)
	if err != nil || len(turns) == 0 {
		return
	}
	// Prefix-cache supremacy guard: never roll up until CacheTTLSeconds of
	// inactivity has genuinely elapsed since the last assistant turn.
	lastAssistant := lastAssistantTurnTime(turns)
	if lastAssistant <= 0 {
		return
	}
	ttlMs := int64(cfg.CacheTTLSeconds) * 1000
	elapsed := time.Now().UnixMilli() - lastAssistant
	if elapsed < ttlMs {
		remaining := time.Duration(ttlMs-elapsed) * time.Millisecond
		if remaining < 5*time.Millisecond {
			remaining = 5 * time.Millisecond
		}
		s.mu.Lock()
		canReschedule := !s.closed && s.activeSessions[sessionID] == 0
		s.mu.Unlock()
		if canReschedule && bgCtx.Err() == nil {
			s.schedule(e, sessionID, remaining)
		}
		return
	}

	limitTurns := len(turns)
	if limitTurns > 0 && turns[limitTurns-1].Role == "user" {
		limitTurns--
	}
	if limitTurns <= 0 {
		return
	}

	_, err = e.rollupSessionChapterLimited(bgCtx, sessionID, false, limitTurns)
	if err == nil || errors.Is(err, store.ErrChapterRollupConflict) || errors.Is(err, store.ErrCatchupDenied) || errors.Is(err, contextbudget.ErrLocal) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
}

func (s *idleRollupScheduler) close() {
	if s == nil {
		return
	}
	var cancels []context.CancelFunc
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		for id, entry := range s.timers {
			entry.timer.Stop()
			delete(s.timers, id)
		}
		for _, run := range s.inFlight {
			cancels = append(cancels, run.cancel)
		}
	}
	baseCancel := s.baseCancel
	s.mu.Unlock()

	if baseCancel != nil {
		baseCancel()
	}
	for _, cancel := range cancels {
		cancel()
	}
	s.wg.Wait()
}

func (e *Engine) isPiRPCActive(ctx context.Context) bool {
	if e == nil || e.piClient == nil || e.store == nil {
		return false
	}
	cfg, err := e.store.GetSettings(ctx, false)
	if err != nil {
		return false
	}
	return e.UsePiRPC(cfg)
}

func (e *Engine) beginInteractiveTurn(sessionID string, allSessions bool) func() {
	if e == nil || e.idleRollup == nil {
		return func() {}
	}
	return e.idleRollup.beginInteractive(sessionID, allSessions)
}

func (e *Engine) scheduleIdleRollup(sessionID string, delay time.Duration) {
	if e == nil || e.idleRollup == nil {
		return
	}
	e.idleRollup.schedule(e, sessionID, delay)
}

func (e *Engine) setIdleRollupConcurrency(limit int) {
	if e == nil {
		return
	}
	if e.idleRollup != nil {
		e.idleRollup.close()
	}
	e.idleRollup = newIdleRollupSchedulerWithLimit(limit)
}

// Close stops all pending background idle rollup timers, cancels any in-flight
// background rollups, and waits for background worker goroutines to exit.
func (e *Engine) Close() {
	if e == nil || e.idleRollup == nil {
		return
	}
	e.idleRollup.close()
}
