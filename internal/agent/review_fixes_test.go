package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestReviewDirectSSEErrorFrameBeatsDone(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		want string
		body string
		run  func(*Engine, store.AppSettings) error
	}{
		{
			name: "openai",
			want: "boom",
			body: "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n" +
				"event: error\ndata: {\"error\":{\"message\":\"upstream boom\"}}\n\n" +
				"data: [DONE]\n\n",
			run: func(e *Engine, cfg store.AppSettings) error {
				_, _, _, err := e.streamOpenAIOnce(ctx, cfg, "m", []chatMsg{{Role: "user", Content: "hi"}}, false, func(string) {}, nil)
				return err
			},
		},
		{
			name: "openai-error-field",
			want: "bad key",
			body: "data: {\"error\":{\"message\":\"bad key\"}}\n\n" +
				"data: [DONE]\n\n",
			run: func(e *Engine, cfg store.AppSettings) error {
				_, _, _, err := e.streamOpenAIOnce(ctx, cfg, "m", []chatMsg{{Role: "user", Content: "hi"}}, false, func(string) {}, nil)
				return err
			},
		},
		{
			name: "gemini",
			want: "boom",
			body: "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"partial\"}]}}]}\n\n" +
				"data: {\"error\":{\"message\":\"gemini boom\"}}\n\n" +
				"data: [DONE]\n\n",
			run: func(e *Engine, cfg store.AppSettings) error {
				_, _, _, err := e.streamGeminiOnce(ctx, cfg, "m", []chatMsg{{Role: "user", Content: "hi"}}, false, func(string) {}, nil)
				return err
			},
		},
		{
			name: "responses",
			want: "boom",
			body: "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n" +
				"event: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"responses boom\"}}\n\n" +
				"data: [DONE]\n\n",
			run: func(e *Engine, cfg store.AppSettings) error {
				_, _, _, err := e.streamOpenAIResponsesOnce(ctx, cfg, "m", []chatMsg{{Role: "user", Content: "hi"}}, false, func(string) {}, nil)
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			e := &Engine{httpClient: &http.Client{}}
			cfg := store.AppSettings{BaseURL: srv.URL, APIKey: "sk-test", ProviderType: "openai"}
			if tc.name == "gemini" {
				cfg.ProviderType = "gemini"
			}
			err := tc.run(e, cfg)
			if err == nil {
				t.Fatal("expected error frame to fail the stream even when [DONE] follows")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected upstream error text, got %v", err)
			}
		})
	}
}

func TestReviewStreamTerminalSuccessAndTruncation(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name       string
		provider   string
		body       string
		wantErr    string
		wantCalls  int
		wantOutput string
	}{
		{
			name:       "gemini-stop-success",
			provider:   "gemini",
			body:       "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"完整回复\"}]},\"finishReason\":\"STOP\"}]}\n\n",
			wantOutput: "完整回复",
		},
		{
			name:       "gemini-stop-with-tool-success",
			provider:   "gemini",
			body:       "data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"memory_store\",\"args\":{\"action\":\"lookup\"}}}]},\"finishReason\":\"STOP\"}]}\n\n",
			wantCalls:  1,
			wantOutput: "",
		},
		{
			name:     "gemini-eof-without-finish-reason",
			provider: "gemini",
			body:     "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"半截\"}]}}]}\n\n",
			wantErr:  "Gemini",
		},
		{
			name:     "gemini-max-tokens-incomplete",
			provider: "gemini",
			body:     "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"半截\"}]},\"finishReason\":\"MAX_TOKENS\"}]}\n\n",
			wantErr:  "MAX_TOKENS",
		},
		{
			name:     "gemini-safety-explicit-failure",
			provider: "gemini",
			body:     "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"半截\"}]},\"finishReason\":\"SAFETY\"}]}\n\n",
			wantErr:  "SAFETY",
		},
		{
			name:       "responses-completed-success",
			provider:   "openai",
			body:       "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"完整回复\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":5,\"input_tokens_details\":{\"cached_tokens\":2}}}}\n\n",
			wantOutput: "完整回复",
		},
		{
			name:       "responses-completed-with-tool-success",
			provider:   "openai",
			body:       "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"memory_store\",\"arguments\":\"{\\\"action\\\":\\\"lookup\\\"}\"}}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n",
			wantCalls:  1,
			wantOutput: "",
		},
		{
			name:     "responses-eof-without-completed",
			provider: "openai",
			body:     "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"半截\"}\n\n",
			wantErr:  "response.completed",
		},
		{
			name:     "responses-done-is-not-completed",
			provider: "openai",
			body:     "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"半截\"}\n\ndata: [DONE]\n\n",
			wantErr:  "response.completed",
		},
		{
			name:     "responses-incomplete",
			provider: "openai",
			body:     "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"半截\"}\n\nevent: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}\n\n",
			wantErr:  "max_output_tokens",
		},
		{
			name:     "responses-failed",
			provider: "openai",
			body:     "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"半截\"}\n\nevent: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"message\":\"upstream failed\"}}}\n\n",
			wantErr:  "upstream failed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, tc.body)
			}))
			defer upstream.Close()
			e := &Engine{httpClient: &http.Client{}}
			cfg := store.AppSettings{BaseURL: upstream.URL, APIKey: "fixture", ProviderType: tc.provider}
			var got strings.Builder
			var calls []toolCall
			var err error
			if tc.provider == "gemini" {
				calls, _, _, err = e.streamGeminiOnce(ctx, cfg, "m", []chatMsg{{Role: "user", Content: "hi"}}, true, func(s string) { got.WriteString(s) }, nil)
			} else {
				calls, _, _, err = e.streamOpenAIResponsesOnce(ctx, cfg, "m", []chatMsg{{Role: "user", Content: "hi"}}, true, func(s string) { got.WriteString(s) }, nil)
			}
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("valid terminal rejected: %v", err)
				}
				if got.String() != tc.wantOutput {
					t.Fatalf("output %q want %q", got.String(), tc.wantOutput)
				}
				if len(calls) != tc.wantCalls {
					t.Fatalf("calls=%d want %d", len(calls), tc.wantCalls)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected stream terminal error containing %q, calls=%+v", tc.wantErr, calls)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q missing %q", err.Error(), tc.wantErr)
			}
			if len(calls) != 0 {
				t.Fatalf("failed terminal must not return executable tool calls: %+v", calls)
			}
		})
	}
}

