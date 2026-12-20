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
