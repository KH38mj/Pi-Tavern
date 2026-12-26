package webui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestChatStreamReuseTurnAtomicValidation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "reuse_turn.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{"name": "重试复用测试卡", "description": "测试用角色", "first_mes": "你好"},
	})
	if err := os.WriteFile(filepath.Join(tmp, "reusecard.json"), cardBytes, 0644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}

	var mu sync.Mutex
	var upstreamBodies []string
	attempt := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		attempt++
		cur := attempt
		upstreamBodies = append(upstreamBodies, string(raw))
		mu.Unlock()
		if cur <= 2 {
			http.Error(w, fmt.Sprintf(`{"error":{"message":"synthetic-400-%d"}}`, cur), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"REUSE_OK"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, "data: [DONE]")
		fmt.Fprintln(w)
		flusher.Flush()
	}))
	defer upstream.Close()

	if _, err := st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-test",
		DefaultModel: "mock-model", UserName: "玩家", Temperature: 0.7,
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	sess, err := st.CreateSession(ctx, "s_reuse_atomic", summaries[0].ID, "重试测试", "你好", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: "", AllowLoopbackUpstream: true}))
	defer srv.Close()

	postStream := func(payload map[string]any) (int, []map[string]any, map[string]any) {
		b, _ := json.Marshal(payload)
		res, err := http.Post(srv.URL+"/api/chat/stream", "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatalf("POST /api/chat/stream: %v", err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			var errObj map[string]any
			_ = json.NewDecoder(res.Body).Decode(&errObj)
			return res.StatusCode, nil, errObj
		}
		var events []map[string]any
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 4096), 2<<20)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			raw := strings.TrimPrefix(line, "data: ")
			if raw == "[DONE]" {
				continue
			}
			var ev map[string]any
			if json.Unmarshal([]byte(raw), &ev) == nil {
				events = append(events, ev)
			}
		}
		return res.StatusCode, events, nil
	}

	// Minimal 1x1 red PNG
	redImg := "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

	// 1. Initial send: appends user turn, emits user_turn, then upstream returns HTTP 400
	status, ev1, _ := postStream(map[string]any{
		"sessionId": sess.ID,
		"content":   "UNIQUE_RETRY_MSG",
		"model":     "mock-model",
		"images":    []map[string]any{{"dataUrl": redImg, "mimeType": "image/png", "name": "red.png"}},
	})
	if status != http.StatusOK {
		t.Fatalf("attempt 1 status=%d, want 200 SSE", status)
	}
	var landedTurnID int64
	for _, ev := range ev1 {
		if ev["type"] == "user_turn" {
			if tm, ok := ev["turn"].(map[string]any); ok {
				landedTurnID = int64(tm["id"].(float64))
			}
		}
	}
	if landedTurnID <= 0 {
		t.Fatalf("attempt 1 did not emit user_turn: %+v", ev1)
	}

	turns, err := st.ListTurns(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	tail := turns[len(turns)-1]
	if tail.ID != landedTurnID {
		t.Fatalf("tail.ID=%d, want %d", tail.ID, landedTurnID)
	}
	ver := turnReuseVersion(tail)

	// 2. Reject invalid combinations (400)
	stBad, _, _ := postStream(map[string]any{
		"sessionId":        sess.ID,
		"reuseTurnId":      landedTurnID,
		"reuseTurnVersion": ver,
		"content":          "should reject",
	})
	if stBad != http.StatusBadRequest {
		t.Fatalf("reuseTurnId+content status=%d, want 400", stBad)
	}
	stBadRegen, _, _ := postStream(map[string]any{
		"sessionId":   sess.ID,
		"reuseTurnId": landedTurnID,
		"regenerate":  true,
	})
	if stBadRegen != http.StatusBadRequest {
		t.Fatalf("reuseTurnId+regenerate status=%d, want 400", stBadRegen)
	}
	stBadVerOnly, _, _ := postStream(map[string]any{
		"sessionId":        sess.ID,
		"reuseTurnVersion": ver,
	})
	if stBadVerOnly != http.StatusBadRequest {
		t.Fatalf("reuseTurnVersion without reuseTurnId status=%d, want 400", stBadVerOnly)
	}
	stMissingVer, _, _ := postStream(map[string]any{
		"sessionId":   sess.ID,
		"reuseTurnId": landedTurnID,
	})
	if stMissingVer != http.StatusBadRequest {
		t.Fatalf("reuseTurnId without reuseTurnVersion status=%d, want 400", stMissingVer)
	}

	// 2b. Reject cross-session reuseTurnId (409 retry_turn_stale)
	otherSess, err := st.CreateSession(ctx, "s_reuse_other", summaries[0].ID, "另一会话", "你好", `{}`)
	if err != nil {
		t.Fatalf("CreateSession other: %v", err)
	}
	stCrossSess, _, errCross := postStream(map[string]any{
		"sessionId":        otherSess.ID,
		"reuseTurnId":      landedTurnID,
		"reuseTurnVersion": ver,
	})
	if stCrossSess != http.StatusConflict || errCross["code"] != "retry_turn_stale" {
		t.Fatalf("cross-session reuse status=%d err=%+v, want 409 retry_turn_stale", stCrossSess, errCross)
	}

	// 3. Reject stale version (409 retry_turn_stale)
	stStaleVer, _, errStale := postStream(map[string]any{
		"sessionId":        sess.ID,
		"reuseTurnId":      landedTurnID,
		"reuseTurnVersion": "0000000000000000000000000000000000000000000000000000000000000000",
	})
	if stStaleVer != http.StatusConflict || errStale["code"] != "retry_turn_stale" {
		t.Fatalf("stale version status=%d err=%+v, want 409 retry_turn_stale", stStaleVer, errStale)
	}

	// 4. First retry with valid reuseTurnId + reuseTurnVersion -> fails upstream (attempt 2), no duplicate user turn
	status2, ev2, _ := postStream(map[string]any{
		"sessionId":        sess.ID,
		"reuseTurnId":      landedTurnID,
		"reuseTurnVersion": ver,
		"model":            "mock-model",
	})
	if status2 != http.StatusOK {
		t.Fatalf("attempt 2 status=%d, want 200 SSE", status2)
	}
	for _, ev := range ev2 {
		if ev["type"] == "user_turn" {
			t.Fatalf("attempt 2 must not emit duplicate user_turn: %+v", ev2)
		}
	}

	// 5. Second retry with same reuseTurnId + reuseTurnVersion -> succeeds (attempt 3)
	status3, ev3, _ := postStream(map[string]any{
		"sessionId":        sess.ID,
		"reuseTurnId":      landedTurnID,
		"reuseTurnVersion": ver,
		"model":            "mock-model",
	})
	if status3 != http.StatusOK {
		t.Fatalf("attempt 3 status=%d, want 200 SSE", status3)
	}
	sawDone := false
	for _, ev := range ev3 {
		if ev["type"] == "user_turn" {
			t.Fatalf("attempt 3 must not emit duplicate user_turn: %+v", ev3)
		}
		if ev["type"] == "done" {
			sawDone = true
		}
	}
	if !sawDone {
		t.Fatalf("attempt 3 did not emit done: %+v", ev3)
	}

	// Verify upstream saw exact (1 text, 1 image) on EVERY attempt
	mu.Lock()
	bodies := append([]string(nil), upstreamBodies...)
	mu.Unlock()
	if len(bodies) != 3 {
		t.Fatalf("expected 3 upstream requests, got %d", len(bodies))
	}
	for i, body := range bodies {
		textCount := strings.Count(body, "UNIQUE_RETRY_MSG")
		imgCount := strings.Count(body, "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
		if textCount != 1 || imgCount != 1 {
			t.Fatalf("upstream attempt %d had counts=(text:%d, img:%d), want (1, 1)", i+1, textCount, imgCount)
		}
	}

	// Verify session has exactly 1 user turn (landedTurnID) and 1 assistant reply after greeting
	finalTurns, err := st.ListTurns(ctx, sess.ID)
	if err != nil {
		t.Fatalf("final ListTurns: %v", err)
	}
	userCount := 0
	for _, tr := range finalTurns {
		if tr.Role == "user" {
			userCount++
		}
	}
	if userCount != 1 {
		t.Fatalf("final user turn count=%d, want 1", userCount)
	}

	// 6. Now that an assistant turn arrived, reusing landedTurnID must return 409 retry_turn_stale!
	stAfterAssist, _, errAfterAssist := postStream(map[string]any{
		"sessionId":        sess.ID,
		"reuseTurnId":      landedTurnID,
		"reuseTurnVersion": ver,
		"model":            "mock-model",
	})
	if stAfterAssist != http.StatusConflict || errAfterAssist["code"] != "retry_turn_stale" {
		t.Fatalf("reuse after assistant turn status=%d err=%+v, want 409 retry_turn_stale", stAfterAssist, errAfterAssist)
	}

	// 7. Editing a tail user turn invalidates its reuseTurnVersion (409 retry_turn_stale)
	ut2, err := st.AppendTurn(ctx, sess.ID, "user", "BEFORE_EDIT", "")
	if err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	verBeforeEdit := turnReuseVersion(*ut2)
	if _, err := st.UpdateTurnContent(ctx, ut2.ID, "AFTER_EDIT"); err != nil {
		t.Fatalf("UpdateTurnContent: %v", err)
	}
	stAfterEdit, _, errAfterEdit := postStream(map[string]any{
		"sessionId":        sess.ID,
		"reuseTurnId":      ut2.ID,
		"reuseTurnVersion": verBeforeEdit,
		"model":            "mock-model",
	})
	if stAfterEdit != http.StatusConflict || errAfterEdit["code"] != "retry_turn_stale" {
		t.Fatalf("reuse after edit status=%d err=%+v, want 409 retry_turn_stale", stAfterEdit, errAfterEdit)
	}
}

type sseInterleavingResponseWriter struct {
	*httptest.ResponseRecorder
	onSSEHeaders   func()
	onChapterFrame func()
	headersFired   bool
	chapterFired   bool
}

func (w *sseInterleavingResponseWriter) Header() http.Header {
	h := w.ResponseRecorder.Header()
	if !w.headersFired && w.onSSEHeaders != nil && strings.HasPrefix(h.Get("Content-Type"), "text/event-stream") {
		w.headersFired = true
		w.onSSEHeaders()
	}
	return h
}

func (w *sseInterleavingResponseWriter) Flush() {
	w.ResponseRecorder.Flush()
	if !w.chapterFired && w.onChapterFrame != nil && strings.Contains(w.Body.String(), `"type":"chapter_rollup"`) {
		w.chapterFired = true
		w.onChapterFrame()
	}
}

func parseSSEEvents(raw string) []map[string]any {
	var events []map[string]any
	sc := bufio.NewScanner(strings.NewReader(raw))
	sc.Buffer(make([]byte, 4096), 2<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(payload), &ev) == nil {
			events = append(events, ev)
		}
	}
	return events
}

