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

// Review regression: a truncated SSE stream without [DONE] or finish_reason
// must be an error, not a successful reply commit.
func TestReviewTruncatedOpenAIStreamIsRejected(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial only\"},\"finish_reason\":null}]}\n\n")
	}))
	defer upstream.Close()
	e := newLoopbackTestEngine(nil)
	cfg := store.DefaultAppSettings()
	cfg.BaseURL = upstream.URL + "/v1"
	cfg.APIKey = "fixture"
	calls, _, _, err := e.streamOpenAIOnce(context.Background(), cfg, "sample", []chatMsg{{Role: "user", Content: "hi"}}, false, func(string) {}, nil)
	if err == nil {
		t.Fatalf("expected truncated stream error, got calls=%+v", calls)
	}
	if !strings.Contains(err.Error(), "意外结束") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestReviewOpenAIStreamTerminationMarkersAccepted(t *testing.T) {
	cases := []struct{ name, payload string }{
		{"DONE", "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\ndata: [DONE]\n\n"},
		{"finish_reason", "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, tc.payload)
			}))
			defer upstream.Close()
			e := newLoopbackTestEngine(nil)
			cfg := store.DefaultAppSettings()
			cfg.BaseURL = upstream.URL + "/v1"
			cfg.APIKey = "fixture"
			var got strings.Builder
			_, _, _, err := e.streamOpenAIOnce(context.Background(), cfg, "sample", []chatMsg{{Role: "user", Content: "hi"}}, false, func(s string) { got.WriteString(s) }, nil)
			if err != nil {
				t.Fatalf("valid termination rejected: %v", err)
			}
			if got.String() != "ok" {
				t.Fatalf("delta mismatch: %q", got.String())
			}
		})
	}
}
