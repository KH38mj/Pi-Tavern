package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

type CatchupApproval struct {
	Grant store.CatchupGrant
	Tier2 bool
	Wall  time.Duration
}
type catchupKey struct{}

func WithCatchup(ctx context.Context, a CatchupApproval) context.Context {
	return context.WithValue(ctx, catchupKey{}, a)
}

// The fingerprint is not a bearer credential. Never incorporate API keys or
// expose endpoint URLs to the panel. The desktop supplies a fresh grant ID.
func (e *Engine) CatchupScope(ctx context.Context, sid string) (store.AppSettings, string, string) {
	cfg, err := e.store.GetSettings(ctx, false)
	if err != nil || !cfg.MagicContextEnabled || cfg.ContextWindow <= 0 || store.IsEphemeralSession(sid) || strings.TrimSpace(cfg.DefaultModel) == "" || cfg.SummaryModel != "" && cfg.SummaryModel != cfg.DefaultModel {
		return cfg, "", ""
	}
	s, err := e.store.GetSession(ctx, sid)
	if err != nil || s.CardID == store.ScratchCardID {
		return cfg, "", ""
	}
	proto := "chat"
	if e.UsePiRPC(cfg) {
		sb, ok := e.piClient.(interface{ SupportsSingleBatch() bool })
		if !ok || !sb.SupportsSingleBatch() {
			return cfg, "", ""
		}
		proto = "pi"
	} else if strings.EqualFold(cfg.ProviderType, "gemini") {
		proto = "gemini"
	}
	routeID, routeAPI, credRef := "", "", ""
	var credVer int64
	if rs, rErr := e.store.GetRoutesState(ctx); rErr == nil {
		hasRouteState := rs.ConfigVersion > 1 || len(rs.Routes) > 0
		if hasRouteState && (strings.TrimSpace(rs.ActiveSelection.RouteID) == "" || strings.TrimSpace(rs.ActiveSelection.ModelID) == "") {
			return cfg, "", ""
		}
		if rs.ActiveSelection.SummaryStatus == store.SummaryStatusUnresolved {
			return cfg, "", ""
		}
		if rs.ActiveSelection.SummaryStatus == store.SummaryStatusExplicit &&
			(rs.ActiveSelection.SummaryRouteID != rs.ActiveSelection.RouteID || rs.ActiveSelection.SummaryModelID != rs.ActiveSelection.ModelID) {
			return cfg, "", ""
		}
		routeID = rs.ActiveSelection.RouteID
		for _, r := range rs.Routes {
			if r.RouteID == routeID {
				routeAPI = r.API
				credRef = r.CredentialRef
				credVer = r.CredentialVersion
				break
			}
		}
	}
	raw, _ := json.Marshal([]any{"player-v1", sid, s.CardID, cfg.RuntimeMode, cfg.RuntimeSource, cfg.ModelsSource, cfg.DefaultModel, cfg.ProviderType, cfg.BaseURL, cfg.SummaryModel, cfg.ContextWindow, cfg.HotWindowTurns, cfg.RollupChunkTurns, proto, routeID, routeAPI, credRef, credVer})
	return cfg, proto, fmt.Sprintf("%x", sha256.Sum256(raw))
}

type recoveryAttempt struct {
	afterArchive       bool
	estimate           contextbudget.Estimate
	history            []store.Turn
	chapters, injected []store.SessionChapter
	costs              []int
	mvu                bool
	ledger             *accounting
	revision           int64
	reads              store.MessageCommit
}