// TestChatStreamReuseTurnInterleavedStaleSnapshot deterministically interleaves
// concurrent turn mutations (edit, delete, append) AFTER the HTTP entry check and
// SSE Content-Type header are written, and BEFORE engine.runPlannedTurn reads
// history. In every case the stale retry must be explicitly rejected with
// code=retry_turn_stale, zero additional upstream calls, and no assistant reply.
func TestChatStreamReuseTurnInterleavedStaleSnapshot(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, ctx context.Context, st *store.Store, sessID string, tailID int64)
	}{
		{
			name: "edit_tail_after_precheck",
			mutate: func(t *testing.T, ctx context.Context, st *store.Store, sessID string, tailID int64) {
				if _, err := st.UpdateTurnContent(ctx, tailID, "CONCURRENT_EDITED_TEXT"); err != nil {
					t.Errorf("UpdateTurnContent: %v", err)
				}
			},
		},
		{
			name: "delete_tail_after_precheck",
			mutate: func(t *testing.T, ctx context.Context, st *store.Store, sessID string, tailID int64) {
				if err := st.DeleteTurn(ctx, tailID, true); err != nil {
					t.Errorf("DeleteTurn: %v", err)
				}
			},
		},
		{
			name: "append_turn_after_precheck",
			mutate: func(t *testing.T, ctx context.Context, st *store.Store, sessID string, tailID int64) {
				if _, err := st.AppendTurn(ctx, sessID, "user", "CONCURRENT_APPENDED_TURN", ""); err != nil {
					t.Errorf("AppendTurn: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tmp := t.TempDir()
			st, err := store.Open(filepath.Join(tmp, "interleave.db"))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer st.Close()

			cardBytes, _ := json.Marshal(map[string]any{
				"spec": "chara_card_v3", "spec_version": "3.0",
				"data": map[string]any{"name": "交错校验卡", "description": "测试用角色", "first_mes": "你好"},
			})
			if err := os.WriteFile(filepath.Join(tmp, "card.json"), cardBytes, 0644); err != nil {
				t.Fatalf("write card: %v", err)
			}
			summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
			if err != nil || len(summaries) != 1 {
				t.Fatalf("scan card: %v count=%d", err, len(summaries))
			}
			if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
				t.Fatalf("UpsertCardSummaries: %v", err)
			}

			var upstreamCalls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				cur := upstreamCalls.Add(1)
				if cur == 1 {
					http.Error(w, `{"error":{"message":"initial-400"}}`, http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, _ := w.(http.Flusher)
				fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"SHOULD_NEVER_SEND"}}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, "data: [DONE]")
				fmt.Fprintln(w)
				flusher.Flush()
			}))
			defer upstream.Close()

			if _, err := st.SaveSettings(ctx, store.AppSettings{
				ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-test",
				DefaultModel: "mock-model", UserName: "玩家", Temperature: 0.7,
			}); err != nil {
				t.Fatalf("SaveSettings: %v", err)
			}
			sess, err := st.CreateSession(ctx, "s_interleave_"+tc.name, summaries[0].ID, "交错测试", "你好", `{}`)
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			handler := NewHandlerWithOptions(st, Options{DataDir: "", AllowLoopbackUpstream: true})

			// Step 1: initial send persists user turn, then upstream returns 400.
			b1, _ := json.Marshal(map[string]any{
				"sessionId": sess.ID,
				"content":   "ORIGINAL_USER_TEXT",
				"model":     "mock-model",
			})
			req1 := httptest.NewRequest(http.MethodPost, "/api/chat/stream", bytes.NewReader(b1))
			req1.Header.Set("Content-Type", "application/json")
			rec1 := httptest.NewRecorder()
			handler.ServeHTTP(rec1, req1)
			if rec1.Code != http.StatusOK {
				t.Fatalf("initial status=%d body=%s", rec1.Code, rec1.Body.String())
			}
			if upstreamCalls.Load() != 1 {
				t.Fatalf("initial upstreamCalls=%d, want 1", upstreamCalls.Load())
			}

			turnsBefore, err := st.ListTurns(ctx, sess.ID)
			if err != nil {
				t.Fatalf("ListTurns: %v", err)
			}
			tail := turnsBefore[len(turnsBefore)-1]
			ver := turnReuseVersion(tail)

			// Step 2: retry with valid reuseTurnId + reuseTurnVersion, but mutate DB
			// right after SSE Content-Type is set (after HTTP pre-check, before engine ListTurns).
			b2, _ := json.Marshal(map[string]any{
				"sessionId":        sess.ID,
				"reuseTurnId":      tail.ID,
				"reuseTurnVersion": ver,
				"model":            "mock-model",
			})
			req2 := httptest.NewRequest(http.MethodPost, "/api/chat/stream", bytes.NewReader(b2))
			req2.Header.Set("Content-Type", "application/json")
			rec2 := &sseInterleavingResponseWriter{
				ResponseRecorder: httptest.NewRecorder(),
				onSSEHeaders: func() {
					tc.mutate(t, ctx, st, sess.ID, tail.ID)
				},
			}
			handler.ServeHTTP(rec2, req2)

			if !rec2.headersFired {
				t.Fatalf("expected SSE header interleaving hook to fire")
			}
			if got := upstreamCalls.Load(); got != 1 {
				t.Fatalf("additional upstream calls=%d, want 0 (total=%d)", got-1, got)
			}

			events := parseSSEEvents(rec2.Body.String())
			sawStaleError := false
			for _, ev := range events {
				if ev["type"] == "done" {
					t.Fatalf("stale retry must not emit done: %+v", events)
				}
				if ev["type"] == "error" && ev["code"] == "retry_turn_stale" {
					sawStaleError = true
				}
			}
			if !sawStaleError {
				t.Fatalf("expected SSE error event with code=retry_turn_stale, got events=%+v", events)
			}

			turnsAfter, err := st.ListTurns(ctx, sess.ID)
			if err != nil {
				t.Fatalf("ListTurns after: %v", err)
			}
			assistantCount := 0
			for _, tr := range turnsAfter {
				if tr.Role == "assistant" {
					assistantCount++
				}
			}
			// Only the initial greeting assistant turn should exist; no reply committed.
			if assistantCount != 1 {
				t.Fatalf("assistant turns=%d, want 1 (only greeting, no reply committed)", assistantCount)
			}
		})
	}
}

