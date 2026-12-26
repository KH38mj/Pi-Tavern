package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestThinkingEffortAtOpenAIEndpoints(t *testing.T) {
	for _, responses := range []bool{false, true} {
		for _, tt := range []struct{ level, want string }{
			{"low", "low"}, {"high", "high"}, {"minimal", "minimal"}, {"xhigh", "xhigh"}, {"max", "max"}, {"off", "none"}, {"", ""},
		} {
			got := make(chan map[string]any, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				got <- body
				w.Header().Set("Content-Type", "text/event-stream")
				if responses {
					w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"))
					return
				}
				w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
			}))
			eng := newLoopbackTestEngine(nil)
			call := eng.streamOpenAIOnce
			if responses {
				call = eng.streamOpenAIResponsesOnce
			}
			_, _, _, err := call(context.Background(), store.AppSettings{BaseURL: srv.URL, ThinkingLevel: tt.level}, "team/gpt-6.3-astra", []chatMsg{{Role: "user", Content: "test"}}, false, func(string) {}, nil)
			srv.Close()
			if err != nil {
				t.Fatal(err)
			}
			body := <-got
			field, other := "reasoning_effort", "reasoning"
			if responses {
				field, other = other, field
			}
			effort, exists := body[field]
			if responses && exists {
				effort = effort.(map[string]any)["effort"]
			}
			if _, leak := body[other]; leak || (tt.want == "" && exists) || (tt.want != "" && effort != tt.want) {
				t.Errorf("responses=%v level=%q got %v", responses, tt.level, body)
			}
		}
	}
}
