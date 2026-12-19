package agent

import (
	"strings"
	"testing"
)

func TestPresetRequestProcessorAwaitsAsyncFunctionResult(t *testing.T) {
	proc, err := newPresetRequestProcessor(`async ({ request }) => { request.messages.push({ role: "system", content: "ASYNC_INJECTED" }); return request; };`)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	next, changed, err := proc.Process([]chatMsg{{Role: "user", Content: "hi"}}, "m", "u", "c", "s", nil)
	if err != nil || !changed || len(next) != 2 || !strings.Contains(next[1].Content, "ASYNC_INJECTED") {
		t.Fatalf("async request hook not applied: next=%+v changed=%v err=%v", next, changed, err)
	}
}
