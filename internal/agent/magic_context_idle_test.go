package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func seedFormalTestCard(t testing.TB, st *store.Store) string {
	t.Helper()
	dir := t.TempDir()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "测试角色",
			"description": "测试角色设定。",
			"first_mes":   "你好。",
		},
	})
	if err := os.WriteFile(filepath.Join(dir, "card.json"), cardBytes, 0644); err != nil {
		t.Fatalf("WriteFile card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(context.Background(), dir, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("ScanDirectory: err=%v len=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(context.Background(), summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}
	return summaries[0].ID
}

func saveSettingsWithContextWindow(t testing.TB, st *store.Store, cfg store.AppSettings, window int) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings scope: %v", err)
	}
	cfg.ContextWindow = window
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings window: %v", err)
	}
}

func seedAuthorizedIdleRollupGrant(t testing.TB, st *store.Store, eng *Engine, sessionID, grantID string, calls, totalInput int) store.CatchupGrant {
	t.Helper()
	ctx := context.Background()
	_, _, scope := eng.CatchupScope(ctx, sessionID)
	if scope == "" {
		t.Fatalf("expected non-empty CatchupScope for session %s", sessionID)
	}
	grant := store.CatchupGrant{
		ID:          grantID,
		SessionID:   sessionID,
		Scope:       scope,
		Epoch:       1,
		ExpiresAt:   time.Now().Add(10 * time.Minute).UnixMilli(),
		Calls:       calls,
		TotalInput:  totalInput,
		BatchInput:  8192,
		BatchOutput: 512,
	}
	if err := st.PutCatchupGrant(ctx, grant); err != nil {
		t.Fatalf("PutCatchupGrant %s: %v", grantID, err)
	}
	return grant
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestMagicContextRollupDeferredUntilCacheTTLIdle(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		mu.Lock()
		requests = append(requests, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(body, "剧情归档编辑") {
			payload, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{
					"content": "<chapter_card><title>旧梦归档</title><summary>前四楼的约定与出发。</summary><state>清晨，港口。</state><hooks>归还怀表。</hooks></chapter_card>",
				}}},
			})
			_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"delta": map[string]any{"content": "新一天的回应。"}}},
		})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "idle.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	cfg, _ := st.GetSettings(ctx, true)
	cfg.ProviderType = "openai"
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"
	cfg.DefaultModel = "test-model"
	cfg.MagicContextEnabled = true
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	cfg.CacheTTLSeconds = 1
	_, _ = st.SaveSettings(ctx, cfg)

	sess, err := st.CreateSession(ctx, "sess_idle", store.ScratchCardID, "空闲归档", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < 5; i++ {
		_, _ = st.AppendTurn(ctx, sess.ID, "user", "旧问题", "")
		_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "旧回答", "")
	}
	// Fresh activity must not trigger a rollup during the TTL window.
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "刚说完的新问题", "")
	eng := newLoopbackTestEngine(st)
	defer eng.Close()
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn fresh: %v", err)
	}
	chapters, _ := st.ListSessionChapters(ctx, sess.ID)
	if len(chapters) != 0 {
		t.Fatalf("rollup must be deferred while cache TTL has not elapsed, got %+v", chapters)
	}

	// Waiting longer than CacheTTLSeconds makes the next turn roll up old floors first.
	time.Sleep(1100 * time.Millisecond)
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "很久以后的新问题", "")
	var events []StreamEvent
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) { events = append(events, ev) }); err != nil {
		t.Fatalf("RunTurn idle: %v", err)
	}
	chapters, _ = st.ListSessionChapters(ctx, sess.ID)
	if len(chapters) != 1 || chapters[0].Title != "旧梦归档" || chapters[0].EndFloor != 4 {
		t.Fatalf("expected deferred rollup of first four floors, got %+v", chapters)
	}
	foundEvent := false
	for _, ev := range events {
		if ev.Type == "chapter_rollup" && ev.Chapter != nil && ev.Chapter.Title == "旧梦归档" {
			foundEvent = true
		}
	}
	if !foundEvent {
		t.Fatalf("expected chapter_rollup event on idle sweep, got %+v", events)
	}
	mu.Lock()
	last := requests[len(requests)-1]
	mu.Unlock()
	if !strings.Contains(last, "archived_story_chapters") || !strings.Contains(last, "旧梦归档") {
		t.Fatalf("idle rollup should appear in prefix of subsequent turn, got %s", last)
	}
}