func TestReviewChatCompletionsFinishReasonTerminal(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name        string
		contentType string
		body        string
		wantErr     string
		wantOutput  string
		wantCalls   int
	}{
		{
			name:        "sse-stop-with-done",
			contentType: "text/event-stream",
			body: "data: {\"choices\":[{\"delta\":{\"content\":\"完整回复\"},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
			wantOutput: "完整回复",
		},
		{
			name:        "sse-tool-calls-with-done",
			contentType: "text/event-stream",
			body: "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"memory_store\",\"arguments\":\"{\\\"action\\\":\\\"lookup\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n" +
				"data: [DONE]\n\n",
			wantCalls: 1,
		},
		{
			name:        "sse-done-only-compat",
			contentType: "text/event-stream",
			body:        "data: {\"choices\":[{\"delta\":{\"content\":\"兼容完成\"}}]}\n\ndata: [DONE]\n\n",
			wantOutput:  "兼容完成",
		},
		{
			name:        "sse-stop-only-compat",
			contentType: "text/event-stream",
			body:        "data: {\"choices\":[{\"delta\":{\"content\":\"仅终态\"},\"finish_reason\":\"stop\"}]}\n\n",
			wantOutput:  "仅终态",
		},
		{
			name:        "sse-length-beats-done",
			contentType: "text/event-stream",
			body: "data: {\"choices\":[{\"delta\":{\"content\":\"半截\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"length\"}]}\n\n" +
				"data: [DONE]\n\n",
			wantErr: "length",
		},
		{
			name:        "sse-content-filter-beats-done",
			contentType: "text/event-stream",
			body: "data: {\"choices\":[{\"delta\":{\"content\":\"半截\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"content_filter\"}]}\n\n" +
				"data: [DONE]\n\n",
			wantErr: "content_filter",
		},
		{
			name:        "sse-length-tool-calls-never-returned",
			contentType: "text/event-stream",
			body: "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"update_vars\",\"arguments\":\"{\\\"patch\\\":{\\\"credits\\\":999}}\"}}]},\"finish_reason\":\"length\"}]}\n\n" +
				"data: [DONE]\n\n",
			wantErr: "length",
		},
		{
			name:        "sse-unknown-reason-fails",
			contentType: "text/event-stream",
			body: "data: {\"choices\":[{\"delta\":{\"content\":\"半截\"},\"finish_reason\":\"other_reason\"}]}\n\n" +
				"data: [DONE]\n\n",
			wantErr: "other_reason",
		},
		{
			name:        "nonstream-stop-success",
			contentType: "application/json",
			body:        `{"choices":[{"message":{"content":"非流成功"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3}}`,
			wantOutput:  "非流成功",
		},
		{
			name:        "nonstream-length-fails",
			contentType: "application/json",
			body:        `{"choices":[{"message":{"content":"半截非流"},"finish_reason":"length"}]}`,
			wantErr:     "length",
		},
		{
			name:        "nonstream-content-filter-fails",
			contentType: "application/json",
			body:        `{"choices":[{"message":{"content":"半截非流"},"finish_reason":"content_filter"}]}`,
			wantErr:     "content_filter",
		},
		{
			name:        "nonstream-missing-finish-reason-fails",
			contentType: "application/json",
			body:        `{"choices":[{"message":{"content":"半截非流"}}]}`,
			wantErr:     "finish_reason",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				fmt.Fprint(w, tc.body)
			}))
			defer upstream.Close()
			e := &Engine{httpClient: &http.Client{}}
			cfg := store.AppSettings{BaseURL: upstream.URL, APIKey: "fixture", ProviderType: "openai"}
			var got strings.Builder
			calls, _, _, err := e.streamOpenAIOnce(ctx, cfg, "m", []chatMsg{{Role: "user", Content: "hi"}}, true, func(s string) { got.WriteString(s) }, nil)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, calls=%+v output=%q", tc.wantErr, calls, got.String())
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %q missing %q", err.Error(), tc.wantErr)
				}
				if len(calls) != 0 {
					t.Fatalf("failed terminal must not return executable tool calls: %+v", calls)
				}
				return
			}
			if err != nil {
				t.Fatalf("valid terminal rejected: %v", err)
			}
			if got.String() != tc.wantOutput {
				t.Fatalf("output %q want %q", got.String(), tc.wantOutput)
			}
			if len(calls) != tc.wantCalls {
				t.Fatalf("calls=%d want %d", len(calls), tc.wantCalls)
			}
		})
	}
}

