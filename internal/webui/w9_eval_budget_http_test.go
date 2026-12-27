//go:build w9eval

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
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/agent"
	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

type w9HTTPStreamResult struct {
	StatusCode  int
	Body        string
	EventTypes  []string
	Errors      []string
	HasDone     bool
	HasError    bool
	HasUserTurn bool
}

func postW9ChatStream(t *testing.T, url string, payload map[string]any, headers map[string][]string) w9HTTPStreamResult {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, url+"/api/chat/stream", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /api/chat/stream: %v", err)
	}
	defer res.Body.Close()

	out := w9HTTPStreamResult{StatusCode: res.StatusCode}
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(res.Body)
		out.Body = string(b)
		return out
	}

	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 4096), 2<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(data), &ev) != nil {
			continue
		}
		typ, _ := ev["type"].(string)
		out.EventTypes = append(out.EventTypes, typ)
		switch typ {
		case "done":
			out.HasDone = true
		case "user_turn":
			out.HasUserTurn = true
		case "error":
			out.HasError = true
			if msg, _ := ev["error"].(string); msg != "" {
				out.Errors = append(out.Errors, msg)
			}
		}
	}
	return out
}

func countAssistantTurns(t *testing.T, st *store.Store, sessionID string) (total int, assistant int) {
	t.Helper()
	turns, err := st.ListTurns(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("ListTurns(%s): %v", sessionID, err)
	}
	for _, tr := range turns {
		total++
		if tr.Role == "assistant" {
			assistant++
		}
	}
	return total, assistant
}