func TestMagicContextIdleRollupEnabledRunsInBackground(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	var rollupCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		mu.Lock()
		requests = append(requests, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(body, "剧情归档编辑") {
			rollupCalls.Add(1)
			payload, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{
					"content": "<chapter_card><title>旧梦归档</title><summary>前四楼的约定与出发。</summary><state>清晨，港口。</state><hooks>归还怀表。</hooks></chapter_card>",
				}}},
			})
			_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"delta": map[string]any{"content": "新一天的回应。"}}},
		})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "idle_bg.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	cfg, _ := st.GetSettings(ctx, true)
	cfg.ProviderType = "openai"
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"
	cfg.DefaultModel = "test-model"
	cfg.MagicContextEnabled = true
	cfg.IdleRollupEnabled = true
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	cfg.CacheTTLSeconds = 1
	saveSettingsWithContextWindow(t, st, cfg, 16384)

	cardID := seedFormalTestCard(t, st)
	sess, err := st.CreateSession(ctx, "sess_idle_bg", cardID, "后台空闲归档", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < 5; i++ {
		_, _ = st.AppendTurn(ctx, sess.ID, "user", "旧问题", "")
		_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "旧回答", "")
	}
	// Fresh activity must not trigger a rollup during the TTL window.
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "刚说完的新问题", "")
	eng := newLoopbackTestEngine(st)
	defer eng.Close()
	seedAuthorizedIdleRollupGrant(t, st, eng, sess.ID, "grant_idle_bg", 2, 20000)

	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn fresh: %v", err)
	}
	chapters, _ := st.ListSessionChapters(ctx, sess.ID)
	if len(chapters) != 0 {
		t.Fatalf("rollup must be deferred while cache TTL has not elapsed, got %+v", chapters)
	}
	if rollupCalls.Load() != 0 {
		t.Fatalf("expected 0 rollup calls during active TTL window, got %d", rollupCalls.Load())
	}

	// Waiting longer than CacheTTLSeconds lets the background idle worker
	// archive the oldest uncovered slice without any new user request.
	waitUntil(t, 4*time.Second, "background idle rollup commit", func() bool {
		chs, _ := st.ListSessionChapters(ctx, sess.ID)
		return len(chs) == 1
	})
	chapters, _ = st.ListSessionChapters(ctx, sess.ID)
	if len(chapters) != 1 || chapters[0].Title != "旧梦归档" || chapters[0].EndFloor != 4 {
		t.Fatalf("expected background idle rollup of first four floors, got %+v", chapters)
	}
	if rollupCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 background rollup call, got %d", rollupCalls.Load())
	}

	// Resuming the session must NOT issue any rollup LLM call on the request path,
	// and must include the already-archived chapter in the prompt prefix.
	rollupsBeforeResume := rollupCalls.Load()
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "很久以后的新问题", "")
	var events []StreamEvent
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) { events = append(events, ev) }); err != nil {
		t.Fatalf("RunTurn idle resume: %v", err)
	}
	if rollupCalls.Load() != rollupsBeforeResume {
		t.Fatalf("resumed RunTurn must not execute synchronous rollup, rollup calls went %d -> %d", rollupsBeforeResume, rollupCalls.Load())
	}
	for _, ev := range events {
		if ev.Type == "chapter_rollup" {
			t.Fatalf("resumed RunTurn should not emit synchronous chapter_rollup event, got %+v", ev)
		}
	}
	mu.Lock()
	resumedReq := requests[len(requests)-1]
	mu.Unlock()
	if !strings.Contains(resumedReq, "archived_story_chapters") || !strings.Contains(resumedReq, "旧梦归档") {
		t.Fatalf("background idle rollup should appear in prefix of first resumed turn, got %s", resumedReq)
	}

	// A follow-up active turn within CacheTTLSeconds must keep the prefix stable
	// and must not trigger any mid-window rollup.
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "紧接着追问一句", "")
	var followEvents []StreamEvent
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) { followEvents = append(followEvents, ev) }); err != nil {
		t.Fatalf("RunTurn follow-up: %v", err)
	}
	if rollupCalls.Load() != rollupsBeforeResume {
		t.Fatalf("active follow-up turn must not trigger rollup, rollup calls=%d", rollupCalls.Load())
	}
	for _, ev := range followEvents {
		if ev.Type == "tool_trace" && ev.ToolName == "context_prefix" {
			t.Fatalf("prefix fingerprint changed unexpectedly on active follow-up turn: %+v", ev)
		}
	}
}

func TestMagicContextIdleRollupCancelledOnInteractiveResume(t *testing.T) {
	rollupStarted := make(chan struct{}, 1)
	rollupCancelled := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(body, "剧情归档编辑") {
			select {
			case rollupStarted <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			select {
			case rollupCancelled <- struct{}{}:
			default:
			}
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"delta": map[string]any{"content": "立刻回复。"}}},
		})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "cancel.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	cfg, _ := st.GetSettings(ctx, true)
	cfg.ProviderType = "openai"
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"
	cfg.DefaultModel = "test-model"
	cfg.MagicContextEnabled = true
	cfg.IdleRollupEnabled = true
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	cfg.CacheTTLSeconds = 1
	saveSettingsWithContextWindow(t, st, cfg, 16384)

	cardID := seedFormalTestCard(t, st)
	sess, err := st.CreateSession(ctx, "sess_cancel", cardID, "取消归档", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < 5; i++ {
		_, _ = st.AppendTurn(ctx, sess.ID, "user", "旧问题", "")
		_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "旧回答", "")
	}
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "首轮问题", "")
	eng := newLoopbackTestEngine(st)
	defer eng.Close()
	seedAuthorizedIdleRollupGrant(t, st, eng, sess.ID, "grant_cancel", 2, 20000)
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn initial: %v", err)
	}

	// Wait for background idle rollup to enter GenerateRaw.
	select {
	case <-rollupStarted:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for background rollup to start")
	}

	// Start an interactive turn immediately; it must cancel the background rollup
	// and stream the first token without blocking.
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "打断归档的新消息", "")
	start := time.Now()
	var firstDelta time.Time
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "delta" && firstDelta.IsZero() {
			firstDelta = time.Now()
		}
	}); err != nil {
		t.Fatalf("RunTurn resume: %v", err)
	}
	if firstDelta.IsZero() {
		t.Fatal("expected delta event on resumed turn")
	}
	if ttft := firstDelta.Sub(start); ttft > 250*time.Millisecond {
		t.Fatalf("interactive TTFT stalled behind cancelled background rollup: %v", ttft)
	}
	select {
	case <-rollupCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected in-flight background rollup context to be cancelled on interactive resume")
	}
	chapters, _ := st.ListSessionChapters(ctx, sess.ID)
	if len(chapters) != 0 {
		t.Fatalf("cancelled background rollup must not commit a chapter, got %+v", chapters)
	}
}

type blockingPiRuntime struct {
	runMu           sync.Mutex
	rollupStarted   chan struct{}
	rollupCancelled chan struct{}
	bgCancelBefore  atomic.Bool
	rollupActive    atomic.Bool
}

func (f *blockingPiRuntime) GetStatus(context.Context) pirpc.Status {
	return pirpc.Status{Available: true}
}
func (f *blockingPiRuntime) ListModels(context.Context) ([]pirpc.ModelInfo, string, error) {
	return nil, "", nil
}
func (f *blockingPiRuntime) SelectModel(context.Context, string) (string, error) { return "", nil }
func (f *blockingPiRuntime) CaptureResourceApproval() (*pirpc.ResourceApproval, error) {
	return nil, nil
}
func (f *blockingPiRuntime) CaptureResourceApprovalForScope(pirpc.ResourceScope) (*pirpc.ResourceApproval, error) {
	return nil, nil
}
func (f *blockingPiRuntime) Abort(context.Context) error { return nil }
func (f *blockingPiRuntime) Close()                      {}
func (f *blockingPiRuntime) SupportsSingleBatch() bool   { return true }

