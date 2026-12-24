package webui

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const catchupFaultRoute = "/api/sessions/catchup"

type catchupFaultMode string

const (
	catchupFaultCandidate catchupFaultMode = "candidate"
	catchupFaultDisable   catchupFaultMode = "disable"
	catchupFaultModel     catchupFaultMode = "model"
	catchupFaultWindow    catchupFaultMode = "window"
)

func TestCatchupFaultSecondBatchSourceCandidateSwitch(t *testing.T) {
	runCatchupFaultSecondBatch(t, catchupFaultCandidate)
}

func TestCatchupFaultSecondBatchDisableArchivedFirstChapter(t *testing.T) {
	runCatchupFaultSecondBatch(t, catchupFaultDisable)
}

func TestCatchupFaultSecondBatchInFlightModelSwitch(t *testing.T) {
	runCatchupFaultSecondBatch(t, catchupFaultModel)
}

func TestCatchupFaultSecondBatchInFlightWindowSwitch(t *testing.T) {
	runCatchupFaultSecondBatch(t, catchupFaultWindow)
}

func runCatchupFaultSecondBatch(t *testing.T, mode catchupFaultMode) {
	t.Helper()
	f := newMessageStateFixture(t)
	post := func(path string, body map[string]any, op *DesktopOperator, code int) string {
		raw, _ := json.Marshal(body)
		r := operatorRequest(op, "POST", path)
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		if w.Code != code {
			t.Errorf("%s expected %d got %d", path, code, w.Code)
		}
		return w.Body.String()
	}
	var batches, main atomic.Int32
	var preparedCandidateID, switchedCandidateID string
	var candidateTurnID int64
	var candidateText string
	var disabledChapterID int64
	var scope string
	mutateSecond := func() {
		switch mode {
		case catchupFaultCandidate:
			turn, err := f.st.SwitchTurnSwipe(f.ctx, candidateTurnID, 1)
			if err != nil {
				t.Errorf("switch source candidate: %v", err)
				return
			}
			if turn.Content != candidateText {
				t.Error("candidate switch changed source text")
			}
			pages, err := f.st.MessagePages(f.ctx, f.sid, candidateTurnID)
			if err != nil {
				t.Errorf("list candidate pages: %v", err)
				return
			}
			for _, p := range pages {
				if p.Selected {
					switchedCandidateID = p.CandidateID
				}
			}
		case catchupFaultDisable:
			chs, err := f.st.ListSessionChapters(f.ctx, f.sid)
			if err != nil || len(chs) != 1 {
				t.Errorf("first archived chapter missing: len=%d err=%v", len(chs), err)
				return
			}
			c := chs[0]
			updated, err := f.st.UpdateSessionChapter(f.ctx, f.sid, c.ID, c.Title, c.Summary, c.StateNote, c.Hooks, false)
			if err != nil {
				t.Errorf("disable first archived chapter: %v", err)
				return
			}
			disabledChapterID = updated.ID
		case catchupFaultModel, catchupFaultWindow:
			cfg, err := f.st.GetSettings(f.ctx, false)
			if err != nil {
				t.Errorf("get settings: %v", err)
				return
			}
			if mode == catchupFaultModel {
				cfg.DefaultModel = "synthetic-other"
			} else {
				cfg.ContextWindow = 9999
			}
			if _, err := f.st.SaveSettings(f.ctx, cfg); err != nil {
				t.Errorf("save settings: %v", err)
			}
		}
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Content string } `json:"messages"`
			Max      int                        `json:"max_tokens"`
			Tools    []any                      `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			t.Error("invalid request")
			return
		}
		text := "CONTINUED"
		if strings.Contains(req.Messages[0].Content, "chapter_card") {
			n := batches.Add(1)
			if req.Max <= 0 || req.Max > 512 || len(req.Tools) != 0 {
				t.Errorf("bad batch max %d / tools %d", req.Max, len(req.Tools))
			}
			text = fmt.Sprintf("<chapter_card><title>test</title><summary>SHORT_SUMMARY_%d</summary></chapter_card>", n)
			if n == 2 {
				mutateSecond()
			}
		} else {
			main.Add(1)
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
			t.Fatal(err)
		}
	}
	for i := 1; i < 65; i++ {
		if _, err := f.st.AppendTurn(f.ctx, f.sid, []string{"assistant", "user"}[i%2], fmt.Sprintf("floor%d %s", i, strings.Repeat("abc", 120)), "{}"); err != nil {
			t.Fatal(err)
		}
	}
	if mode == catchupFaultCandidate {
		turns, err := f.st.ListTurns(f.ctx, f.sid)
		if err != nil || len(turns) < 14 {
			t.Fatalf("list turns len=%d err=%v", len(turns), err)
		}
		candidateTurnID = turns[13].ID
		candidateText = turns[13].Content
		if _, _, err := f.st.ReplaceTurnSwipes(f.ctx, candidateTurnID, []string{candidateText, candidateText}, 0); err != nil {
			t.Fatalf("prepare same-text candidates: %v", err)
		}
		pages, err := f.st.MessagePages(f.ctx, f.sid, candidateTurnID)
		if err != nil || len(pages) != 2 || pages[0].CandidateID == "" || pages[0].CandidateID == pages[1].CandidateID || !pages[0].Selected || pages[1].Selected {
			t.Fatalf("same-text candidates not distinct: %+v err=%v", pages, err)
		}
		preparedCandidateID = pages[0].CandidateID
	}
	var result struct {
		Scope          string
		Active         bool
		RemainingCalls int
	}
	status := map[string]any{"action": "status", "sessionId": f.sid}
	post(catchupFaultRoute, status, nil, 403)
	if err := json.Unmarshal([]byte(post(catchupFaultRoute, status, f.op, 200)), &result); err != nil {
		t.Fatal(err)
	}
	const calls = 8
	grant := map[string]any{"action": "grant", "scope": result.Scope, "sessionId": f.sid, "calls": calls, "batchInput": 8192, "batchOutput": 512, "totalInput": 65536, "wallSeconds": 60, "minutes": 1, "tier2": false}
	if err := json.Unmarshal([]byte(post(catchupFaultRoute, grant, f.op, 200)), &result); err != nil || !result.Active {
		t.Fatalf("inactive grant: %+v err=%v", result, err)
	}
	scope = result.Scope
	send := map[string]any{"sessionId": f.sid, "content": "PENDING_USER", "catchupScope": scope}
	post("/api/chat/stream", send, nil, 403)
	body := post("/api/chat/stream", send, f.op, 200)
	chapters, err := f.st.ListSessionChapters(f.ctx, f.sid)
	if err != nil {
		t.Fatal(err)
	}
	if batches.Load() != 2 || main.Load() != 0 || len(chapters) != 1 {
		t.Fatalf("batches=%d main=%d chapters=%d: %s", batches.Load(), main.Load(), len(chapters), body)
	}
	ch := chapters[0]
	if ch.EndFloor != 12 || ch.Summary != "SHORT_SUMMARY_1" {
		t.Fatalf("completed batch not preserved or stale result accepted: %+v", ch)
	}
	if strings.Contains(body, "CONTINUED") {
		t.Fatal("main response must not be produced")
	}
	wantReason := map[catchupFaultMode]string{
		catchupFaultCandidate: "turn transaction state version conflict",
		catchupFaultDisable:   "chapter rollup source or chapter list changed",
		catchupFaultModel:     "catchup quota denied",
		catchupFaultWindow:    "catchup quota denied",
	}[mode]
	var stopReason string
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: ") || strings.TrimSpace(line) == "data: [DONE]" {
			continue
		}
		var ev struct{ Type, Error string }
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) == nil && ev.Type == "error" {
			stopReason = ev.Error
		}
	}
	if !strings.Contains(stopReason, "自动归档停止：") || !strings.Contains(stopReason, wantReason) {
		t.Fatalf("stop reason %q missing %q", stopReason, wantReason)
	}
	switch mode {
	case catchupFaultCandidate:
		if preparedCandidateID == "" || switchedCandidateID == "" || preparedCandidateID == switchedCandidateID {
			t.Fatalf("source candidate did not switch to a distinct same-text ID: before=%q after=%q", preparedCandidateID, switchedCandidateID)
		}
	case catchupFaultDisable:
		if disabledChapterID == 0 || ch.ID != disabledChapterID || ch.Pinned {
			t.Fatalf("disabled first chapter state wrong: id=%d want=%d pinned=%v", ch.ID, disabledChapterID, ch.Pinned)
		}
	case catchupFaultModel, catchupFaultWindow:
		fresh, err := f.st.GetSettings(f.ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		if mode == catchupFaultModel && fresh.DefaultModel != "synthetic-other" {
			t.Fatalf("in-flight model switch not applied: %q", fresh.DefaultModel)
		}
		if mode == catchupFaultWindow && fresh.ContextWindow != 9999 {
			t.Fatalf("in-flight window switch not applied: %d", fresh.ContextWindow)
		}
	}
	if mode != catchupFaultDisable && !ch.Pinned {
		t.Fatal("completed first chapter lost its archived state")
	}
}