func setupW9HTTPDirectEnv(t *testing.T, upstreamURL string, token string) (*store.Store, *httptest.Server, string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "w9_http_budget.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cardBytes, _ := json.Marshal(map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "W9预算测试卡",
			"description": "隔离合成回环预算测试角色",
			"first_mes":   "开场白。",
			"character_book": map[string]any{
				"entries": []map[string]any{
					{
						"id":       1,
						"keys":     []string{"北境徽章", "银色徽章"},
						"comment":  "北境银色徽章设定",
						"content":  "北境银色徽章是守夜人旧部的信物，别名霜纹章。",
						"enabled":  true,
						"constant": false,
					},
				},
			},
		},
	})
	if err := os.WriteFile(filepath.Join(tmp, "w9card.json"), cardBytes, 0644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("ScanDirectory: err=%v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai",
		BaseURL:      upstreamURL + "/v1",
		APIKey:       "sk-synthetic-loopback",
		DefaultModel: "mock-model",
		UserName:     "玩家",
		Temperature:  0.1,
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	t.Setenv(envW9EvalToken, token)
	handler := NewHandlerWithOptions(st, Options{
		DataDir:               "",
		AllowLoopbackUpstream: true,
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(func() {
		srv.Close()
		if closer, ok := handler.(io.Closer); ok {
			_ = closer.Close()
		}
	})
	return st, srv, summaries[0].ID
}

func TestW9EvalHTTPBudgetDirectEndToEnd(t *testing.T) {
	const evalToken = "w9-http-budget-secret-token-0123456789"

	var hits atomic.Int32
	var scriptMode atomic.Int32 // 0 = two-step card_lore tool call; 1 = one-step direct reply (with small delay for race)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.ReadAll(r.Body)
		step := hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		if scriptMode.Load() == 1 {
			time.Sleep(15 * time.Millisecond)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"并发单包完成。"}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":60,"completion_tokens":10,"total_tokens":70}}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
			flusher.Flush()
			return
		}

		if step%2 == 1 {
			fmt.Fprintf(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"lore_%d","type":"function","function":{"name":"card_lore","arguments":"{\"query\":\"北境徽章\"}"}}]}}]}`+"\n\n", step)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":15,"total_tokens":115}}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
			flusher.Flush()
			return
		}
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"她确认了那是霜纹章。"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":110,"completion_tokens":20,"total_tokens":130}}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
		flusher.Flush()
	}))
	defer upstream.Close()

	st, srv, cardID := setupW9HTTPDirectEnv(t, upstream.URL, evalToken)
	ctx := context.Background()

	newSession := func(id string) string {
		sess, err := st.CreateSession(ctx, id, cardID, "W9测试会话", "开场白。", `{}`)
		if err != nil {
			t.Fatalf("CreateSession(%s): %v", id, err)
		}
		return sess.ID
	}

	t.Run("invalid_budget_unknown_price_string_rejected_zero_packets", func(t *testing.T) {
		hits.Store(0)
		scriptMode.Store(0)
		sid := newSession("s_invalid_price_str")
		beforeTotal, beforeAsst := countAssistantTurns(t, st, sid)

		res := postW9ChatStream(t, srv.URL,
			map[string]any{"sessionId": sid, "content": "查一下北境徽章的别名", "model": "mock-model"},
			map[string][]string{
				headerW9EvalToken:  {evalToken},
				headerW9EvalGroup:  {string(agent.RecallGroupD)},
				headerW9EvalBudget: {`{"caps":{"max_question_http_attempts":1},"price":{"require_cost_bound":true,"input_per_million_usd":"unknown"}}`},
			},
		)
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected HTTP 400 for invalid budget header, got status=%d hasDone=%v hasError=%v body=%q", res.StatusCode, res.HasDone, res.HasError, res.Body)
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("expected 0 upstream packets for invalid budget header, got %d", got)
		}
		afterTotal, afterAsst := countAssistantTurns(t, st, sid)
		if afterTotal != beforeTotal || afterAsst != beforeAsst {
			t.Fatalf("expected 0 turns committed on invalid budget rejection, before=(%d,%d) after=(%d,%d)", beforeTotal, beforeAsst, afterTotal, afterAsst)
		}
	})

	t.Run("invalid_budget_duplicate_empty_unknown_field_negative_rejected", func(t *testing.T) {
		scriptMode.Store(0)
		cases := []struct {
			name    string
			headers []string
		}{
			{name: "duplicate_headers", headers: []string{`{"caps":{"max_question_http_attempts":1}}`, `{"caps":{"max_question_http_attempts":2}}`}},
			{name: "empty_header", headers: []string{`   `}},
			{name: "null_json", headers: []string{`null`}},
			{name: "empty_object_noop", headers: []string{`{}`}},
			{name: "unknown_field", headers: []string{`{"caps":{"max_question_http_attempt":1}}`}},
			{name: "trailing_garbage", headers: []string{`{"caps":{"max_question_http_attempts":1}} extra`}},
			{name: "negative_cap", headers: []string{`{"caps":{"max_question_http_attempts":-1}}`}},
			{name: "negative_usd_cap", headers: []string{`{"caps":{"max_question_synthetic_usd":-0.01}}`}},
			{name: "negative_price", headers: []string{`{"caps":{"max_question_http_attempts":1},"price":{"input_per_million_usd":-1}}`}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				hits.Store(0)
				sid := newSession("s_invalid_" + tc.name)
				beforeTotal, beforeAsst := countAssistantTurns(t, st, sid)
				res := postW9ChatStream(t, srv.URL,
					map[string]any{"sessionId": sid, "content": "查一下北境徽章", "model": "mock-model"},
					map[string][]string{
						headerW9EvalToken:  {evalToken},
						headerW9EvalGroup:  {string(agent.RecallGroupD)},
						headerW9EvalBudget: tc.headers,
					},
				)
				if res.StatusCode != http.StatusBadRequest {
					t.Fatalf("%s: expected HTTP 400, got %d (hasDone=%v body=%q)", tc.name, res.StatusCode, res.HasDone, res.Body)
				}
				if got := hits.Load(); got != 0 {
					t.Fatalf("%s: expected 0 upstream packets, got %d", tc.name, got)
				}
				afterTotal, afterAsst := countAssistantTurns(t, st, sid)
				if afterTotal != beforeTotal || afterAsst != beforeAsst {
					t.Fatalf("%s: expected 0 turns committed, before=(%d,%d) after=(%d,%d)", tc.name, beforeTotal, beforeAsst, afterTotal, afterAsst)
				}
			})
		}
	})

	t.Run("ambiguous_duplicate_escaped_and_case_alias_budget_json_rejected_zero_packets", func(t *testing.T) {
		scriptMode.Store(0)
		ambiguousCases := []struct {
			name string
			raw  string
		}{
			{
				name: "dup_nested_max_question_http_attempts",
				raw:  `{"caps":{"max_question_http_attempts":1,"max_question_http_attempts":2}}`,
			},
			{
				name: "dup_top_level_caps",
				raw:  `{"caps":{"max_question_http_attempts":1},"caps":{"max_question_http_attempts":2}}`,
			},
			{
				name: "dup_nested_usd_null_override",
				raw:  `{"caps":{"max_question_http_attempts":2,"max_question_synthetic_usd":0.001,"max_question_synthetic_usd":null}}`,
			},
			{
				name: "escaped_equiv_top_level_caps",
				raw:  `{"\u0063aps":{"max_question_http_attempts":1},"caps":{"max_question_http_attempts":2}}`,
			},
			{
				name: "escaped_equiv_nested_key",
				raw:  `{"caps":{"max_question_http_attempts":1,"max_question_http_\u0061ttempts":2}}`,
			},
			{
				name: "case_alias_dup_top_level",
				raw:  `{"caps":{"max_question_http_attempts":1},"CAPS":{"max_question_http_attempts":2}}`,
			},
			{
				name: "case_alias_dup_nested",
				raw:  `{"caps":{"max_question_http_attempts":1,"MAX_QUESTION_HTTP_ATTEMPTS":2}}`,
			},
			{
				name: "case_alias_single_top_level",
				raw:  `{"CAPS":{"max_question_http_attempts":1}}`,
			},
			{
				name: "case_alias_single_nested",
				raw:  `{"caps":{"Max_Question_Http_Attempts":1}}`,
			},
			{
				name: "unicode_fold_alias_caps",
				raw:  `{"cap\u017f":{"max_question_http_attempts":1}}`,
			},
			{
				name: "dup_batch_id",
				raw:  `{"batch_id":"batch-ambig-a","batch_id":"batch-ambig-b","caps":{"max_batch_http_attempts":2}}`,
			},
			{
				name: "dup_price_key",
				raw:  `{"caps":{"max_question_http_attempts":2},"price":{"input_per_million_usd":1,"input_per_million_usd":2}}`,
			},
			{
				name: "dup_bound_key",
				raw:  `{"caps":{"max_question_http_attempts":2},"bound":{"max_input_tokens":100,"max_input_tokens":200,"max_output_tokens":64}}`,
			},
			{
				name: "ambiguous_existing_batch_must_not_occupy_or_mutate",
				raw:  `{"batch_id":"batch-ambig-untouched","caps":{"max_batch_http_attempts":1,"max_batch_http_attempts":99}}`,
			},
		}
		for _, tc := range ambiguousCases {
			t.Run(tc.name, func(t *testing.T) {
				hits.Store(0)
				sid := newSession("s_ambig_" + tc.name)
				beforeTotal, beforeAsst := countAssistantTurns(t, st, sid)
				res := postW9ChatStream(t, srv.URL,
					map[string]any{"sessionId": sid, "content": "查一下北境徽章的别名", "model": "mock-model"},
					map[string][]string{
						headerW9EvalToken:  {evalToken},
						headerW9EvalGroup:  {string(agent.RecallGroupD)},
						headerW9EvalBudget: {tc.raw},
					},
				)
				if res.StatusCode != http.StatusBadRequest {
					t.Fatalf("%s: expected HTTP 400, got %d (hasDone=%v hasError=%v body=%q)", tc.name, res.StatusCode, res.HasDone, res.HasError, res.Body)
				}
				if got := hits.Load(); got != 0 {
					t.Fatalf("%s: expected 0 upstream packets, got %d", tc.name, got)
				}
				afterTotal, afterAsst := countAssistantTurns(t, st, sid)
				if afterTotal != beforeTotal || afterAsst != beforeAsst {
					t.Fatalf("%s: expected 0 turns committed, before=(%d,%d) after=(%d,%d)", tc.name, beforeTotal, beforeAsst, afterTotal, afterAsst)
				}
			})
		}

		// Verify the rejected ambiguous request referencing "batch-ambig-untouched"
		// did NOT register, occupy, or alter that batch_id.
		hits.Store(0)
		sidClean := newSession("s_ambig_batch_clean")
		resClean := postW9ChatStream(t, srv.URL,
			map[string]any{"sessionId": sidClean, "content": "查一下北境徽章", "model": "mock-model"},
			map[string][]string{
				headerW9EvalToken:  {evalToken},
				headerW9EvalGroup:  {string(agent.RecallGroupD)},
				headerW9EvalBudget: {`{"batch_id":"batch-ambig-untouched","caps":{"max_batch_http_attempts":2}}`},
			},
		)
		if resClean.StatusCode != http.StatusOK || !resClean.HasDone || resClean.HasError || hits.Load() != 2 {
			t.Fatalf("batch-ambig-untouched should remain clean after rejected ambiguous request, got status=%d done=%v err=%v hits=%d", resClean.StatusCode, resClean.HasDone, resClean.HasError, hits.Load())
		}
	})

	t.Run("invalid_controls_header_must_not_bypass_budget", func(t *testing.T) {
		scriptMode.Store(0)
		// Valid budget must still be enforced even when X-Pi-Tavern-W9-Eval-Controls is malformed.
		hits.Store(0)
		sid := newSession("s_bad_ctrl_valid_budget")
		_, beforeAsst := countAssistantTurns(t, st, sid)
		res := postW9ChatStream(t, srv.URL,
			map[string]any{"sessionId": sid, "content": "查一下北境徽章", "model": "mock-model"},
			map[string][]string{
				headerW9EvalToken:    {evalToken},
				headerW9EvalControls: {`{malformed-controls`},
				headerW9EvalBudget:   {`{"caps":{"max_question_http_attempts":1}}`},
			},
		)
		if res.StatusCode != http.StatusOK || res.HasDone || !res.HasError {
			t.Fatalf("expected budget cap 1 to block packet 2 via SSE error, got status=%d hasDone=%v hasError=%v errors=%v", res.StatusCode, res.HasDone, res.HasError, res.Errors)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("expected exactly 1 upstream packet (packet 2 blocked), got %d", got)
		}
		_, afterAsst := countAssistantTurns(t, st, sid)
		if afterAsst != beforeAsst {
			t.Fatalf("expected 0 assistant turns committed when cap 1 blocks packet 2, got %d -> %d", beforeAsst, afterAsst)
		}

		// Invalid budget must still be rejected with 400 even when controls header is malformed.
		hits.Store(0)
		sid2 := newSession("s_bad_ctrl_bad_budget")
		beforeTotal2, beforeAsst2 := countAssistantTurns(t, st, sid2)
		res2 := postW9ChatStream(t, srv.URL,
			map[string]any{"sessionId": sid2, "content": "查一下北境徽章", "model": "mock-model"},
			map[string][]string{
				headerW9EvalToken:    {evalToken},
				headerW9EvalControls: {`{malformed-controls`},
				headerW9EvalBudget:   {`{"caps":{"max_question_http_attempts":1},"price":{"input_per_million_usd":"unknown"}}`},
			},
		)
		if res2.StatusCode != http.StatusBadRequest || hits.Load() != 0 {
			t.Fatalf("expected HTTP 400 and 0 packets, got status=%d hits=%d", res2.StatusCode, hits.Load())
		}
		afterTotal2, afterAsst2 := countAssistantTurns(t, st, sid2)
		if afterTotal2 != beforeTotal2 || afterAsst2 != beforeAsst2 {
			t.Fatalf("expected 0 turns committed, before=(%d,%d) after=(%d,%d)", beforeTotal2, beforeAsst2, afterTotal2, afterAsst2)
		}
	})

	t.Run("valid_single_question_cap_1_blocks_packet_2", func(t *testing.T) {
		hits.Store(0)
		scriptMode.Store(0)
		sid := newSession("s_q_cap_1")
		_, beforeAsst := countAssistantTurns(t, st, sid)

		res := postW9ChatStream(t, srv.URL,
			map[string]any{"sessionId": sid, "content": "查一下北境徽章", "model": "mock-model"},
			map[string][]string{
				headerW9EvalToken:  {evalToken},
				headerW9EvalGroup:  {string(agent.RecallGroupD)},
				headerW9EvalBudget: {`{"caps":{"max_question_http_attempts":1}}`},
			},
		)
		if res.StatusCode != http.StatusOK || res.HasDone || !res.HasError {
			t.Fatalf("expected SSE error terminal state (no done), got status=%d hasDone=%v hasError=%v errors=%v", res.StatusCode, res.HasDone, res.HasError, res.Errors)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("expected exactly 1 upstream packet, got %d", got)
		}
		_, afterAsst := countAssistantTurns(t, st, sid)
		if afterAsst != beforeAsst {
			t.Fatalf("expected 0 assistant turns committed, got %d -> %d", beforeAsst, afterAsst)
		}
	})

	t.Run("valid_cost_cap_missing_price_table_zero_packets", func(t *testing.T) {
		hits.Store(0)
		scriptMode.Store(0)
		sid := newSession("s_cost_cap_no_price")
		_, beforeAsst := countAssistantTurns(t, st, sid)

		res := postW9ChatStream(t, srv.URL,
			map[string]any{"sessionId": sid, "content": "查一下北境徽章", "model": "mock-model"},
			map[string][]string{
				headerW9EvalToken:  {evalToken},
				headerW9EvalGroup:  {string(agent.RecallGroupD)},
				headerW9EvalBudget: {`{"caps":{"max_question_synthetic_usd":0.01}}`},
			},
		)
		if res.StatusCode != http.StatusOK || res.HasDone || !res.HasError {
			t.Fatalf("expected SSE error terminal state (no done), got status=%d hasDone=%v hasError=%v errors=%v", res.StatusCode, res.HasDone, res.HasError, res.Errors)
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("expected 0 upstream packets when price table missing, got %d", got)
		}
		_, afterAsst := countAssistantTurns(t, st, sid)
		if afterAsst != beforeAsst {
			t.Fatalf("expected 0 assistant turns committed, got %d -> %d", beforeAsst, afterAsst)
		}
	})

	t.Run("batch_cap_without_batch_id_rejected_zero_packets", func(t *testing.T) {
		hits.Store(0)
		scriptMode.Store(0)
		sid := newSession("s_batch_no_id")
		beforeTotal, beforeAsst := countAssistantTurns(t, st, sid)

		res := postW9ChatStream(t, srv.URL,
			map[string]any{"sessionId": sid, "content": "查一下北境徽章", "model": "mock-model"},
			map[string][]string{
				headerW9EvalToken:  {evalToken},
				headerW9EvalGroup:  {string(agent.RecallGroupD)},
				headerW9EvalBudget: {`{"caps":{"max_batch_http_attempts":2}}`},
			},
		)
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected HTTP 400 when max_batch_http_attempts is set without batch_id, got status=%d hasDone=%v body=%q", res.StatusCode, res.HasDone, res.Body)
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("expected 0 upstream packets, got %d", got)
		}
		afterTotal, afterAsst := countAssistantTurns(t, st, sid)
		if afterTotal != beforeTotal || afterAsst != beforeAsst {
			t.Fatalf("expected 0 turns committed, before=(%d,%d) after=(%d,%d)", beforeTotal, beforeAsst, afterTotal, afterAsst)
		}
	})

	t.Run("batch_cap_2_shared_across_questions_and_isolated_between_batches", func(t *testing.T) {
		scriptMode.Store(0)
		sid := newSession("s_batch_shared")
		_, asst0 := countAssistantTurns(t, st, sid)

		// Question 1 in batch-alpha: uses 2 packets and commits 1 assistant turn.
		hits.Store(0)
		q1 := postW9ChatStream(t, srv.URL,
			map[string]any{"sessionId": sid, "content": "第一题：北境徽章", "model": "mock-model"},
			map[string][]string{
				headerW9EvalToken:  {evalToken},
				headerW9EvalGroup:  {string(agent.RecallGroupD)},
				headerW9EvalBudget: {`{"batch_id":"batch-alpha","caps":{"max_batch_http_attempts":2}}`},
			},
		)
		q1Hits := hits.Load()
		if q1.StatusCode != http.StatusOK || !q1.HasDone || q1.HasError || q1Hits != 2 {
			t.Fatalf("Q1 expected 200+done+2 packets, got status=%d done=%v err=%v hits=%d errors=%v", q1.StatusCode, q1.HasDone, q1.HasError, q1Hits, q1.Errors)
		}
		_, asst1 := countAssistantTurns(t, st, sid)
		if asst1 != asst0+1 {
			t.Fatalf("Q1 expected 1 committed assistant turn, got %d -> %d", asst0, asst1)
		}

		// Question 2 in SAME batch-alpha (after resetting upstream script counter): MUST be blocked with 0 packets.
		hits.Store(0)
		q2 := postW9ChatStream(t, srv.URL,
			map[string]any{"sessionId": sid, "content": "第二题：北境徽章", "model": "mock-model"},
			map[string][]string{
				headerW9EvalToken:  {evalToken},
				headerW9EvalGroup:  {string(agent.RecallGroupD)},
				headerW9EvalBudget: {`{"batch_id":"batch-alpha","caps":{"max_batch_http_attempts":2}}`},
			},
		)
		q2Hits := hits.Load()
		if q2.StatusCode != http.StatusOK || q2.HasDone || !q2.HasError || q2Hits != 0 {
			t.Fatalf("Q2 in exhausted batch-alpha expected SSE error and 0 packets, got status=%d done=%v err=%v hits=%d errors=%v", q2.StatusCode, q2.HasDone, q2.HasError, q2Hits, q2.Errors)
		}
		if q1Hits+q2Hits > 2 {
			t.Fatalf("batch-alpha total packets exceeded cap 2: q1=%d q2=%d", q1Hits, q2Hits)
		}
		_, asst2 := countAssistantTurns(t, st, sid)
		if asst2 != asst1 {
			t.Fatalf("Q2 expected 0 new assistant turns committed, got %d -> %d", asst1, asst2)
		}

		// Conflicting batch spec on existing batch-alpha MUST be rejected with HTTP 400 and 0 packets.
		hits.Store(0)
		beforeConflictTotal, _ := countAssistantTurns(t, st, sid)
		conflict := postW9ChatStream(t, srv.URL,
			map[string]any{"sessionId": sid, "content": "篡改批次上限", "model": "mock-model"},
			map[string][]string{
				headerW9EvalToken:  {evalToken},
				headerW9EvalGroup:  {string(agent.RecallGroupD)},
				headerW9EvalBudget: {`{"batch_id":"batch-alpha","caps":{"max_batch_http_attempts":99}}`},
			},
		)
		if conflict.StatusCode != http.StatusBadRequest || hits.Load() != 0 {
			t.Fatalf("conflicting batch spec expected HTTP 400 and 0 packets, got status=%d hits=%d body=%q", conflict.StatusCode, hits.Load(), conflict.Body)
		}
		afterConflictTotal, _ := countAssistantTurns(t, st, sid)
		if afterConflictTotal != beforeConflictTotal {
			t.Fatalf("conflicting batch spec expected 0 turns committed, got %d -> %d", beforeConflictTotal, afterConflictTotal)
		}

		// Question 3 in DIFFERENT batch-beta MUST succeed independently with 2 packets.
		hits.Store(0)
		q3 := postW9ChatStream(t, srv.URL,
			map[string]any{"sessionId": sid, "content": "新批次：北境徽章", "model": "mock-model"},
			map[string][]string{
				headerW9EvalToken:  {evalToken},
				headerW9EvalGroup:  {string(agent.RecallGroupD)},
				headerW9EvalBudget: {`{"batch_id":"batch-beta","caps":{"max_batch_http_attempts":2}}`},
			},
		)
		q3Hits := hits.Load()
		if q3.StatusCode != http.StatusOK || !q3.HasDone || q3.HasError || q3Hits != 2 {
			t.Fatalf("Q3 in isolated batch-beta expected 200+done+2 packets, got status=%d done=%v err=%v hits=%d errors=%v", q3.StatusCode, q3.HasDone, q3.HasError, q3Hits, q3.Errors)
		}
		_, asst3 := countAssistantTurns(t, st, sid)
		if asst3 != asst2+1 {
			t.Fatalf("Q3 expected 1 committed assistant turn, got %d -> %d", asst2, asst3)
		}
	})

	t.Run("batch_concurrent_last_slot_contention_only_one_succeeds", func(t *testing.T) {
		hits.Store(0)
		scriptMode.Store(1)

		const workers = 8
		sessions := make([]string, workers)
		beforeAsst := make([]int, workers)
		for i := 0; i < workers; i++ {
			sessions[i] = newSession(fmt.Sprintf("s_race_%d", i))
			_, beforeAsst[i] = countAssistantTurns(t, st, sessions[i])
		}

		startCh := make(chan struct{})
		results := make([]w9HTTPStreamResult, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startCh
				results[idx] = postW9ChatStream(t, srv.URL,
					map[string]any{"sessionId": sessions[idx], "content": fmt.Sprintf("并发争抢-%d", idx), "model": "mock-model"},
					map[string][]string{
						headerW9EvalToken:  {evalToken},
						headerW9EvalGroup:  {string(agent.RecallGroupD)},
						headerW9EvalBudget: {`{"batch_id":"batch-race-1","caps":{"max_batch_http_attempts":1}}`},
					},
				)
			}(i)
		}
		close(startCh)
		wg.Wait()

		if got := hits.Load(); got != 1 {
			t.Fatalf("expected exactly 1 upstream packet under %d-way last-slot contention, got %d", workers, got)
		}
		succeeded := 0
		failed := 0
		committedAsst := 0
		for i, r := range results {
			if r.StatusCode != http.StatusOK {
				t.Fatalf("worker %d unexpected HTTP status %d: %s", i, r.StatusCode, r.Body)
			}
			_, afterAsst := countAssistantTurns(t, st, sessions[i])
			deltaAsst := afterAsst - beforeAsst[i]
			committedAsst += deltaAsst
			if r.HasDone && !r.HasError {
				succeeded++
				if deltaAsst != 1 {
					t.Fatalf("winning worker %d expected 1 new committed assistant turn, got %d", i, deltaAsst)
				}
			} else if r.HasError && !r.HasDone {
				failed++
				if deltaAsst != 0 {
					t.Fatalf("blocked worker %d expected 0 new committed assistant turns, got %d", i, deltaAsst)
				}
			} else {
				t.Fatalf("worker %d ambiguous terminal state: done=%v err=%v errors=%v", i, r.HasDone, r.HasError, r.Errors)
			}
		}
		if succeeded != 1 || failed != workers-1 || committedAsst != 1 {
			t.Fatalf("expected exactly 1 winner and %d blocked (1 new committed assistant turn), got succeeded=%d failed=%d committedAsst=%d", workers-1, succeeded, failed, committedAsst)
		}
	})

	t.Run("non_eval_or_missing_budget_behavior_unchanged", func(t *testing.T) {
		scriptMode.Store(0)
		// 1. Authenticated eval request without budget header runs normally.
		hits.Store(0)
		sid1 := newSession("s_no_budget")
		res1 := postW9ChatStream(t, srv.URL,
			map[string]any{"sessionId": sid1, "content": "未传预算头", "model": "mock-model"},
			map[string][]string{
				headerW9EvalToken: {evalToken},
				headerW9EvalGroup: {string(agent.RecallGroupD)},
			},
		)
		if res1.StatusCode != http.StatusOK || !res1.HasDone || res1.HasError || hits.Load() != 2 {
			t.Fatalf("request without budget header expected 200+done+2 packets, got status=%d done=%v err=%v hits=%d", res1.StatusCode, res1.HasDone, res1.HasError, hits.Load())
		}

		// 2. Unauthenticated request with forged invalid budget header is ignored (non-eval behavior unchanged).
		hits.Store(0)
		sid2 := newSession("s_unauth_forged_budget")
		res2 := postW9ChatStream(t, srv.URL,
			map[string]any{"sessionId": sid2, "content": "非实验请求", "model": "mock-model"},
			map[string][]string{
				headerW9EvalToken:  {"wrong-token-0123456789abcdef"},
				headerW9EvalBudget: {`{"caps":{"max_question_http_attempts":1},"price":{"input_per_million_usd":"unknown"}}`},
			},
		)
		if res2.StatusCode != http.StatusOK || !res2.HasDone || res2.HasError || hits.Load() != 2 {
			t.Fatalf("non-eval request expected 200+done+2 packets, got status=%d done=%v err=%v hits=%d", res2.StatusCode, res2.HasDone, res2.HasError, hits.Load())
		}
	})
}

func TestW9EvalHTTPBudgetBundledPiEndToEnd(t *testing.T) {
	runtimeDir := strings.TrimSpace(os.Getenv("PI_TAVERN_PI_RUNTIME"))
	if runtimeDir == "" {
		t.Skip("bundled_pi_runtime_not_provided_in_sandbox: set PI_TAVERN_PI_RUNTIME to verify real bundled Pi HTTP /api/chat/stream budget entry")
	}

	const evalToken = "w9-http-pi-budget-secret-token-0123456789"
	var hits atomic.Int32
	var scriptMode atomic.Int32
	var uaMu sync.Mutex
	var userAgents []string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.ReadAll(r.Body)
		uaMu.Lock()
		userAgents = append(userAgents, r.Header.Get("User-Agent"))
		uaMu.Unlock()

		step := hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		if scriptMode.Load() == 1 {
			time.Sleep(15 * time.Millisecond)
			fmt.Fprintln(w, `data: {"id":"cmpl_pi_race","object":"chat.completion.chunk","model":"mock-model","choices":[{"index":0,"delta":{"role":"assistant","content":"Pi并发单包完成。"},"finish_reason":null}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"id":"cmpl_pi_race","object":"chat.completion.chunk","model":"mock-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":60,"completion_tokens":10,"total_tokens":70}}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
			flusher.Flush()
			return
		}

		if step%2 == 1 {
			fmt.Fprintf(w, `data: {"id":"cmpl_pi_%d","object":"chat.completion.chunk","model":"mock-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"pi_lore_%d","type":"function","function":{"name":"card_lore","arguments":"{\"query\":\"北境徽章\"}"}}]},"finish_reason":null}]}`+"\n\n", step, step)
			fmt.Fprintf(w, `data: {"id":"cmpl_pi_%d","object":"chat.completion.chunk","model":"mock-model","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":15,"total_tokens":115}}`+"\n\n", step)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
			flusher.Flush()
			return
		}
		fmt.Fprintf(w, `data: {"id":"cmpl_pi_%d","object":"chat.completion.chunk","model":"mock-model","choices":[{"index":0,"delta":{"role":"assistant","content":"她确认了那是霜纹章。"},"finish_reason":null}]}`+"\n\n", step)
		fmt.Fprintf(w, `data: {"id":"cmpl_pi_%d","object":"chat.completion.chunk","model":"mock-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":110,"completion_tokens":20,"total_tokens":130}}`+"\n\n", step)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
		flusher.Flush()
	}))
	defer upstream.Close()

	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	piDir := filepath.Join(dataDir, "pi")
	if err := os.MkdirAll(piDir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	modelsJSON, _ := json.Marshal(map[string]any{
		"providers": map[string]any{
			"mock": map[string]any{
				"baseUrl": upstream.URL + "/v1",
				"api":     "openai-completions",
				"apiKey":  "sk-synthetic-loopback",
				"models": []map[string]any{
					{
						"id":            "mock-model",
						"name":          "Mock Model",
						"contextWindow": 49152,
						"maxTokens":     1024,
					},
				},
			},
		},
	})
	if err := os.WriteFile(filepath.Join(piDir, "models.json"), modelsJSON, 0644); err != nil {
		t.Fatalf("write models.json: %v", err)
	}

	st, err := store.Open(filepath.Join(dataDir, "w9_http_pi.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cardBytes, _ := json.Marshal(map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "W9随包Pi预算测试卡",
			"description": "隔离合成回环预算测试角色",
			"first_mes":   "开场白。",
			"character_book": map[string]any{
				"entries": []map[string]any{
					{
						"id":       1,
						"keys":     []string{"北境徽章", "银色徽章"},
						"comment":  "北境银色徽章设定",
						"content":  "北境银色徽章是守夜人旧部的信物，别名霜纹章。",
						"enabled":  true,
						"constant": false,
					},
				},
			},
		},
	})
	cardDir := filepath.Join(tmp, "cards")
	if err := os.MkdirAll(cardDir, 0755); err != nil {
		t.Fatalf("MkdirAll cards: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cardDir, "w9card.json"), cardBytes, 0644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(ctx, cardDir, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("ScanDirectory: err=%v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		ProviderType:  "openai",
		RuntimeMode:   "pi_rpc",
		BaseURL:       upstream.URL + "/v1",
		APIKey:        "sk-synthetic-loopback",
		DefaultModel:  "mock-model",
		UserName:      "玩家",
		Temperature:   0.1,
		ContextWindow: 49152,
	}); err != nil {
		t.Fatalf("SaveSettings(1): %v", err)
	}
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		ProviderType:  "openai",
		RuntimeMode:   "pi_rpc",
		BaseURL:       upstream.URL + "/v1",
		APIKey:        "sk-synthetic-loopback",
		DefaultModel:  "mock-model",
		UserName:      "玩家",
		Temperature:   0.1,
		ContextWindow: 49152,
	}); err != nil {
		t.Fatalf("SaveSettings(2): %v", err)
	}

	t.Setenv(envW9EvalToken, evalToken)
	handler := NewHandlerWithOptions(st, Options{
		DataDir:               dataDir,
		AllowLoopbackUpstream: true,
	})
	srv := httptest.NewServer(handler)
	defer func() {
		srv.Close()
		if closer, ok := handler.(io.Closer); ok {
			_ = closer.Close()
		}
	}()

	newSession := func(id string) string {
		sess, err := st.CreateSession(ctx, id, summaries[0].ID, "W9随包Pi会话", "开场白。", `{}`)
		if err != nil {
			t.Fatalf("CreateSession(%s): %v", id, err)
		}
		return sess.ID
	}

	assertPiUA := func(t *testing.T) {
		t.Helper()
		uaMu.Lock()
		defer uaMu.Unlock()
		if len(userAgents) == 0 {
			t.Fatalf("expected at least 1 Pi upstream request")
		}
		for _, ua := range userAgents {
			if strings.HasPrefix(ua, "Go-http-client") {
				t.Fatalf("expected bundled Pi runtime, but upstream saw Direct HTTP User-Agent %q", ua)
			}
		}
	}

	// 1. Invalid budget -> HTTP 400, 0 packets, 0 turns committed.
	hits.Store(0)
	sidInv := newSession("pi_s_invalid")
	bTotal, bAsst := countAssistantTurns(t, st, sidInv)
	resInv := postW9ChatStream(t, srv.URL,
		map[string]any{"sessionId": sidInv, "content": "查一下北境徽章", "model": "mock-model"},
		map[string][]string{
			headerW9EvalToken:  {evalToken},
			headerW9EvalGroup:  {string(agent.RecallGroupD)},
			headerW9EvalBudget: {`{"caps":{"max_question_http_attempts":1},"price":{"require_cost_bound":true,"input_per_million_usd":"unknown"}}`},
		},
	)
	if resInv.StatusCode != http.StatusBadRequest || hits.Load() != 0 {
		t.Fatalf("Pi invalid budget expected HTTP 400 and 0 packets, got status=%d hits=%d", resInv.StatusCode, hits.Load())
	}
	aTotal, aAsst := countAssistantTurns(t, st, sidInv)
	if aTotal != bTotal || aAsst != bAsst {
		t.Fatalf("Pi invalid budget expected 0 turns committed, got (%d,%d)->(%d,%d)", bTotal, bAsst, aTotal, aAsst)
	}

	// 1b. Ambiguous / duplicate / escaped-equivalent / case-alias budget JSON -> HTTP 400, 0 packets, 0 turns, no batch mutation.
	piAmbiguousCases := []struct {
		name string
		raw  string
	}{
		{
			name: "dup_nested_max_question_http_attempts",
			raw:  `{"caps":{"max_question_http_attempts":1,"max_question_http_attempts":2}}`,
		},
		{
			name: "dup_top_level_caps",
			raw:  `{"caps":{"max_question_http_attempts":1},"caps":{"max_question_http_attempts":2}}`,
		},
		{
			name: "dup_nested_usd_null_override",
			raw:  `{"caps":{"max_question_http_attempts":2,"max_question_synthetic_usd":0.001,"max_question_synthetic_usd":null}}`,
		},
		{
			name: "escaped_equiv_top_level_caps",
			raw:  `{"\u0063aps":{"max_question_http_attempts":1},"caps":{"max_question_http_attempts":2}}`,
		},
		{
			name: "escaped_equiv_nested_key",
			raw:  `{"caps":{"max_question_http_attempts":1,"max_question_http_\u0061ttempts":2}}`,
		},
		{
			name: "case_alias_dup_top_level",
			raw:  `{"caps":{"max_question_http_attempts":1},"CAPS":{"max_question_http_attempts":2}}`,
		},
		{
			name: "case_alias_single_nested",
			raw:  `{"caps":{"Max_Question_Http_Attempts":1}}`,
		},
		{
			name: "unicode_fold_alias_caps",
			raw:  `{"cap\u017f":{"max_question_http_attempts":1}}`,
		},
		{
			name: "ambiguous_batch_must_not_occupy",
			raw:  `{"batch_id":"pi-batch-a","caps":{"max_batch_http_attempts":2,"max_batch_http_attempts":99}}`,
		},
	}
	for _, tc := range piAmbiguousCases {
		hits.Store(0)
		sidAmb := newSession("pi_s_ambig_" + tc.name)
		bTot, bAs := countAssistantTurns(t, st, sidAmb)
		resAmb := postW9ChatStream(t, srv.URL,
			map[string]any{"sessionId": sidAmb, "content": "查一下北境徽章的别名", "model": "mock-model"},
			map[string][]string{
				headerW9EvalToken:  {evalToken},
				headerW9EvalGroup:  {string(agent.RecallGroupD)},
				headerW9EvalBudget: {tc.raw},
			},
		)
		if resAmb.StatusCode != http.StatusBadRequest || hits.Load() != 0 {
			t.Fatalf("Pi ambiguous budget %s expected HTTP 400 and 0 packets, got status=%d done=%v hits=%d body=%q", tc.name, resAmb.StatusCode, resAmb.HasDone, hits.Load(), resAmb.Body)
		}
		aTot, aAs := countAssistantTurns(t, st, sidAmb)
		if aTot != bTot || aAs != bAs {
			t.Fatalf("Pi ambiguous budget %s expected 0 turns committed, got (%d,%d)->(%d,%d)", tc.name, bTot, bAs, aTot, aAs)
		}
	}

	// 2. Single-question cap 1 -> 1 packet, 2nd blocked, 0 assistant turns committed.
	hits.Store(0)
	uaMu.Lock()
	userAgents = nil
	uaMu.Unlock()
	sidQ1 := newSession("pi_s_qcap1")
	_, bAsstQ1 := countAssistantTurns(t, st, sidQ1)
	resQ1 := postW9ChatStream(t, srv.URL,
		map[string]any{"sessionId": sidQ1, "content": "查一下北境徽章", "model": "mock-model"},
		map[string][]string{
			headerW9EvalToken:  {evalToken},
			headerW9EvalGroup:  {string(agent.RecallGroupD)},
			headerW9EvalBudget: {`{"caps":{"max_question_http_attempts":1}}`},
		},
	)
	if resQ1.StatusCode != http.StatusOK || resQ1.HasDone || !resQ1.HasError || hits.Load() != 1 {
		t.Fatalf("Pi single cap 1 expected SSE error + 1 packet, got status=%d done=%v err=%v hits=%d", resQ1.StatusCode, resQ1.HasDone, resQ1.HasError, hits.Load())
	}
	assertPiUA(t)
	_, aAsstQ1 := countAssistantTurns(t, st, sidQ1)
	if aAsstQ1 != bAsstQ1 {
		t.Fatalf("Pi single cap 1 expected 0 assistant turns committed, got %d -> %d", bAsstQ1, aAsstQ1)
	}

	// 3. Batch cap 2 shared across Q1/Q2, isolated from batch B.
	sidBatch := newSession("pi_s_batch")
	_, bAsstB := countAssistantTurns(t, st, sidBatch)
	hits.Store(0)
	bQ1 := postW9ChatStream(t, srv.URL,
		map[string]any{"sessionId": sidBatch, "content": "第一题：北境徽章", "model": "mock-model"},
		map[string][]string{
			headerW9EvalToken:  {evalToken},
			headerW9EvalGroup:  {string(agent.RecallGroupD)},
			headerW9EvalBudget: {`{"batch_id":"pi-batch-a","caps":{"max_batch_http_attempts":2}}`},
		},
	)
	if bQ1.StatusCode != http.StatusOK || !bQ1.HasDone || bQ1.HasError || hits.Load() != 2 {
		t.Fatalf("Pi batch Q1 expected done + 2 packets, got status=%d done=%v err=%v hits=%d", bQ1.StatusCode, bQ1.HasDone, bQ1.HasError, hits.Load())
	}
	hits.Store(0)
	bQ2 := postW9ChatStream(t, srv.URL,
		map[string]any{"sessionId": sidBatch, "content": "第二题：北境徽章", "model": "mock-model"},
		map[string][]string{
			headerW9EvalToken:  {evalToken},
			headerW9EvalGroup:  {string(agent.RecallGroupD)},
			headerW9EvalBudget: {`{"batch_id":"pi-batch-a","caps":{"max_batch_http_attempts":2}}`},
		},
	)
	if bQ2.StatusCode != http.StatusOK || bQ2.HasDone || !bQ2.HasError || hits.Load() != 0 {
		t.Fatalf("Pi batch Q2 expected SSE error + 0 packets, got status=%d done=%v err=%v hits=%d", bQ2.StatusCode, bQ2.HasDone, bQ2.HasError, hits.Load())
	}
	hits.Store(0)
	bQ3 := postW9ChatStream(t, srv.URL,
		map[string]any{"sessionId": sidBatch, "content": "新批次：北境徽章", "model": "mock-model"},
		map[string][]string{
			headerW9EvalToken:  {evalToken},
			headerW9EvalGroup:  {string(agent.RecallGroupD)},
			headerW9EvalBudget: {`{"batch_id":"pi-batch-b","caps":{"max_batch_http_attempts":2}}`},
		},
	)
	if bQ3.StatusCode != http.StatusOK || !bQ3.HasDone || bQ3.HasError || hits.Load() != 2 {
		t.Fatalf("Pi isolated batch-b expected done + 2 packets, got status=%d done=%v err=%v hits=%d", bQ3.StatusCode, bQ3.HasDone, bQ3.HasError, hits.Load())
	}
	_, aAsstB := countAssistantTurns(t, st, sidBatch)
	if aAsstB != bAsstB+2 {
		t.Fatalf("Pi batch expected 2 committed assistant turns (Q1+Q3), got %d -> %d", bAsstB, aAsstB)
	}

	// 4. Concurrent last-slot contention under bundled Pi.
	hits.Store(0)
	scriptMode.Store(1)
	const workers = 4
	raceSessions := make([]string, workers)
	beforeRaceAsst := make([]int, workers)
	for i := 0; i < workers; i++ {
		raceSessions[i] = newSession(fmt.Sprintf("pi_race_%d", i))
		_, beforeRaceAsst[i] = countAssistantTurns(t, st, raceSessions[i])
	}
	startCh := make(chan struct{})
	raceRes := make([]w9HTTPStreamResult, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			raceRes[idx] = postW9ChatStream(t, srv.URL,
				map[string]any{"sessionId": raceSessions[idx], "content": fmt.Sprintf("Pi并发-%d", idx), "model": "mock-model"},
				map[string][]string{
					headerW9EvalToken:  {evalToken},
					headerW9EvalGroup:  {string(agent.RecallGroupD)},
					headerW9EvalBudget: {`{"batch_id":"pi-race-1","caps":{"max_batch_http_attempts":1}}`},
				},
			)
		}(i)
	}
	close(startCh)
	wg.Wait()
	if got := hits.Load(); got != 1 {
		t.Fatalf("Pi concurrent contention expected 1 upstream packet, got %d", got)
	}
	assertPiUA(t)
	winners := 0
	for i, r := range raceRes {
		_, afterAsst := countAssistantTurns(t, st, raceSessions[i])
		deltaAsst := afterAsst - beforeRaceAsst[i]
		if r.HasDone && !r.HasError {
			winners++
			if deltaAsst != 1 {
				t.Fatalf("Pi winning worker %d expected 1 new committed assistant turn, got %d", i, deltaAsst)
			}
		} else if r.HasError && !r.HasDone {
			if deltaAsst != 0 {
				t.Fatalf("Pi blocked worker %d expected 0 new committed assistant turns, got %d", i, deltaAsst)
			}
		} else {
			t.Fatalf("Pi worker %d unexpected terminal state: done=%v err=%v", i, r.HasDone, r.HasError)
		}
	}
	if winners != 1 {
		t.Fatalf("Pi concurrent contention expected exactly 1 winner, got %d", winners)
	}
}