func (f *blockingPiRuntime) RunTurn(ctx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
	isRollup := strings.Contains(req.SystemPrompt, "剧情归档编辑")
	if !isRollup {
		// Record whether the background rollup was already cancelled or releasing
		// before we contend on runMu.
		if !f.rollupActive.Load() {
			f.bgCancelBefore.Store(true)
		}
	}
	f.runMu.Lock()
	defer f.runMu.Unlock()

	if isRollup {
		if req.Callbacks.ReserveBatch != nil {
			if err := req.Callbacks.ReserveBatch(); err != nil {
				return pirpc.TurnResult{}, err
			}
		}
		f.rollupActive.Store(true)
		defer f.rollupActive.Store(false)
		select {
		case f.rollupStarted <- struct{}{}:
		default:
		}
		<-ctx.Done()
		select {
		case f.rollupCancelled <- struct{}{}:
		default:
		}
		return pirpc.TurnResult{}, ctx.Err()
	}
	if req.Callbacks.OnTextDelta != nil {
		req.Callbacks.OnTextDelta("Pi 交互回复。")
	}
	return pirpc.TurnResult{FinalText: "Pi 交互回复。"}, nil
}

func TestMagicContextIdleRollupPiRPCCancelsOtherSessionBeforeRunTurn(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "pirpc_cancel.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	cfg, _ := st.GetSettings(ctx, true)
	cfg.RuntimeMode = "pi_rpc"
	cfg.DefaultModel = "pi-test-model"
	cfg.MagicContextEnabled = true
	cfg.IdleRollupEnabled = true
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	cfg.CacheTTLSeconds = 1
	saveSettingsWithContextWindow(t, st, cfg, 16384)

	cardID := seedFormalTestCard(t, st)
	sessA, err := st.CreateSession(ctx, "sess_a", cardID, "会话A", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession A: %v", err)
	}
	sessB, err := st.CreateSession(ctx, "sess_b", cardID, "会话B", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession B: %v", err)
	}
	for i := 0; i < 5; i++ {
		_, _ = st.AppendTurn(ctx, sessA.ID, "user", "旧问题", "")
		_, _ = st.AppendTurn(ctx, sessA.ID, "assistant", "旧回答", "")
	}
	_, _ = st.AppendTurn(ctx, sessA.ID, "user", "会话A首轮", "")

	fake := &blockingPiRuntime{
		rollupStarted:   make(chan struct{}, 1),
		rollupCancelled: make(chan struct{}, 1),
	}
	eng := newLoopbackTestEngine(st)
	eng.SetRuntime(fake)
	defer eng.Close()
	seedAuthorizedIdleRollupGrant(t, st, eng, sessA.ID, "grant_pirpc_a", 2, 20000)

	if err := eng.RunTurn(ctx, sessA.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn A: %v", err)
	}

	// Wait until session A's background idle rollup is holding fake.runMu.
	select {
	case <-fake.rollupStarted:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for Pi RPC background rollup to start on session A")
	}

	// Start an interactive turn on session B. Because Pi RPC mode is active,
	// session A's background rollup must be cancelled immediately so session B
	// acquires runMu without waiting.
	_, _ = st.AppendTurn(ctx, sessB.ID, "user", "会话B交互消息", "")
	start := time.Now()
	if err := eng.RunTurn(ctx, sessB.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn B: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("interactive Pi RPC turn on session B stalled: %v", elapsed)
	}
	select {
	case <-fake.rollupCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected session A background rollup to be cancelled when session B started in Pi RPC mode")
	}
	chaptersA, _ := st.ListSessionChapters(ctx, sessA.ID)
	if len(chaptersA) != 0 {
		t.Fatalf("cancelled Pi RPC background rollup must not commit a chapter, got %+v", chaptersA)
	}
}

func TestMagicContextIdleRollupConflictIsBenignSkip(t *testing.T) {
	rollupStarted := make(chan struct{}, 1)
	releaseRollup := make(chan struct{})
	rollupDone := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(body, "剧情归档编辑") {
			select {
			case rollupStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseRollup:
			case <-r.Context().Done():
				return
			}
			payload, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{
					"content": "<chapter_card><title>过期归档</title><summary>基于旧文本生成的摘要。</summary><state>旧状态</state><hooks>旧伏笔</hooks><memories><item category=\"promise\">不应写入的过期记忆</item></memories></chapter_card>",
				}}},
			})
			_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
			select {
			case rollupDone <- struct{}{}:
			default:
			}
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"delta": map[string]any{"content": "正常回复。"}}},
		})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "conflict.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	cfg, _ := st.GetSettings(ctx, true)
	cfg.ProviderType = "openai"
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"
	cfg.DefaultModel = "test-model"
	cfg.MagicContextEnabled = true
	cfg.IdleRollupEnabled = true
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	cfg.CacheTTLSeconds = 1
	saveSettingsWithContextWindow(t, st, cfg, 16384)

	cardID := seedFormalTestCard(t, st)
	sess, err := st.CreateSession(ctx, "sess_conflict", cardID, "冲突测试", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	var firstTurnID int64
	for i := 0; i < 5; i++ {
		ut, _ := st.AppendTurn(ctx, sess.ID, "user", "旧问题", "")
		if firstTurnID == 0 {
			firstTurnID = ut.ID
		}
		_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "旧回答", "")
	}
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "首轮问题", "")

	eng := newLoopbackTestEngine(st)
	defer eng.Close()
	seedAuthorizedIdleRollupGrant(t, st, eng, sess.ID, "grant_conflict", 2, 20000)
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	// Wait for background rollup to snapshot and enter GenerateRaw.
	select {
	case <-rollupStarted:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for background rollup to start")
	}

	// Mutate floor 1 while background rollup is in flight so CommitChapterRollup
	// detects the snapshot mismatch and fails closed with ErrChapterRollupConflict.
	if _, err := st.UpdateTurnContent(ctx, firstTurnID, "用户改写了第 1 楼的内容"); err != nil {
		t.Fatalf("UpdateTurnContent: %v", err)
	}
	close(releaseRollup)

	select {
	case <-rollupDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for background rollup response")
	}
	// Close waits for the background goroutine to finish CommitChapterRollup cleanly.
	eng.Close()

	chapters, err := st.ListSessionChapters(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListSessionChapters: %v", err)
	}
	if len(chapters) != 0 {
		t.Fatalf("conflicting background rollup must not commit stale chapter, got %+v", chapters)
	}
}

