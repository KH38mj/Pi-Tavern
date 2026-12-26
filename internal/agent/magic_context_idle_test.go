package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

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
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	cfg.CacheTTLSeconds = 1
	_, _ = st.SaveSettings(ctx, cfg)

	sess, err := st.CreateSession(ctx, "sess_cancel", store.ScratchCardID, "取消归档", "", `{}`)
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
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	cfg.CacheTTLSeconds = 1
	_, _ = st.SaveSettings(ctx, cfg)

	sessA, err := st.CreateSession(ctx, "sess_a", store.ScratchCardID, "会话A", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession A: %v", err)
	}
	sessB, err := st.CreateSession(ctx, "sess_b", store.ScratchCardID, "会话B", "", `{}`)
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
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	cfg.CacheTTLSeconds = 1
	_, _ = st.SaveSettings(ctx, cfg)

	sess, err := st.CreateSession(ctx, "sess_conflict", store.ScratchCardID, "冲突测试", "", `{}`)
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
		cfg.HotWindowTurns = 4
		cfg.RollupChunkTurns = 4
		cfg.CacheTTLSeconds = 1
		_, _ = st.SaveSettings(ctx, cfg)

		sess, err := st.CreateSession(ctx, "sess_bench", store.ScratchCardID, "基准测试", "", `{}`)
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
