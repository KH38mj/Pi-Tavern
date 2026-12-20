package pirpc

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) Close() error { return nil }

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *lockedBuffer) lines() []map[string]any {
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(l.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

func newUIState(cb func(ExtensionUIRequest) (ExtensionUIResponse, bool)) (*Client, *lockedBuffer) {
	buf := &lockedBuffer{}
	c := &Client{stdin: buf, turnGen: 1, uiPending: map[string]uint64{}, streamActive: true}
	c.streamCB.OnExtensionUIRequest = cb
	return c, buf
}

func waitForLines(t *testing.T, buf *lockedBuffer, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		lines := buf.lines()
		if len(lines) >= n {
			return lines
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d ui responses; got %d: %q", n, len(lines), buf.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestExtensionUIDialogResponses(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	strPtr := func(v string) *string { return &v }
	cases := []struct {
		name string
		req  ExtensionUIRequest
		resp ExtensionUIResponse
		ok   bool
		want map[string]any
	}{
		{"select accepted", ExtensionUIRequest{ID: "ui-1", Method: "select", Title: "pick", Options: []string{"Allow", "Block"}}, ExtensionUIResponse{Value: strPtr("Allow")}, true, map[string]any{"type": "extension_ui_response", "id": "ui-1", "value": "Allow"}},
		{"confirm accepted", ExtensionUIRequest{ID: "ui-2", Method: "confirm", Message: "sure?"}, ExtensionUIResponse{Confirmed: boolPtr(true)}, true, map[string]any{"type": "extension_ui_response", "id": "ui-2", "confirmed": true}},
		{"confirm declined", ExtensionUIRequest{ID: "ui-3", Method: "confirm"}, ExtensionUIResponse{Confirmed: boolPtr(false)}, true, map[string]any{"type": "extension_ui_response", "id": "ui-3", "confirmed": false}},
		{"input accepted", ExtensionUIRequest{ID: "ui-4", Method: "input", Placeholder: "name"}, ExtensionUIResponse{Value: strPtr("生姜")}, true, map[string]any{"type": "extension_ui_response", "id": "ui-4", "value": "生姜"}},
		{"editor accepted", ExtensionUIRequest{ID: "ui-5", Method: "editor", Prefill: "line"}, ExtensionUIResponse{Value: strPtr("edited")}, true, map[string]any{"type": "extension_ui_response", "id": "ui-5", "value": "edited"}},
		{"dialog cancelled", ExtensionUIRequest{ID: "ui-6", Method: "select"}, ExtensionUIResponse{Cancelled: true}, true, map[string]any{"type": "extension_ui_response", "id": "ui-6", "cancelled": true}},
		{"callback rejects", ExtensionUIRequest{ID: "ui-7", Method: "input"}, ExtensionUIResponse{}, false, map[string]any{"type": "extension_ui_response", "id": "ui-7", "cancelled": true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotReq := make(chan ExtensionUIRequest, 1)
			c, buf := newUIState(func(req ExtensionUIRequest) (ExtensionUIResponse, bool) {
				gotReq <- req
				return tc.resp, tc.ok
			})
			c.handleExtensionUIRequest(tc.req)
			select {
			case req := <-gotReq:
				if req.ID != tc.req.ID || req.Method != tc.req.Method {
					t.Fatalf("callback got wrong request: %+v", req)
				}
			case <-time.After(time.Second):
				t.Fatal("callback was not invoked")
			}
			lines := waitForLines(t, buf, 1)
			if len(lines) != 1 {
				t.Fatalf("expected exactly one reply, got %v", lines)
			}
			for k, v := range tc.want {
				if got := lines[0][k]; got != v {
					t.Fatalf("field %s = %v, want %v; full=%v", k, got, v, lines[0])
				}
			}
			if _, has := lines[0]["cancelled"]; has && tc.name != "dialog cancelled" && tc.name != "callback rejects" {
				t.Fatalf("unexpected cancelled flag: %v", lines[0])
			}
		})
	}
}

func TestExtensionUINilCallbackCancelsWithoutBlocking(t *testing.T) {
	c, buf := newUIState(nil)
	c.handleExtensionUIRequest(ExtensionUIRequest{ID: "ui-nil", Method: "confirm", Title: "block?"})
	lines := waitForLines(t, buf, 1)
	if lines[0]["cancelled"] != true || lines[0]["id"] != "ui-nil" {
		t.Fatalf("unexpected auto-cancel: %v", lines[0])
	}
}

func TestExtensionUINotifyIsFireAndForgetAndNonBlocking(t *testing.T) {
	got := make(chan ExtensionUIRequest, 1)
	release := make(chan struct{})
	c, buf := newUIState(func(req ExtensionUIRequest) (ExtensionUIResponse, bool) {
		got <- req
		<-release
		return ExtensionUIResponse{}, false
	})
	done := make(chan struct{})
	go func() {
		c.handleExtensionUIRequest(ExtensionUIRequest{ID: "n1", Method: "notify", Message: "hi", NotifyType: "info"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("notify handling blocked the caller")
	}
	select {
	case req := <-got:
		if req.Method != "notify" || req.Message != "hi" {
			t.Fatalf("unexpected notify request: %+v", req)
		}
	case <-time.After(time.Second):
		t.Fatal("notify callback not invoked")
	}
	if len(buf.lines()) != 0 {
		t.Fatalf("notify must not produce a response: %v", buf.lines())
	}
	close(release)
}

func TestExtensionUIStaleResponseRejectedAfterTurnSwitch(t *testing.T) {
	got := make(chan struct{}, 1)
	release := make(chan ExtensionUIResponse, 1)
	c, buf := newUIState(func(req ExtensionUIRequest) (ExtensionUIResponse, bool) {
		got <- struct{}{}
		return <-release, true
	})
	c.handleExtensionUIRequest(ExtensionUIRequest{ID: "ui-stale", Method: "input", Title: "value"})
	<-got

	// Simulate end-of-turn cleanup: the generation changes and pending entries vanish.
	c.turnMu.Lock()
	c.turnGen++
	for id := range c.uiPending {
		delete(c.uiPending, id)
	}
	c.turnMu.Unlock()

	value := "late"
	release <- ExtensionUIResponse{Value: &value}
	time.Sleep(100 * time.Millisecond)
	if len(buf.lines()) != 0 {
		t.Fatalf("stale response must not be written: %q", buf.String())
	}
}

func TestExtensionUITurnCleanupCancelsOutstandingDialogs(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	c, buf := newUIState(func(req ExtensionUIRequest) (ExtensionUIResponse, bool) {
		<-release
		return ExtensionUIResponse{}, true
	})
	c.handleExtensionUIRequest(ExtensionUIRequest{ID: "ui-pending-1", Method: "select"})
	c.handleExtensionUIRequest(ExtensionUIRequest{ID: "ui-pending-2", Method: "confirm"})

	c.turnMu.Lock()
	ids := make([]string, 0, len(c.uiPending))
	for id := range c.uiPending {
		ids = append(ids, id)
		delete(c.uiPending, id)
	}
	c.turnMu.Unlock()
	c.cancelExtensionUIDialogs(ids)
	lines := waitForLines(t, buf, 2)
	for _, line := range lines {
		if line["cancelled"] != true {
			t.Fatalf("expected cancelled response: %v", line)
		}
	}
	once.Do(func() { close(release) })
}

func TestExtensionUIDialogTimeoutRejectsLateAnswer(t *testing.T) {
	c, buf := newUIState(func(req ExtensionUIRequest) (ExtensionUIResponse, bool) {
		time.Sleep(150 * time.Millisecond)
		v := "late"
		return ExtensionUIResponse{Value: &v}, true
	})
	c.handleExtensionUIRequest(ExtensionUIRequest{ID: "ui-timeout", Method: "select", Options: []string{"A"}, Timeout: 40})
	time.Sleep(120 * time.Millisecond)
	if len(buf.lines()) != 0 {
		t.Fatalf("answer arriving after the dialog timeout must not be written: %q", buf.String())
	}
}