func TestMagicContextIdleRollupDefaultOff(t *testing.T) {
	var rollupCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(body, "剧情归档编辑") {
			rollupCalls.Add(1)
			payload, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{
					"content": "<chapter_card><title>手动归档</title><summary>手动触发的章节摘要。</summary><state>港口</state><hooks>无</hooks></chapter_card>",
				}}},
			})
			_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"delta": map[string]any{"content": "普通回复。"}}},
		})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "default_off.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	cfg, err := st.GetSettings(ctx, true)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if cfg.IdleRollupEnabled {
		t.Fatalf("expected IdleRollupEnabled default to be false, got true")
	}
	cfg.ProviderType = "openai"
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"
	cfg.DefaultModel = "test-model"
	cfg.MagicContextEnabled = true
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	cfg.CacheTTLSeconds = 1
	// Leave cfg.IdleRollupEnabled at its default false.
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	cardID := seedFormalTestCard(t, st)
	sess, err := st.CreateSession(ctx, "sess_default_off", cardID, "默认关闭测试", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < 6; i++ {
		_, _ = st.AppendTurn(ctx, sess.ID, "user", "旧问题", "")
		_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "旧回答", "")
	}
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "新问题", "")

	eng := newLoopbackTestEngine(st)
	defer eng.Close()
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	// Wait well past CacheTTLSeconds; with IdleRollupEnabled=false, no background
	// rollup should be scheduled or executed.
	time.Sleep(1400 * time.Millisecond)
	if rollupCalls.Load() != 0 {
		t.Fatalf("expected 0 background rollup calls when IdleRollupEnabled=false, got %d", rollupCalls.Load())
	}
	chapters, _ := st.ListSessionChapters(ctx, sess.ID)
	if len(chapters) != 0 {
		t.Fatalf("expected 0 chapters when IdleRollupEnabled=false, got %+v", chapters)
	}

	// Even if a timer were manually armed, runBackground must re-check IdleRollupEnabled
	// and never issue a model request while OFF.
	eng.scheduleIdleRollup(sess.ID, 20*time.Millisecond)
	time.Sleep(150 * time.Millisecond)
	if rollupCalls.Load() != 0 {
		t.Fatalf("expected 0 rollup calls even after armed timer expires with IdleRollupEnabled=false, got %d", rollupCalls.Load())
	}

	// Manual rollup must remain unchanged and succeed while IdleRollupEnabled=false.
	ch, err := eng.RollupSessionChapter(ctx, sess.ID, true)
	if err != nil || ch == nil {
		t.Fatalf("manual RollupSessionChapter should still work when IdleRollupEnabled=false: ch=%+v err=%v", ch, err)
	}
	if rollupCalls.Load() != 1 {
		t.Fatalf("expected 1 manual rollup call, got %d", rollupCalls.Load())
	}
}

func TestMagicContextIdleRollupEnforcesQuotaAndRecordsUsageLedger(t *testing.T) {
	var rollupCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(body, "剧情归档编辑") {
			rollupCalls.Add(1)
			chunk, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{
					"content": "<chapter_card><title>配额归档</title><summary>按配额归档并记账的剧情。</summary><state>夜色港口</state><hooks>怀表</hooks></chapter_card>",
				}}},
			})
			usageFrame, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{},
				"usage": map[string]any{
					"prompt_tokens":     120,
					"completion_tokens": 45,
					"cost_usd":          0.0012,
				},
			})
			_, _ = w.Write([]byte("data: " + string(chunk) + "\n\ndata: " + string(usageFrame) + "\n\ndata: [DONE]\n\n"))
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"delta": map[string]any{"content": "交互回复。"}}},
		})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "quota_ledger.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	cfg, _ := st.GetSettings(ctx, true)
	cfg.ProviderType = "openai"
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"
	cfg.DefaultModel = "test-model"
	cfg.MagicContextEnabled = true
	cfg.IdleRollupEnabled = true
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	cfg.CacheTTLSeconds = 1
	// Seed budget scope first, then set ContextWindow within the same scope.
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings scope: %v", err)
	}
	cfg.ContextWindow = 16384
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings window: %v", err)
	}

	// Non-scratch formal session so both usage ledger and catchup quota apply.
	cardID := seedFormalTestCard(t, st)
	sess, err := st.CreateSession(ctx, "sess_quota", cardID, "配额与账本测试", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < 8; i++ {
		_, _ = st.AppendTurn(ctx, sess.ID, "user", "历史对话问题", "")
		_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "历史对话回答", "")
	}

	eng := newLoopbackTestEngine(st)
	defer eng.Close()

	_, _, scope := eng.CatchupScope(ctx, sess.ID)
	if scope == "" {
		t.Fatal("expected non-empty CatchupScope for formal session with ContextWindow")
	}
	grant := store.CatchupGrant{
		ID:          "grant_idle_1",
		SessionID:   sess.ID,
		Scope:       scope,
		Epoch:       1,
		ExpiresAt:   time.Now().Add(10 * time.Minute).UnixMilli(),
		Calls:       1,
		TotalInput:  20000,
		BatchInput:  8192,
		BatchOutput: 512,
	}
	if err := st.PutCatchupGrant(ctx, grant); err != nil {
		t.Fatalf("PutCatchupGrant: %v", err)
	}

	_, _ = st.AppendTurn(ctx, sess.ID, "user", "触发第一轮空闲归档", "")
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}

	waitUntil(t, 4*time.Second, "first background idle rollup under quota", func() bool {
		chs, _ := st.ListSessionChapters(ctx, sess.ID)
		return len(chs) == 1
	})

	// Verify usage ledger recorded the background rollup attempt with tokens and cost.
	attempts, err := st.ListUsage(ctx, sess.ID, 20)
	if err != nil {
		t.Fatalf("ListUsage: %v", err)
	}
	var rollupAttempt *store.UsageAttempt
	for i := range attempts {
		if attempts[i].Purpose == "rollup" {
			rollupAttempt = &attempts[i]
			break
		}
	}
	if rollupAttempt == nil {
		t.Fatalf("expected rollup usage ledger entry, got %+v", attempts)
	}
	if rollupAttempt.Status != "success" {
		t.Fatalf("expected rollup usage status=success, got %+v", *rollupAttempt)
	}
	if rollupAttempt.Input == nil || *rollupAttempt.Input != 120 || rollupAttempt.Output == nil || *rollupAttempt.Output != 45 {
		t.Fatalf("expected rollup usage tokens input=120 output=45, got %+v", *rollupAttempt)
	}
	if rollupAttempt.CostUSD == nil || *rollupAttempt.CostUSD != 0.0012 {
		t.Fatalf("expected rollup usage costUsd=0.0012, got %+v", *rollupAttempt)
	}
	if !strings.HasPrefix(rollupAttempt.RunID, "idle_") {
		t.Fatalf("expected rollup usage runId to start with idle_, got %q", rollupAttempt.RunID)
	}

	// Verify the grant quota was consumed (0 calls remaining).
	remCalls, _, err := st.CatchupBalance(ctx, grant)
	if err != nil {
		t.Fatalf("CatchupBalance: %v", err)
	}
	if remCalls != 0 {
		t.Fatalf("expected 0 remaining calls in grant after 1 idle rollup, got %d", remCalls)
	}

	// Run a second turn; there are still enough unarchived turns for a 2nd chapter,
	// but the grant quota is exhausted so background idle rollup must NOT fire.
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "配额用尽后的新消息", "")
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}
	time.Sleep(1400 * time.Millisecond)
	if rollupCalls.Load() != 1 {
		t.Fatalf("exhausted rollup quota must block subsequent background rollups, got %d rollup calls", rollupCalls.Load())
	}
	chapters, _ := st.ListSessionChapters(ctx, sess.ID)
	if len(chapters) != 1 {
		t.Fatalf("expected still 1 chapter after quota exhausted, got %+v", chapters)
	}
}