func (e *Engine) RunTurnWithThinking(ctx context.Context, sid, model string, regen bool, level *string, emit func(StreamEvent)) error {
	endInteractive := e.beginInteractiveTurn(sid, e.isPiRPCActive(ctx))
	defer endInteractive()
	a, ok := ctx.Value(catchupKey{}).(CatchupApproval)
	if !ok || regen || a.Grant.SessionID != sid || a.Wall <= 0 {
		return e.runPlannedTurn(ctx, sid, model, regen, level, emit, nil)
	}
	cfg, proto, scope := e.CatchupScope(ctx, sid)
	if scope == "" || scope != a.Grant.Scope || resolveRequestedModel(cfg, model, proto == "pi") != resolveRequestedModel(cfg, "", proto == "pi") {
		return store.ErrCatchupDenied
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	op := hex.EncodeToString(nonce[:])
	ctx = store.WithCatchupCursor(ctx, op)
	// A failed close must not emit an error after a successful done frame.
	// The committed receipt remains authoritative; other cursors fail closed
	// until startup recovery if the store is unavailable.
	defer e.store.CloseCatchupCursor(sid, op)
	// Expose one cursor before any model dispatch, even across replanning.
	send := emit
	var started bool
	emit = func(ev StreamEvent) {
		if ev.Type == "run_started" {
			if started {
				return
			}
			started = true
			ev.RunID = "send_" + op
		}
		send(ev)
	}
	deadline := time.Now().Add(a.Wall)
	if exp := time.UnixMilli(a.Grant.ExpiresAt); exp.Before(deadline) {
		deadline = exp
	}
	var pinned []store.Turn
	prev := 0
	for n := 1; ; n++ {
		r := &recoveryAttempt{history: pinned, afterArchive: n > 1}
		err := e.runPlannedTurn(ctx, sid, model, false, level, emit, r)
		// Only a pre-dispatch, local budget refusal is eligible. No provider
		// retries, tool continuations, scratch sessions or partial outputs.
		if !errors.Is(err, contextbudget.ErrLocal) || r.ledger == nil || r.ledger.attempt != 0 || !r.estimate.Exceeded() {
			return err
		}
		if prev != 0 && r.estimate.Input >= prev {
			return errors.New("追赶后实际请求未缩短，已停止")
		}
		prev = r.estimate.Input
		pinned = r.history
		limited, cancel := context.WithDeadline(ctx, deadline)
		err = e.recoverBatch(limited, a, r, proto, deadline, op, n, emit)
		cancel()
		if err != nil {
			return fmt.Errorf("自动归档停止：%w", err)
		}
	}
}

func textCost(s string) int {
	b, _ := json.Marshal(s)
	return max(1, contextbudget.TokensForBytes(len(b)-2))
}
func chapterCost(c store.SessionChapter, mvu bool) int {
	// Count the common container once in fixed overhead, not once per chapter.
	block := FormatFrozenChaptersPrefix([]store.SessionChapter{c}, mvu)
	i := strings.Index(block, "### ")
	if i < 0 {
		return 0
	}
	return textCost(strings.TrimSuffix(block[i:], "</archived_story_chapters>"))
}
func (r *recoveryAttempt) plan(cfg store.AppSettings, limits contextbudget.CatchupLimits) (contextbudget.Batch, error) {
	var empty contextbudget.Batch
	if len(r.history) < 4 || r.history[len(r.history)-1].Role != "user" || len(r.history) != len(r.costs) {
		return empty, contextbudget.ErrLocal
	}
	if _, err := validateRollupChapters(r.history, r.chapters); err != nil {
		return empty, err
	}
	fixed := r.estimate.Input
	var spans []contextbudget.Segment
	add := func(first, last, tokens, tier int, blocked bool) {
		fixed -= tokens
		spans = append(spans, contextbudget.Segment{ID: fmt.Sprintf("%d:%d", tier, first), First: first, Last: last, Tokens: tokens, Tier: tier, Blocked: blocked, View: "player"})
	}
	cut := 0
	for _, c := range r.injected {
		tier := 1
		if c.ID == 0 {
			tier = 2
		}
		add(c.StartFloor, c.EndFloor, chapterCost(c, r.mvu), tier, false)
		cut = c.EndFloor
	}
	end := len(r.history) - 1
	for i := cut; i < end; i++ {
		blocked := r.costs[i] == 0 || len(store.ExtractTurnImages(r.history[i].StateJSON)) > 0
		for _, c := range r.chapters {
			if c.StartFloor <= i+1 && c.EndFloor >= i+1 {
				blocked = true
				break
			}
		}
		add(i+1, i+1, max(1, r.costs[i]), 0, blocked)
	}
	if fixed < 0 {
		return empty, errors.New("无法安全估算预设处理后的历史大小")
	}
	chunk := max(4, cfg.RollupChunkTurns)
	out := min(limits.BatchOutput, 160)
	plan := contextbudget.PlanCatchup(contextbudget.CatchupInput{Window: r.estimate.Window, Reply: r.estimate.Reply, Tools: r.estimate.Tools > 0, Fixed: fixed, Hot: max(6, cfg.HotWindowTurns), Chunk: chunk, FanIn: 4, Summary: out, Digest: min(120, out), Wrapper: 512 + 12*min(chunk, len(r.history)), View: "player", Now: time.Now(), PerCall: time.Second, Grant: limits}, spans)
	if len(plan.Steps) == 0 {
		return empty, fmt.Errorf("%w；完整方案不满足授权或容量限制（%s）", contextbudget.ErrLocal, plan.Stop)
	}
	// Preflight the entire known source, not just the first batch.
	for _, b := range plan.Steps {
		if b.Tier == 1 {
			sys, user, err := catchupPrompt(1, b.First, r.history[b.First-1:b.Last], nil)
			if err != nil {
				return empty, err
			}
			if textCost(sys)+textCost(user)+64 > b.Input {
				return empty, fmt.Errorf("第 #%d 至 #%d 楼完整原文超出本批输入预算", b.First, b.Last)
			}
		}
	}
	return plan.Steps[0], nil
}

func (e *Engine) recoverBatch(ctx context.Context, a CatchupApproval, r *recoveryAttempt, proto string, deadline time.Time, op string, n int, emit func(StreamEvent)) error {
	g := a.Grant
	cfg, p, scope := e.CatchupScope(ctx, g.SessionID)
	if p != proto || scope != g.Scope || scope == "" {
		return store.ErrCatchupDenied
	}
	calls, total, err := e.store.CatchupBalance(ctx, g)
	if err != nil {
		return store.ErrCatchupDenied
	}
	b, err := r.plan(cfg, contextbudget.CatchupLimits{Authorized: true, Tier2: a.Tier2, Calls: calls, TotalInput: total, BatchInput: g.BatchInput, BatchOutput: g.BatchOutput, Remaining: time.Until(deadline), Expires: deadline})
	if err != nil {
		return err
	}
	target := r.history[b.First-1 : b.Last]
	var sources []store.SessionChapter
	before := 0
	if b.Tier == 2 {
		for _, c := range r.injected {
			if c.StartFloor >= b.First && c.EndFloor <= b.Last {
				sources = append(sources, c)
				before += chapterCost(c, r.mvu)
			}
		}
	} else {
		for _, cost := range r.costs[b.First-1 : b.Last] {
			before += cost
		}
	}
	sys, user, err := catchupPrompt(b.Tier, b.First, target, sources)
	if err != nil {
		return err
	}
	if reuseTarget, hasReuse := turnReuseFromContext(ctx); hasReuse {
		curTurns, lErr := e.store.ListTurns(ctx, g.SessionID)
		if lErr != nil {
			return lErr
		}
		if err := ValidateTurnReuseSnapshot(g.SessionID, curTurns, reuseTarget); err != nil {
			return err
		}
	}
	c := store.CatchupCharge{SessionID: g.SessionID, Scope: scope, GrantID: g.ID, Epoch: g.Epoch, OperationID: op, BatchNo: n, Protocol: p, RunID: fmt.Sprintf("cu_%s_%d", op, n), Tier: b.Tier, Input: b.Input, Output: b.MaxOutput}
	ctx = store.WithCatchupPath(ctx, r.history, r.revision, r.reads)
	raw, err := e.dispatchArchive(ctx, c, sys, user)
	if err != nil {
		return err
	}
	ch, mem, err := parseCatchupText(raw, b.Tier)
	if err != nil {
		return errors.New("归档回复结构异常，未采用")
	}
	if _, _, fresh := e.CatchupScope(ctx, g.SessionID); fresh != scope || ctx.Err() != nil {
		return store.ErrCatchupDenied
	}
	ch.StartFloor = b.First
	ch.EndFloor = b.Last
	ch.Pinned = true
	ch.ChapterIndex = 1
	for _, prior := range r.chapters {
		if prior.EndFloor < b.First {
			ch.ChapterIndex = max(ch.ChapterIndex, prior.ChapterIndex+1)
		}
	}
	if b.Tier == 2 {
		ch.Title = digestPrefixTitle
	}
	after := chapterCost(ch, r.mvu)
	if b.Tier == 1 && len(r.injected) == 0 {
		after = textCost(FormatFrozenChaptersPrefix([]store.SessionChapter{ch}, r.mvu))
	}
	if after <= 0 || after >= before || after > b.MaxOutput {
		return errors.New("提要含包装后未缩短或超过本批空间，未采用")
	}
	if b.Tier == 2 {
		return e.store.CommitCatchupDigest(ctx, store.ChapterDigest{SessionID: g.SessionID, View: "player", Policy: "v1", Summary: ch.Summary, Sources: sources}, c)
	}
	saved, err := e.store.CommitCatchupChapter(ctx, store.ChapterRollupCommit{SessionID: g.SessionID, Chapter: ch, Memories: mem, Snapshot: store.CaptureChapterRollupSnapshot(target, b.First, r.chapters)}, c)
	if err == nil {
		emit(StreamEvent{Type: "chapter_rollup", Chapter: saved})
	}
	return err
}

func (r *recoveryAttempt) pin(turns []store.Turn) error {
	if len(r.history) > 0 && !slices.Equal(r.history, turns) {
		return store.ErrTurnConflict
	}
	r.history = turns
	r.costs = make([]int, len(turns))
	return nil
}