// TestChatStreamReuseTurnReplanStaleSnapshot verifies that when catchup replans
// (re-fetching history after committing an archive chapter), a concurrent turn
// edit/delete/append before the replan pass is rejected with code=retry_turn_stale,
// zero main-model upstream calls, and no assistant reply committed.
func TestChatStreamReuseTurnReplanStaleSnapshot(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, ctx context.Context, st *store.Store, sessID string, tailID int64)
	}{
		{
			name: "edit_before_replan",
			mutate: func(t *testing.T, ctx context.Context, st *store.Store, sessID string, tailID int64) {
				if _, err := st.UpdateTurnContent(ctx, tailID, "REPLAN_EDITED_USER"); err != nil {
					t.Errorf("UpdateTurnContent: %v", err)
				}
			},
		},
		{
			name: "delete_before_replan",
			mutate: func(t *testing.T, ctx context.Context, st *store.Store, sessID string, tailID int64) {
				if err := st.DeleteTurn(ctx, tailID, true); err != nil {
					t.Errorf("DeleteTurn: %v", err)
				}
			},
		},
		{
			name: "append_before_replan",
			mutate: func(t *testing.T, ctx context.Context, st *store.Store, sessID string, tailID int64) {
				if _, err := st.AppendTurn(ctx, sessID, "user", "REPLAN_APPENDED_USER", ""); err != nil {
					t.Errorf("AppendTurn: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMessageStateFixture(t)
			var archiveCalls, mainCalls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Messages []struct{ Content string } `json:"messages"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				text := "SHOULD_NOT_RUN"
				if len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "chapter_card") {
					archiveCalls.Add(1)
					text = "<chapter_card><title>test</title><summary>SHORT_SUMMARY</summary></chapter_card>"
				} else {
					mainCalls.Add(1)
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, text)
			}))
			defer upstream.Close()

			cfg, _ := f.st.GetSettings(f.ctx, false)
			cfg.BaseURL = upstream.URL
			cfg.ProviderType = "openai"
			cfg.RuntimeMode = "direct"
			cfg.DefaultModel = "synthetic"
			cfg.MagicContextEnabled = true
			cfg.HotWindowTurns = 6
			cfg.RollupChunkTurns = 12
			cfg.SummaryModel = ""
			for range 2 {
				cfg.ContextWindow = 8192
				if _, err := f.st.SaveSettings(f.ctx, cfg); err != nil {
					t.Fatalf("SaveSettings: %v", err)
				}
			}
			for i := 1; i < 65; i++ {
				role := []string{"assistant", "user"}[i%2]
				if _, err := f.st.AppendTurn(f.ctx, f.sid, role, fmt.Sprintf("floor%d %s", i, strings.Repeat("abc", 120)), "{}"); err != nil {
					t.Fatalf("AppendTurn: %v", err)
				}
			}
			tailTurn, err := f.st.AppendTurn(f.ctx, f.sid, "user", "REPLAN_REUSE_USER", "")
			if err != nil {
				t.Fatalf("AppendTurn tail: %v", err)
			}
			ver := turnReuseVersion(*tailTurn)

			turnsBefore, err := f.st.ListTurns(f.ctx, f.sid)
			if err != nil {
				t.Fatalf("ListTurns before: %v", err)
			}
			assistBefore := 0
			for _, tr := range turnsBefore {
				if tr.Role == "assistant" {
					assistBefore++
				}
			}

			// Query status + authorize desktop catchup grant for this session.
			postCatchup := func(payload map[string]any) map[string]any {
				b, _ := json.Marshal(payload)
				r := operatorRequest(f.op, http.MethodPost, "/api/sessions/catchup")
				r.Body = io.NopCloser(bytes.NewReader(b))
				w := httptest.NewRecorder()
				f.handler.ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					t.Fatalf("catchup %v status=%d body=%s", payload["action"], w.Code, w.Body.String())
				}
				var out map[string]any
				if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
					t.Fatalf("parse catchup response: %v", err)
				}
				return out
			}
			statusResp := postCatchup(map[string]any{"action": "status", "sessionId": f.sid})
			scope, _ := statusResp["scope"].(string)
			if scope == "" {
				t.Fatalf("missing catchup scope: %+v", statusResp)
			}
			grantResp := postCatchup(map[string]any{
				"action":      "grant",
				"scope":       scope,
				"sessionId":   f.sid,
				"calls":       8,
				"batchInput":  8192,
				"batchOutput": 512,
				"totalInput":  65536,
				"wallSeconds": 60,
				"minutes":     1,
				"tier2":       false,
			})
			if active, _ := grantResp["active"].(bool); !active {
				t.Fatalf("catchup grant not active: %+v", grantResp)
			}
			if gs, _ := grantResp["scope"].(string); gs != "" {
				scope = gs
			}

			// Retry with reuseTurnId + reuseTurnVersion + catchupScope.
			// After archive batch 1 commits and emits chapter_rollup (before replan pass 2),
			// mutate the tail turn deterministically.
			reqBody, _ := json.Marshal(map[string]any{
				"sessionId":        f.sid,
				"reuseTurnId":      tailTurn.ID,
				"reuseTurnVersion": ver,
				"catchupScope":     scope,
			})
			req := operatorRequest(f.op, http.MethodPost, "/api/chat/stream")
			req.Body = io.NopCloser(bytes.NewReader(reqBody))
			rec := &sseInterleavingResponseWriter{
				ResponseRecorder: httptest.NewRecorder(),
				onChapterFrame: func() {
					tc.mutate(t, f.ctx, f.st, f.sid, tailTurn.ID)
				},
			}
			f.handler.ServeHTTP(rec, req)

			if !rec.chapterFired {
				t.Fatalf("expected chapter_rollup replan hook to fire (archiveCalls=%d, body=%s)", archiveCalls.Load(), rec.Body.String())
			}
			if got := mainCalls.Load(); got != 0 {
				t.Fatalf("main model upstream calls=%d, want 0 after replan stale mutation", got)
			}
			events := parseSSEEvents(rec.Body.String())
			sawStaleError := false
			for _, ev := range events {
				if ev["type"] == "done" {
					t.Fatalf("replan stale retry must not emit done: %+v", events)
				}
				if ev["type"] == "error" && ev["code"] == "retry_turn_stale" {
					sawStaleError = true
				}
			}
			if !sawStaleError {
				t.Fatalf("expected SSE error with code=retry_turn_stale on replan, got events=%+v", events)
			}

			turnsAfter, err := f.st.ListTurns(f.ctx, f.sid)
			if err != nil {
				t.Fatalf("ListTurns after: %v", err)
			}
			assistAfter := 0
			for _, tr := range turnsAfter {
				if tr.Role == "assistant" {
					assistAfter++
				}
			}
			if assistAfter != assistBefore {
				t.Fatalf("assistant turns changed from %d to %d; stale replan must not commit reply", assistBefore, assistAfter)
			}
		})
	}
}

// TestStrictViewRetryRevokedParticipantFinalOutbound drives the real WebUI DOM
// with DesktopOperator.Preload() to verify:
// 1. Enable strict view + participant "clerk", send message -> upstream fails with 400
//    (attempt 1 outbound body includes clerk's private fact sentinel).
// 2. Revoke participant "clerk" in the UI.
// 3. Click Retry in #streamErrorNotice -> reuses persisted user turn (no duplicate
//    user turn), and attempt 2's FINAL outbound HTTP model request MUST NOT leak
//    clerk's private fact sentinel.
func TestStrictViewRetryRevokedParticipantFinalOutbound(t *testing.T) {
	pyBin, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available for real UI browser regression")
	}
	if err := exec.Command(pyBin, "-c", "import playwright.sync_api").Run(); err != nil {
		t.Skipf("playwright python package not available: %v", err)
	}

	const (
		clerkSentinel = "W7-RETRY-CLERK-SECRET-9527"
		userMsgText   = "STRICT_RETRY_REVOKED_CHECK"
	)

	var (
		mu       sync.Mutex
		captured []string
		attempt  int
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/models") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"mock-model","object":"model"}]}`))
			return
		}
		mu.Lock()
		attempt++
		cur := attempt
		captured = append(captured, string(raw))
		mu.Unlock()
		if cur == 1 {
			http.Error(w, `{"error":{"message":"synthetic-strict-retry-400"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-sr\",\"object\":\"chat.completion.chunk\",\"created\":0,\"model\":\"mock-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"STRICT_RETRY_OK\"},\"finish_reason\":null}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-sr\",\"object\":\"chat.completion.chunk\",\"created\":0,\"model\":\"mock-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	ctx := context.Background()
	tmp := t.TempDir()
	cardsDir := filepath.Join(tmp, "cards")
	if err := os.MkdirAll(cardsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cardPath := filepath.Join(cardsDir, "strict-retry-card.json")
	writeSyntheticScriptCard(t, cardPath, "console.log('strict-retry')")
	summaries, _, err := card.ScanDirectory(ctx, cardsDir, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: err=%v count=%d", err, len(summaries))
	}
	st, err := store.Open(filepath.Join(tmp, "strict_retry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatal(err)
	}
	sessID := "sess_strict_retry"
	if _, err := st.CreateSessionWithSwipes(ctx, sessID, summaries[0].ID, "严格重试会话", []string{"开场白"}, 0, `{}`); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	origin := "http://" + ln.Addr().String()
	op, err := NewDesktopOperator(origin)
	if err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	handler := NewHandlerWithOptions(st, Options{Operator: op, AllowLoopbackUpstream: true})
	srv := httptest.NewUnstartedServer(handler)
	srv.Listener = ln
	srv.Start()
	defer srv.Close()

	cfgBody, _ := json.Marshal(map[string]any{
		"runtimeMode":         "direct",
		"providerType":        "openai",
		"apiKey":              "test-key",
		"baseUrl":             upstream.URL + "/v1",
		"defaultModel":        "mock-model",
		"models":              []string{"mock-model"},
		"magicContextEnabled": false,
		"contextWindow":       65536,
		"contextRetry":        false,
	})
	cfgReq := httptest.NewRequest(http.MethodPost, "/api/settings", strings.NewReader(string(cfgBody)))
	cfgReq.Header.Set("Content-Type", "application/json")
	cfgW := httptest.NewRecorder()
	handler.ServeHTTP(cfgW, cfgReq)
	if cfgW.Code != http.StatusOK {
		t.Fatalf("POST /api/settings status=%d body=%s", cfgW.Code, cfgW.Body.String())
	}

	postKnowledge := func(body any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(body)
		r := operatorRequest(op, http.MethodPost, "/api/sessions/world/knowledge")
		r.Host = strings.TrimPrefix(origin, "http://")
		r.Header.Set("Origin", origin)
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		r.ContentLength = int64(len(raw))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("world/knowledge status=%d body=%s", w.Code, w.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}

	ins := postKnowledge(map[string]any{
		"action":    "inspect",
		"sessionId": sessID,
		"present":   []string{"player", "clerk"},
	})
	scope, _ := ins["scope"].(string)
	if scope == "" {
		t.Fatalf("missing scope: %v", ins)
	}
	postKnowledge(map[string]any{
		"action":    "recordFact",
		"sessionId": sessID,
		"present":   []string{"player", "clerk"},
		"scope":     scope,
		"factId":    "fact.clerk_only",
		"subject":   "vault",
		"predicate": "passcode",
		"value":     clerkSentinel,
	})

	pyScript := `
import sys
from playwright.sync_api import sync_playwright

origin = sys.argv[1]
preload = sys.argv[2]
msg = sys.argv[3]

def ensure_popover_open(page):
    if not page.locator('#composerContextPopover').evaluate('el => el.matches(":popover-open")'):
        page.click('#composerContextPill')
        page.wait_for_function('() => document.querySelector("#composerContextPopover").matches(":popover-open")')

with sync_playwright() as p:
    browser = p.chromium.launch(headless=True, args=['--no-sandbox'])
    context = browser.new_context(viewport={'width': 1280, 'height': 800})
    context.add_init_script(preload)
    page = context.new_page()
    page.goto(origin + '/', wait_until='networkidle')
    page.wait_for_selector('#projectTree .thread-title')
    page.locator('#projectTree .thread-title', has_text='严格重试会话').click()
    page.wait_for_function('() => !document.querySelector("#btnSend").disabled')

    # 1. Enable strict view + participant "player, clerk" and send -> fails 400.
    ensure_popover_open(page)
    page.check('#strictViewToggle')
    page.fill('#strictPresentCustomInput', 'player, clerk')
    page.keyboard.press('Escape')

    page.fill('#composerInput', msg)
    page.click('#btnSend')
    page.wait_for_selector('#streamErrorNotice button:has-text("重试")', timeout=10000)

    # 2. Revoke participant "clerk" before retrying.
    ensure_popover_open(page)
    page.click('#btnStrictPresentClear')
    page.keyboard.press('Escape')

    # 3. Click Retry -> must use live revoked participant list (public-only) and reuse user turn.
    page.click('#streamErrorNotice button:has-text("重试")')
    page.wait_for_function(
        '() => document.body.innerText.includes("STRICT_RETRY_OK") && document.querySelector("#btnSend").textContent.includes("发送")',
        timeout=10000,
    )
    browser.close()
`
	cmd := exec.Command(pyBin, "-c", pyScript, origin, op.Preload(), userMsgText)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Playwright strict-view retry driver failed: %v\noutput:\n%s", err, string(out))
	}

	mu.Lock()
	reqs := append([]string(nil), captured...)
	mu.Unlock()

	if len(reqs) != 2 {
		t.Fatalf("expected 2 outbound upstream requests (1 failed + 1 retried), got %d", len(reqs))
	}
	if !strings.Contains(reqs[0], clerkSentinel) {
		t.Fatalf("attempt 1 (clerk present) expected sentinel %q in outbound request", clerkSentinel)
	}
	if strings.Contains(reqs[1], clerkSentinel) {
		t.Fatalf("attempt 2 (clerk revoked before retry) LEAKED revoked participant sentinel %q in final outbound request!", clerkSentinel)
	}
	if got := strings.Count(reqs[1], userMsgText); got != 1 {
		t.Fatalf("attempt 2 outbound request contained userMsg %d times, want 1", got)
	}

	finalTurns, err := st.ListTurns(ctx, sessID)
	if err != nil {
		t.Fatalf("final ListTurns: %v", err)
	}
	userCount, assistCount := 0, 0
	for _, tr := range finalTurns {
		switch tr.Role {
		case "user":
			userCount++
		case "assistant":
			assistCount++
		}
	}
	if userCount != 1 || assistCount != 2 {
		t.Fatalf("final turn counts user=%d assistant=%d, want user=1 assistant=2 (greeting + reply)", userCount, assistCount)
	}
}