func TestMagicContextIdleRollupRequiresValidGrant(t *testing.T) {
	newEnv := func(t *testing.T, name string) (*store.Store, *Engine, string, string, *atomic.Int32, func()) {
		t.Helper()
		var bgRollupRequests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			body := string(raw)
			w.Header().Set("Content-Type", "text/event-stream")
			if strings.Contains(body, "剧情归档编辑") {
				bgRollupRequests.Add(1)
				payload, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{{"delta": map[string]any{
						"content": "<chapter_card><title>非法归档</title><summary>不应在无有效授权时生成。</summary><state>港口</state><hooks>无</hooks></chapter_card>",
					}}},
				})
				_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
				return
			}
			payload, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{"content": "交互回复。"}}},
			})
			_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
		}))
		st, err := store.Open(filepath.Join(t.TempDir(), name+".db"))
		if err != nil {
			srv.Close()
			t.Fatalf("store.Open: %v", err)
		}
		ctx := context.Background()
		cfg, _ := st.GetSettings(ctx, true)
		cfg.ProviderType = "openai"
		cfg.BaseURL = srv.URL
		cfg.APIKey = "sk-test"
		cfg.DefaultModel = "test-model"
		cfg.MagicContextEnabled = true
		cfg.IdleRollupEnabled = true
		cfg.HotWindowTurns = 4
		cfg.RollupChunkTurns = 4
		cfg.CacheTTLSeconds = 1
		saveSettingsWithContextWindow(t, st, cfg, 16384)

		cardID := seedFormalTestCard(t, st)
		sess, err := st.CreateSession(ctx, "sess_"+name, cardID, "授权校验-"+name, "", `{}`)
		if err != nil {
			st.Close()
			srv.Close()
			t.Fatalf("CreateSession: %v", err)
		}
		for i := 0; i < 6; i++ {
			_, _ = st.AppendTurn(ctx, sess.ID, "user", "旧问题", "")
			_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "旧回答", "")
		}
		eng := newLoopbackTestEngine(st)
		cleanup := func() {
			eng.Close()
			st.Close()
			srv.Close()
		}
		return st, eng, cardID, sess.ID, &bgRollupRequests, cleanup
	}

	assertZeroBackground := func(t *testing.T, st *store.Store, sid string, bgReqs *atomic.Int32, wantRollupUsage int) {
		t.Helper()
		ctx := context.Background()
		if got := bgReqs.Load(); got != 0 {
			t.Fatalf("expected 0 background upstream requests, got %d", got)
		}
		chs, err := st.ListSessionChapters(ctx, sid)
		if err != nil {
			t.Fatalf("ListSessionChapters: %v", err)
		}
		if len(chs) != 0 {
			t.Fatalf("expected 0 chapters, got %d (%+v)", len(chs), chs)
		}
		attempts, err := st.ListUsage(ctx, sid, 50)
		if err != nil {
			t.Fatalf("ListUsage: %v", err)
		}
		rollupUsage := 0
		for _, a := range attempts {
			if a.Purpose == "rollup" {
				rollupUsage++
			}
		}
		if rollupUsage != wantRollupUsage {
			t.Fatalf("expected %d rollup usage_attempts, got %d (%+v)", wantRollupUsage, rollupUsage, attempts)
		}
		t.Logf("observed background_requests=%d chapters=%d new_rollup_usage=%d", bgReqs.Load(), len(chs), rollupUsage-wantRollupUsage)
	}

	t.Run("no_grant", func(t *testing.T) {
		st, eng, _, sid, bgReqs, cleanup := newEnv(t, "no_grant")
		defer cleanup()
		ctx := context.Background()
		_, _ = st.AppendTurn(ctx, sid, "user", "无授权触发空闲", "")
		if err := eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		time.Sleep(1300 * time.Millisecond)
		assertZeroBackground(t, st, sid, bgReqs, 0)
	})

	t.Run("revoked_grant", func(t *testing.T) {
		st, eng, _, sid, bgReqs, cleanup := newEnv(t, "revoked_grant")
		defer cleanup()
		ctx := context.Background()
		grant := seedAuthorizedIdleRollupGrant(t, st, eng, sid, "grant_revoked", 2, 20000)
		if err := st.RevokeCatchupGrant(ctx, sid, grant.ID); err != nil {
			t.Fatalf("RevokeCatchupGrant: %v", err)
		}
		_, _ = st.AppendTurn(ctx, sid, "user", "已撤权触发空闲", "")
		if err := eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		time.Sleep(1300 * time.Millisecond)
		assertZeroBackground(t, st, sid, bgReqs, 0)
	})

	t.Run("expired_grant", func(t *testing.T) {
		st, eng, _, sid, bgReqs, cleanup := newEnv(t, "expired_grant")
		defer cleanup()
		ctx := context.Background()
		_, _, scope := eng.CatchupScope(ctx, sid)
		expired := store.CatchupGrant{
			ID:          "grant_expired",
			SessionID:   sid,
			Scope:       scope,
			Epoch:       1,
			ExpiresAt:   time.Now().Add(150 * time.Millisecond).UnixMilli(),
			Calls:       2,
			TotalInput:  20000,
			BatchInput:  8192,
			BatchOutput: 512,
		}
		if err := st.PutCatchupGrant(ctx, expired); err != nil {
			t.Fatalf("PutCatchupGrant: %v", err)
		}
		_, _ = st.AppendTurn(ctx, sid, "user", "过期授权触发空闲", "")
		if err := eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		time.Sleep(1300 * time.Millisecond)
		assertZeroBackground(t, st, sid, bgReqs, 0)
	})

	t.Run("scope_mismatch_model", func(t *testing.T) {
		st, eng, _, sid, bgReqs, cleanup := newEnv(t, "scope_model")
		defer cleanup()
		ctx := context.Background()
		// Insert an active (non-revoked) grant whose scope does not match the
		// session's current model/budget scope, plus verify switching models.
		mismatched := store.CatchupGrant{
			ID:          "grant_other_model_scope",
			SessionID:   sid,
			Scope:       "mismatched-model-scope-fingerprint",
			Epoch:       1,
			ExpiresAt:   time.Now().Add(10 * time.Minute).UnixMilli(),
			Calls:       2,
			TotalInput:  20000,
			BatchInput:  8192,
			BatchOutput: 512,
		}
		if err := st.PutCatchupGrant(ctx, mismatched); err != nil {
			t.Fatalf("PutCatchupGrant mismatched: %v", err)
		}
		_, _ = st.AppendTurn(ctx, sid, "user", "范围不匹配触发空闲", "")
		if err := eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		time.Sleep(1300 * time.Millisecond)
		assertZeroBackground(t, st, sid, bgReqs, 0)
		remCalls, remInput, err := st.CatchupBalance(ctx, mismatched)
		if err != nil || remCalls != 2 || remInput != 20000 {
			t.Fatalf("scope mismatch must not consume grant quota: remCalls=%d remInput=%d err=%v", remCalls, remInput, err)
		}
	})

	t.Run("scope_mismatch_session", func(t *testing.T) {
		st, eng, cardID, sid, bgReqs, cleanup := newEnv(t, "scope_sess")
		defer cleanup()
		ctx := context.Background()
		other, err := st.CreateSession(ctx, "sess_other_owner", cardID, "其他会话", "", `{}`)
		if err != nil {
			t.Fatalf("CreateSession other: %v", err)
		}
		otherGrant := seedAuthorizedIdleRollupGrant(t, st, eng, other.ID, "grant_other_sess", 2, 20000)
		_, _ = st.AppendTurn(ctx, sid, "user", "无本会话授权触发空闲", "")
		if err := eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		time.Sleep(1300 * time.Millisecond)
		assertZeroBackground(t, st, sid, bgReqs, 0)
		remCalls, remInput, err := st.CatchupBalance(ctx, otherGrant)
		if err != nil || remCalls != 2 || remInput != 20000 {
			t.Fatalf("other session grant must remain untouched: remCalls=%d remInput=%d err=%v", remCalls, remInput, err)
		}
	})

	t.Run("quota_exhausted_calls", func(t *testing.T) {
		st, eng, _, sid, bgReqs, cleanup := newEnv(t, "exhausted_calls")
		defer cleanup()
		ctx := context.Background()
		_, proto, scope := eng.CatchupScope(ctx, sid)
		grant := seedAuthorizedIdleRollupGrant(t, st, eng, sid, "grant_calls_1", 1, 20000)
		// Pre-consume the sole call and settle its usage attempt as success.
		charge := store.CatchupCharge{
			GrantID:     grant.ID,
			SessionID:   sid,
			Scope:       scope,
			OperationID: "op_pre",
			BatchNo:     1,
			Protocol:    proto,
			RunID:       "idle_pre",
			Epoch:       grant.Epoch,
			Tier:        1,
			Input:       100,
			Output:      grant.BatchOutput,
		}
		if err := st.ReserveCatchup(ctx, charge); err != nil {
			t.Fatalf("ReserveCatchup: %v", err)
		}
		if err := st.RecordUsage(ctx, sid, store.UsageAttempt{
			RunID:    charge.RunID,
			Attempt:  1,
			Purpose:  "rollup",
			Protocol: proto,
			Status:   "success",
		}); err != nil {
			t.Fatalf("RecordUsage: %v", err)
		}
		_, _ = st.AppendTurn(ctx, sid, "user", "调用次数耗尽触发空闲", "")
		if err := eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		time.Sleep(1300 * time.Millisecond)
		assertZeroBackground(t, st, sid, bgReqs, 1)
		remCalls, remInput, err := st.CatchupBalance(ctx, grant)
		if err != nil || remCalls != 0 || remInput != 19900 {
			t.Fatalf("exhausted grant must not be charged again: remCalls=%d remInput=%d err=%v", remCalls, remInput, err)
		}
	})

	t.Run("quota_exhausted_input", func(t *testing.T) {
		st, eng, _, sid, bgReqs, cleanup := newEnv(t, "exhausted_input")
		defer cleanup()
		ctx := context.Background()
		_, _, scope := eng.CatchupScope(ctx, sid)
		grant := store.CatchupGrant{
			ID:          "grant_tiny_input",
			SessionID:   sid,
			Scope:       scope,
			Epoch:       1,
			ExpiresAt:   time.Now().Add(10 * time.Minute).UnixMilli(),
			Calls:       2,
			TotalInput:  10,
			BatchInput:  10,
			BatchOutput: 512,
		}
		if err := st.PutCatchupGrant(ctx, grant); err != nil {
			t.Fatalf("PutCatchupGrant: %v", err)
		}
		_, _ = st.AppendTurn(ctx, sid, "user", "输入额度不足触发空闲", "")
		if err := eng.RunTurn(ctx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		time.Sleep(1300 * time.Millisecond)
		assertZeroBackground(t, st, sid, bgReqs, 0)
		remCalls, remInput, err := st.CatchupBalance(ctx, grant)
		if err != nil || remCalls != 2 || remInput != 10 {
			t.Fatalf("insufficient input grant must not be charged: remCalls=%d remInput=%d err=%v", remCalls, remInput, err)
		}
	})

	t.Run("revoked_while_queued", func(t *testing.T) {
		sessAStarted := make(chan struct{}, 1)
		releaseA := make(chan struct{})
		var sessAReqs atomic.Int32
		var sessBReqs atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			body := string(raw)
			w.Header().Set("Content-Type", "text/event-stream")
			if strings.Contains(body, "剧情归档编辑") {
				if strings.Contains(body, "会话A专属标记") {
					sessAReqs.Add(1)
					select {
					case sessAStarted <- struct{}{}:
					default:
					}
					select {
					case <-releaseA:
					case <-r.Context().Done():
						return
					}
				} else {
					sessBReqs.Add(1)
				}
				payload, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{{"delta": map[string]any{
						"content": "<chapter_card><title>排队归档</title><summary>排队测试摘要。</summary><state>港口</state><hooks>无</hooks></chapter_card>",
					}}},
				})
				_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
				return
			}
			payload, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{"content": "普通回复。"}}},
			})
			_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
		}))
		defer srv.Close()

		st, err := store.Open(filepath.Join(t.TempDir(), "queued_revoke.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer st.Close()
		ctx := context.Background()
		cfg, _ := st.GetSettings(ctx, true)
		cfg.ProviderType = "openai"
		cfg.BaseURL = srv.URL
		cfg.APIKey = "sk-test"
		cfg.DefaultModel = "test-model"
		cfg.MagicContextEnabled = true
		cfg.IdleRollupEnabled = true
		cfg.HotWindowTurns = 4
		cfg.RollupChunkTurns = 4
		cfg.CacheTTLSeconds = 1
		saveSettingsWithContextWindow(t, st, cfg, 16384)

		cardID := seedFormalTestCard(t, st)
		sessA, err := st.CreateSession(ctx, "sess_queue_a", cardID, "排队A", "", `{}`)
		if err != nil {
			t.Fatalf("CreateSession A: %v", err)
		}
		sessB, err := st.CreateSession(ctx, "sess_queue_b", cardID, "排队B", "", `{}`)
		if err != nil {
			t.Fatalf("CreateSession B: %v", err)
		}
		for i := 0; i < 6; i++ {
			_, _ = st.AppendTurn(ctx, sessA.ID, "user", "会话A专属标记-问题", "")
			_, _ = st.AppendTurn(ctx, sessA.ID, "assistant", "会话A专属标记-回答", "")
			_, _ = st.AppendTurn(ctx, sessB.ID, "user", "会话B专属标记-问题", "")
			_, _ = st.AppendTurn(ctx, sessB.ID, "assistant", "会话B专属标记-回答", "")
		}

		eng := newLoopbackTestEngine(st)
		eng.setIdleRollupConcurrency(1)
		defer eng.Close()
		seedAuthorizedIdleRollupGrant(t, st, eng, sessA.ID, "grant_queue_a", 1, 20000)
		grantB := seedAuthorizedIdleRollupGrant(t, st, eng, sessB.ID, "grant_queue_b", 1, 20000)

		// Wait past CacheTTLSeconds so both sessions are eligible immediately.
		time.Sleep(1050 * time.Millisecond)
		eng.scheduleIdleRollup(sessA.ID, 5*time.Millisecond)
		select {
		case <-sessAStarted:
		case <-time.After(4 * time.Second):
			t.Fatal("timed out waiting for session A to occupy the single background slot")
		}

		// Queue session B while session A holds the single concurrency slot, then
		// wait until session B is registered inFlight (blocked on directBgSem).
		eng.scheduleIdleRollup(sessB.ID, 5*time.Millisecond)
		waitUntil(t, 2*time.Second, "session B queued in background worker", func() bool {
			eng.idleRollup.mu.Lock()
			defer eng.idleRollup.mu.Unlock()
			_, queued := eng.idleRollup.inFlight[sessB.ID]
			return queued
		})

		// Revoke session B's grant while it is queued on directBgSem, then release A.
		if err := st.RevokeCatchupGrant(ctx, sessB.ID, grantB.ID); err != nil {
			t.Fatalf("RevokeCatchupGrant B: %v", err)
		}
		close(releaseA)

		waitUntil(t, 4*time.Second, "session A commit and session B exit", func() bool {
			chsA, _ := st.ListSessionChapters(ctx, sessA.ID)
			eng.idleRollup.mu.Lock()
			_, bRunning := eng.idleRollup.inFlight[sessB.ID]
			eng.idleRollup.mu.Unlock()
			return len(chsA) == 1 && !bRunning
		})

		if sessAReqs.Load() != 1 {
			t.Fatalf("expected 1 background request for session A, got %d", sessAReqs.Load())
		}
		assertZeroBackground(t, st, sessB.ID, &sessBReqs, 0)
	})
}