func TestReviewManagedPiResolvesOpaqueModelKey(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "pi-opaque.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{"name": "命名空间验收卡", "description": "合成角色", "first_mes": "你好"},
	})
	cardPath := filepath.Join(tmp, "pi-opaque-card.json")
	if err := os.WriteFile(cardPath, cardBytes, 0644); err != nil {
		t.Fatal(err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(st)
	fake := pirpc.NewFakeRuntime()
	var gotModels []string
	fake.RunTurnFn = func(turnCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
		gotModels = append(gotModels, req.Model)
		return pirpc.TurnResult{FinalText: "ok", ActiveModel: req.Model}, nil
	}
	eng.SetRuntime(fake)
	makeSession := func(id string) {
		s, err := st.CreateSession(ctx, id, summaries[0].ID, "命名空间", "你好", `{"credits":1}`)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.AppendTurn(ctx, s.ID, "user", "发消息", ""); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode: "pi_rpc", ProviderType: "openai", BaseURL: "https://ns.example/v1", APIKey: "SYNTH",
		DefaultModel: "team-qa/model-a", Models: []string{"team-qa/model-a", "other/ns/model-b"},
		ModelsSource: "upstream", UserName: "玩家", Temperature: 0.7,
	}); err != nil {
		t.Fatal(err)
	}
	makeSession("s_opaque_default")
	if err := eng.RunTurn(ctx, "s_opaque_default", "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("opaque default run: %v", err)
	}
	if err := eng.RunTurn(ctx, "s_opaque_default", "other/ns/model-b", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("opaque override run: %v", err)
	}
	if len(gotModels) != 2 || gotModels[0] != "tavern/team-qa/model-a" || gotModels[1] != "tavern/other/ns/model-b" {
		t.Fatalf("managed Pi model keys = %v", gotModels)
	}

	if _, err := st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode: "pi_rpc", ProviderType: "openai", BaseURL: "https://legacy.example/v1", APIKey: "SYNTH",
		DefaultModel: "qa/sample", Models: []string{"qa/sample"},
		UserName: "玩家", Temperature: 0.7,
	}); err != nil {
		t.Fatal(err)
	}
	makeSession("s_legacy_model")
	if err := eng.RunTurn(ctx, "s_legacy_model", "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("legacy model run: %v", err)
	}
	if gotModels[len(gotModels)-1] != "qa/sample" {
		t.Fatalf("legacy explicit provider/model changed: %v", gotModels)
	}
}

func TestReviewChatFinishReasonFailureNotOverwrittenByLaterStop(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "length-then-stop",
			body: "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"},\"finish_reason\":null}]}\n\n" +
				"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"length\"}]}\n\n" +
				"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
			want: "length",
		},
		{
			name: "content-filter-then-stop",
			body: "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"},\"finish_reason\":\"content_filter\"}]}\n\n" +
				"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
			want: "content_filter",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, tc.body)
			}))
			defer upstream.Close()
			e := &Engine{httpClient: &http.Client{}}
			cfg := store.DefaultAppSettings()
			cfg.BaseURL = upstream.URL + "/v1"
			cfg.APIKey = "fixture"
			var got strings.Builder
			_, _, _, err := e.streamOpenAIOnce(context.Background(), cfg, "sample", []chatMsg{{Role: "user", Content: "hi"}}, false, func(s string) { got.WriteString(s) }, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected terminal failure %q preserved, got err=%v", tc.want, err)
			}
		})
	}
}
