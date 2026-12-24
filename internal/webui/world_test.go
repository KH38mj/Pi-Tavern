package webui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestWorldDesktop(t *testing.T) {
	f := newMessageStateFixture(t)
	post := func(raw string, code int, auth bool) map[string]any {
		t.Helper()
		op := f.op
		if !auth {
			op = nil
		}
		r := operatorRequest(op, "POST", "/api/sessions/world")
		r.Body = io.NopCloser(strings.NewReader(raw))
		r.ContentLength = int64(len(raw))
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		var out map[string]any
		if w.Code != code || json.Unmarshal(w.Body.Bytes(), &out) != nil || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("expected %d got %d", code, w.Code)
		}
		for _, s := range []string{f.page.CandidateID, "开场", "operationId", "candidateId", "SelectionEpoch", "coins", "PRIVATE"} {
			if strings.Contains(w.Body.String(), s) {
				t.Fatal("unexpected raw field")
			}
		}
		return out
	}
	status := `{"action":"status","sessionId":"` + f.sid + `"}`
	post(status, 403, false)
	post(strings.Replace(status, "{", `{"action":"status",`, 1), 400, true)
	scope := post(status, 200, true)["scope"].(string)
	command := func(s, rule, name string, n int) string {
		return fmt.Sprintf(`{"action":"apply","sessionId":%q,"scope":%q,"rule":%q,"subject":%q,"amount":%d}`, f.sid, s, rule, name, n)
	}
	if post(status, 200, true)["scope"] != scope {
		t.Error("repeat status invalidated unchanged scope")
	}
	letter := command(scope, "letter.left", "密信", 0)
	for _, raw := range []string{letter + `{}`, strings.Replace(letter, "{", `{"candidateId":"PRIVATE",`, 1), strings.Replace(letter, `"密信"`, `null`, 1), command(scope, "item.changed", "a", 0), command(scope, "clock.advance", "", 525601), command(scope, "task.scheduled", "bad/key", 5), command(scope, "other", "a", 1)} {
		post(raw, 400, true)
	}
	post(letter, 403, false)
	post(strings.Replace(letter, f.sid, f.otherSID, 1), 409, true)
	out := post(letter, 200, true)
	if post(status, 200, true)["scope"] != out["scope"] {
		t.Error("status discarded committed scope")
	}
	post(letter, 200, true)
	post(command(scope, "clock.advance", "", 60), 409, true)
	out = post(command(out["scope"].(string), "clock.advance", "", 4320), 200, true)
	if out["minute"] != float64(4320) || out["version"] != float64(2) {
		t.Fatal("bad clock or duplicate")
	}
	events := out["recent"].([]any)
	if len(events) != 3 || events[1].(map[string]any)["rule"] != "letter.delivered" || events[1].(map[string]any)["minute"] != float64(2880) {
		t.Fatal("bad settlement")
	}
	post(command(out["scope"].(string), "letter.returned", "密信", 0), 409, true)
	for i := 0; i < 14; i++ {
		s := post(status, 200, true)["scope"].(string)
		out = post(command(s, "item.changed", "邮票", 1), 200, true)
	}
	if len(out["recent"].([]any)) != 12 {
		t.Fatal("unbounded history")
	}
	for _, idx := range []int{1, 0} {
		if _, err := f.st.SwitchTurnSwipe(f.ctx, f.turnID, idx); err != nil {
			t.Fatal(err)
		}
		if idx == 1 {
			alt := post(status, 200, true)
			if len(alt["recent"].([]any)) != 0 || len(alt["jobs"].([]any)) != 0 {
				t.Fatal("sibling leaked")
			}
			out = alt
		}
	}
	post(command(out["scope"].(string), "clock.advance", "", 60), 409, true)
}

// Emulate losing the HTTP request immediately after the write commits.
type cancelOnCommit struct {
	*store.Store
	cancel context.CancelFunc
}

func (s cancelOnCommit) ApplyWorldView(ctx context.Context, w store.WorldWrite) (store.WorldView, error) {
	v, err := s.Store.ApplyWorldView(ctx, w)
	s.cancel()
	return v, err
}
func TestWorldCommitSurvivesLostResponse(t *testing.T) {
	f := newMessageStateFixture(t)
	r := operatorRequest(f.op, "POST", "/api/sessions/world")
	var c worldChannel
	status := worldRequest{Action: "status", SessionID: f.sid}
	out, _ := c.run(r, f.st, status)
	q := worldRequest{Action: "apply", SessionID: f.sid, Scope: out["scope"].(string), Rule: "clock.advance", Amount: 17}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	committed, _ := c.run(r.WithContext(ctx), cancelOnCommit{f.st, cancel}, q)
	if ctx.Err() == nil || committed["minute"] != int64(17) || committed["version"] != int64(1) {
		t.Fatal("lost commit evidence")
	}
	for _, query := range []worldRequest{status, q, q} {
		again, _ := c.run(r, f.st, query)
		if again["minute"] != int64(17) || again["version"] != int64(1) || again["scope"] != committed["scope"] {
			t.Fatal("missing or repeated commit")
		}
	}
}