func TestMagicContextIdleRollupGlobalDirectConcurrencyCap(t *testing.T) {
	const (
		maxConcurrency = 2
		numSessions    = 6
	)
	var inFlight atomic.Int32
	var maxObserved atomic.Int32
	var totalRollups atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(body, "剧情归档编辑") {
			cur := inFlight.Add(1)
			for {
				prev := maxObserved.Load()
				if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
					break
				}
			}
			select {
			case <-time.After(150 * time.Millisecond):
			case <-r.Context().Done():
				inFlight.Add(-1)
				return
			}
			inFlight.Add(-1)
			totalRollups.Add(1)
			payload, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{
					"content": "<chapter_card><title>并发受限归档</title><summary>全局并发上限下的归档。</summary><state>港口</state><hooks>无</hooks></chapter_card>",
				}}},
			})
			_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"delta": map[string]any{"content": "普通回复。"}}},
		})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "concurrency_cap.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	cfg, _ := st.GetSettings(ctx, true)
	cfg.ProviderType = "openai"
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"
	cfg.DefaultModel = "test-model"
	cfg.MagicContextEnabled = true
	cfg.IdleRollupEnabled = true
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	cfg.CacheTTLSeconds = 1
	saveSettingsWithContextWindow(t, st, cfg, 16384)

	eng := newLoopbackTestEngine(st)
	eng.setIdleRollupConcurrency(maxConcurrency)
	defer eng.Close()

	cardID := seedFormalTestCard(t, st)
	sessionIDs := make([]string, numSessions)
	for i := 0; i < numSessions; i++ {
		sid := "sess_conc_" + string(rune('a'+i))
		sessionIDs[i] = sid
		if _, err := st.CreateSession(ctx, sid, cardID, "并发会话", "", `{}`); err != nil {
			t.Fatalf("CreateSession %s: %v", sid, err)
		}
		for j := 0; j < 5; j++ {
			_, _ = st.AppendTurn(ctx, sid, "user", "旧问题", "")
			_, _ = st.AppendTurn(ctx, sid, "assistant", "旧回答", "")
		}
		seedAuthorizedIdleRollupGrant(t, st, eng, sid, "grant_"+sid, 1, 20000)
	}

	// Wait past CacheTTLSeconds so all sessions are simultaneously eligible,
	// then arm all idle timers to fire at once.
	time.Sleep(1050 * time.Millisecond)
	for _, sid := range sessionIDs {
		eng.scheduleIdleRollup(sid, 10*time.Millisecond)
	}

	waitUntil(t, 6*time.Second, "all 6 sessions to finish bounded idle rollup", func() bool {
		return totalRollups.Load() == numSessions
	})
	for _, sid := range sessionIDs {
		chs, err := st.ListSessionChapters(ctx, sid)
		if err != nil {
			t.Fatalf("ListSessionChapters %s: %v", sid, err)
		}
		if len(chs) != 1 {
			t.Fatalf("expected 1 chapter for %s, got %d", sid, len(chs))
		}
	}
	if peak := maxObserved.Load(); peak > maxConcurrency {
		t.Fatalf("direct-LLM idle rollup exceeded global concurrency cap %d: peak=%d", maxConcurrency, peak)
	}
	if peak := maxObserved.Load(); peak < maxConcurrency {
		t.Fatalf("expected concurrency to reach cap %d across %d simultaneous sessions, got peak=%d", maxConcurrency, numSessions, peak)
	}
}

