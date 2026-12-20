package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
