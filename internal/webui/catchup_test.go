package webui

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// Capture only the first run_started. All subsequent SSE frames could be lost.
type observedStream struct {
	*httptest.ResponseRecorder
	first atomic.Value
	count atomic.Int32
}

func (s *observedStream) Flush() {
	s.ResponseRecorder.Flush()
	var ids []string
	for _, line := range strings.Split(s.Body.String(), "\n") {
		var ev struct{ Type, RunID string }
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) == nil && ev.Type == "run_started" {
			ids = append(ids, ev.RunID)
		}
	}
	if len(ids) > 0 {
		s.first.Store(ids[0])
		s.count.Store(int32(len(ids)))
	}
}

func TestCatchupDesktopSend(t *testing.T) {
	for _, mode := range []string{"success", "off", "insufficient", "revoked", "invalid", "cancel", "redirect", "switched", "revokeDuring", "editDuringSecond", "oversizeResponse", "oversizeUser"} {
		t.Run(mode, func(t *testing.T) {
			f := newMessageStateFixture(t)
			var stream observedStream
			type progress struct {
				Status                         string
				Seq, TurnID, Batches, Archived int64
			}
			read := func(after int64) progress {
				id, _ := stream.first.Load().(string)
				req := httptest.NewRequest("GET", "/api/turn/transactions?sessionId="+url.QueryEscape(f.sid)+"&runId="+url.QueryEscape(id)+"&after="+strconv.FormatInt(after, 10), nil)
				w := httptest.NewRecorder()
				f.handler.ServeHTTP(w, req)
				var resp struct{ Transactions []progress }
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &resp) != nil || len(resp.Transactions) != 1 {
					t.Errorf("missing operation receipt: %d", w.Code)
					return progress{}
				}
				return resp.Transactions[0]
			}
			var observed atomic.Int64
			post := func(path string, body map[string]any, op *DesktopOperator, code int) string {
				raw, _ := json.Marshal(body)
				r := operatorRequest(op, "POST", path)
				r.Body = io.NopCloser(strings.NewReader(string(raw)))
				w := httptest.NewRecorder()
				if path == "/api/chat/stream" {
					stream.ResponseRecorder = w
					f.handler.ServeHTTP(&stream, r)
				} else {
					f.handler.ServeHTTP(w, r)
				}
				if w.Code != code {
					t.Errorf("%s expected %d got %d", path, code, w.Code)
				}
				return w.Body.String()
			}
			var batches, main atomic.Int32
			var scope string
			const route = "/api/sessions/catchup"
			revoke := func() { post(route, map[string]any{"action": "revoke", "sessionId": f.sid, "scope": scope}, f.op, 200) }
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Messages []struct{ Content string } `json:"messages"`
					Max      int                        `json:"max_tokens"`
					Tools    []any                      `json:"tools"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) < 1 {
					t.Error("invalid request")
					return
				}
				text := "CONTINUED"
				if strings.Contains(req.Messages[0].Content, "chapter_card") {
					if batches.Add(1) == 2 && (mode == "success" || mode == "editDuringSecond") {
						row := read(0)
						observed.Store(row.Seq)
						if row.Status != "staging" || row.Batches != 2 || row.Archived != 1 || row.TurnID != 0 {
							t.Errorf("second batch incorrectly attributed: %+v", row)
						}
					}
					if req.Max <= 0 || req.Max > 512 || len(req.Tools) != 0 || strings.Contains(req.Messages[1].Content, "PENDING_USER") {
						t.Errorf("bad batch max %d / tools %d", req.Max, len(req.Tools))
					}
					text = "<chapter_card><title>test</title><summary>SHORT_SUMMARY</summary></chapter_card>"
					switch mode {
					case "editDuringSecond":
						if batches.Load() == 2 {
							turns, err := f.st.ListTurns(f.ctx, f.sid)
							if err != nil || len(turns) < 14 {
								t.Error("no chapter source")
								return
							}
							if _, err = f.st.UpdateTurnContent(f.ctx, turns[13].ID, "modified"); err != nil {
								t.Error(err)
							}
						}
					case "oversizeResponse":
						text = "<chapter_card><title>test</title><summary>" + strings.Repeat("late", 550) + "</summary></chapter_card>"
					case "invalid":
						text = "bad"
					case "cancel":
						http.Error(w, "try later", 500)
						return
					case "redirect":
						http.Redirect(w, r, "/next", 307)
						return
					case "revokeDuring":
						var resp struct {
							Pending, Active bool
							Scope           string
						}
						raw := post(route, map[string]any{"action": "status", "sessionId": f.sid}, f.op, 200)
						if json.Unmarshal([]byte(raw), &resp) != nil || !resp.Pending || resp.Active || resp.Scope != scope {
							t.Error("pending reservation must stay revocable without enabling new work")
						}
						revoke()
					}
				} else {
					main.Add(1)
					if !strings.Contains(req.Messages[0].Content, "SHORT_SUMMARY") || !strings.Contains(req.Messages[len(req.Messages)-1].Content, "PENDING_USER") {
						t.Error("missing summary or user")
					}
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
			var result struct {
				Scope          string
				Active         bool
				RemainingCalls int
			}
			status := map[string]any{"action": "status", "sessionId": f.sid}
			post(route, status, nil, 403)
			if err := json.Unmarshal([]byte(post(route, status, f.op, 200)), &result); err != nil {
				t.Fatal(err)
			}
			calls := 8
			if mode == "insufficient" {
				calls = 1
			}
			grant := map[string]any{"action": "grant", "scope": result.Scope, "sessionId": f.sid, "calls": calls, "batchInput": 8192, "batchOutput": 512, "totalInput": 65536, "wallSeconds": 60, "minutes": 1, "tier2": false}
			if err := json.Unmarshal([]byte(post(route, grant, f.op, 200)), &result); err != nil || !result.Active {
				t.Fatal("inactive")
			}
			scope = result.Scope
			post(route, grant, f.op, 409)
			send := map[string]any{"sessionId": f.sid, "content": "PENDING_USER", "catchupScope": scope}
			code := 200
			post("/api/chat/stream", send, nil, 403)
			switch mode {
			case "oversizeUser":
				send["content"] = strings.Repeat("界", 10000)
			case "off":
				delete(send, "catchupScope")
			case "revoked":
				revoke()
				code = 403
			case "switched":
				cfg.ContextWindow = 9999
				f.st.SaveSettings(f.ctx, cfg)
				cfg.ContextWindow = 8192
				f.st.SaveSettings(f.ctx, cfg)
			}
			body := post("/api/chat/stream", send, f.op, code)
			chapters, err := f.st.ListSessionChapters(f.ctx, f.sid)
			if err != nil {
				t.Fatal(err)
			}
			used := int(batches.Load())
			if mode == "success" || mode == "editDuringSecond" {
				row := read(observed.Load())
				if stream.count.Load() != 1 || row.Batches != int64(used) || row.Archived != int64(len(chapters)) || (mode == "success" && (row.Status != "committed" || row.TurnID <= 0)) || (mode != "success" && (row.Status != "revoked" || row.TurnID != 0)) {
					t.Errorf("unstable or incorrect final receipt: %+v", row)
				}
			}
			if mode == "success" {
				if used < 2 || int(main.Load()) != 1 || !strings.Contains(body, "CONTINUED") || len(chapters) != used {
					t.Fatalf("requests %d+%d chapters %d: %.520s", used, main.Load(), len(chapters), body[max(0, len(body)-520):])
				}
				if json.Unmarshal([]byte(post(route, status, f.op, 200)), &result) != nil || result.RemainingCalls != calls-used {
					t.Fatal("wrong balance")
				}
			} else {
				want, saved := 0, 0
				if mode == "editDuringSecond" {
					want, saved = 2, 1
					if len(chapters) != 1 || chapters[0].EndFloor != 12 {
						t.Error("first batch not preserved")
					}
				}
				if mode == "oversizeResponse" || mode == "invalid" || mode == "redirect" || mode == "cancel" || mode == "revokeDuring" {
					want = 1
				}
				if used != want || main.Load() != 0 || len(chapters) != saved {
					t.Fatalf("calls %d/%d chapters %d want %d", used, main.Load(), len(chapters), want)
				}
			}
		})
	}
}