func BenchmarkMagicContextIdleResumeTTFT(b *testing.B) {
	const summaryDelay = 300 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(body, "剧情归档编辑") {
			select {
			case <-time.After(summaryDelay):
			case <-r.Context().Done():
				return
			}
			payload, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]any{
					"content": "<chapter_card><title>旧梦归档</title><summary>前四楼的约定与出发。</summary><state>清晨，港口。</state><hooks>归还怀表。</hooks></chapter_card>",
				}}},
			})
			_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"delta": map[string]any{"content": "新一天的回应。"}}},
		})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	var totalTTFT time.Duration
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		st, err := store.Open(filepath.Join(b.TempDir(), "bench.db"))
		if err != nil {
			b.Fatalf("store.Open: %v", err)
		}
		ctx := context.Background()
		cfg, _ := st.GetSettings(ctx, true)
		cfg.ProviderType = "openai"
		cfg.BaseURL = srv.URL
		cfg.APIKey = "sk-test"
		cfg.DefaultModel = "test-model"
		cfg.MagicContextEnabled = true
		cfg.IdleRollupEnabled = true
		cfg.HotWindowTurns = 4
		cfg.RollupChunkTurns = 4
		cfg.CacheTTLSeconds = 1
		saveSettingsWithContextWindow(b, st, cfg, 16384)

		cardID := seedFormalTestCard(b, st)
		sess, err := st.CreateSession(ctx, "sess_bench", cardID, "基准测试", "", `{}`)
		if err != nil {
			st.Close()
			b.Fatalf("CreateSession: %v", err)
		}
		for j := 0; j < 5; j++ {
			_, _ = st.AppendTurn(ctx, sess.ID, "user", "旧问题", "")
			_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "旧回答", "")
		}
		_, _ = st.AppendTurn(ctx, sess.ID, "user", "刚说完的新问题", "")
		eng := newLoopbackTestEngine(st)
		seedAuthorizedIdleRollupGrant(b, st, eng, sess.ID, "grant_bench", 2, 20000)
		if err := eng.RunTurnWithThinking(ctx, sess.ID, "", false, nil, func(StreamEvent) {}); err != nil {
			eng.Close()
			st.Close()
			b.Fatalf("RunTurn fresh: %v", err)
		}
		// Wait past CacheTTLSeconds + simulated summarization delay so the background
		// idle worker completes archiving before the user resumes.
		time.Sleep(1500 * time.Millisecond)
		_, _ = st.AppendTurn(ctx, sess.ID, "user", "很久以后的新问题", "")

		var firstDelta time.Time
		start := time.Now()
		b.StartTimer()
		err = eng.RunTurnWithThinking(ctx, sess.ID, "", false, nil, func(ev StreamEvent) {
			if ev.Type == "delta" && firstDelta.IsZero() {
				firstDelta = time.Now()
			}
		})
		b.StopTimer()
		eng.Close()
		if err != nil {
			st.Close()
			b.Fatalf("RunTurn idle: %v", err)
		}
		if firstDelta.IsZero() {
			st.Close()
			b.Fatalf("expected delta event")
		}
		totalTTFT += firstDelta.Sub(start)
		st.Close()
	}
	b.ReportMetric(float64(totalTTFT.Microseconds())/float64(b.N)/1000.0, "ttft-ms/op")
}
