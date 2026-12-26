package webui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
