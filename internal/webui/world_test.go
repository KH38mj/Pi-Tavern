package webui

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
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
	letter := command(scope, "letter.left", "密信", 0)
	for _, raw := range []string{letter + `{}`, strings.Replace(letter, "{", `{"candidateId":"PRIVATE",`, 1), strings.Replace(letter, `"密信"`, `null`, 1), command(scope, "item.changed", "a", 0), command(scope, "clock.advance", "", 525601), command(scope, "task.scheduled", "bad/key", 5), command(scope, "other", "a", 1)} {
		post(raw, 400, true)
	}
	post(letter, 403, false)
	post(strings.Replace(letter, f.sid, f.otherSID, 1), 409, true)
	out := post(letter, 200, true)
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