func TestNewHandlerCloseTerminatesPiRPCWorkerBeforeTempDirCleanup(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("MkdirAll data: %v", err)
	}
	pidFile := filepath.Join(tmp, "mock_pi_worker.pid")
	cwdFile := filepath.Join(tmp, "mock_pi_worker.cwd")

	mockJS := filepath.Join(tmp, "mock_pi.js")
	jsBody := `
const fs = require("node:fs");
const readline = require("node:readline");
fs.writeFileSync(process.env.MOCK_PI_PID_FILE, String(process.pid));
fs.writeFileSync(process.env.MOCK_PI_CWD_FILE, process.cwd());
const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
rl.on("line", (line) => {
  const s = line.trim();
  if (!s) return;
  let req;
  try { req = JSON.parse(s); } catch { return; }
  if (req.type === "get_available_models") {
    process.stdout.write(JSON.stringify({ id: req.id, type: "response", command: "get_available_models", success: true, data: { models: [] } }) + "\n");
  } else if (req.type === "get_state") {
    process.stdout.write(JSON.stringify({ id: req.id, type: "response", command: "get_state", success: true, data: {} }) + "\n");
  } else {
    process.stdout.write(JSON.stringify({ id: req.id, type: "response", command: req.type || "", success: true, data: {} }) + "\n");
  }
});
rl.on("close", () => {
  process.exit(0);
});
`
	if err := os.WriteFile(mockJS, []byte(jsBody), 0o644); err != nil {
		t.Fatalf("write mock_pi.js: %v", err)
	}

	var launcherPath string
	if runtime.GOOS == "windows" {
		launcherPath = filepath.Join(tmp, "mock_pi.cmd")
		cmdBody := fmt.Sprintf("@echo off\r\n\"%s\" \"%s\" %%*\r\n", nodeBin, mockJS)
		if err := os.WriteFile(launcherPath, []byte(cmdBody), 0o755); err != nil {
			t.Fatalf("write mock_pi.cmd: %v", err)
		}
	} else {
		launcherPath = filepath.Join(tmp, "mock_pi.sh")
		shBody := fmt.Sprintf("#!/bin/sh\nexec %q %q \"$@\"\n", nodeBin, mockJS)
		if err := os.WriteFile(launcherPath, []byte(shBody), 0o755); err != nil {
			t.Fatalf("write mock_pi.sh: %v", err)
		}
	}

	t.Setenv("PI_TAVERN_PI_RUNTIME", "")
	t.Setenv("PI_TAVERN_PI_BIN", launcherPath)
	t.Setenv("MOCK_PI_PID_FILE", pidFile)
	t.Setenv("MOCK_PI_CWD_FILE", cwdFile)

	st, err := store.Open(filepath.Join(dataDir, "close_test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	handler := NewHandlerWithOptions(st, Options{
		DataDir:               dataDir,
		AllowLoopbackUpstream: true,
	})
	srv := httptest.NewServer(handler)

	// Trigger Pi RPC worker spawn via /api/pi/models.
	resp, err := http.Get(srv.URL + "/api/pi/models")
	if err != nil {
		srv.Close()
		t.Fatalf("GET /api/pi/models: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		srv.Close()
		t.Fatalf("GET /api/pi/models status=%d", resp.StatusCode)
	}

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		srv.Close()
		t.Fatalf("expected mock Pi worker to write PID file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || pid <= 0 {
		srv.Close()
		t.Fatalf("invalid worker PID %q: %v", string(rawPID), err)
	}
	t.Cleanup(func() {
		if p, pErr := os.FindProcess(pid); pErr == nil {
			_ = p.Kill()
		}
	})

	rawCWD, err := os.ReadFile(cwdFile)
	if err != nil {
		srv.Close()
		t.Fatalf("expected mock Pi worker to write CWD file: %v", err)
	}
	expectedCWD := filepath.Join(dataDir, "pi-rpc-cwd")
	if filepath.Clean(strings.TrimSpace(string(rawCWD))) != filepath.Clean(expectedCWD) {
		srv.Close()
		t.Fatalf("worker cwd=%q, want %q", strings.TrimSpace(string(rawCWD)), expectedCWD)
	}

	// Shut down HTTP server and handler in the exact teardown order.
	srv.Close()
	closer, ok := handler.(io.Closer)
	if !ok {
		t.Fatalf("expected NewHandlerWithOptions to implement io.Closer")
	}
	if err := closer.Close(); err != nil {
		t.Fatalf("handler.Close(): %v", err)
	}

	// After handler.Close() returns, the Pi worker process holding pi-rpc-cwd
	// MUST already have exited and been reaped.
	if runtime.GOOS != "windows" {
		if exec.Command("kill", "-0", strconv.Itoa(pid)).Run() == nil {
			t.Fatalf("Pi RPC worker PID %d is still alive after srv.Close() + handler.Close() (would lock %s on Windows)", pid, expectedCWD)
		}
	}
	if err := os.Remove(expectedCWD); err != nil {
		t.Fatalf("expected %s to be removable immediately after handler.Close(): %v", expectedCWD, err)
	}
}
