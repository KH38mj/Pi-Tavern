package webui

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestTurnDiagnosticsPrivacy(t *testing.T) {
	f := newMessageStateFixture(t)
	tx, err := f.st.BeginTurnTransaction(f.ctx, f.sid, "send", []string{"PRIVATE_BINDING"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.RevokeTurnTransaction(f.ctx, tx.RunID, "PRIVATE_REASON"); err != nil {
		t.Fatal(err)
	}
	get := func(path string, code int) string {
		t.Helper()
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, httptest.NewRequest("GET", "/api/turn/"+path, nil))
		if w.Code != code {
			t.Errorf("%s: %d want %d", path, w.Code, code)
		}
		return w.Body.String()
	}
	for _, path := range []string{"audit", "transactions"} {
		get(path, 400)
		get(path+"?sessionId=%20", 400)
		if strings.Contains(get(path+"?sessionId="+url.QueryEscape(f.otherSID), 200), tx.RunID) {
			t.Error("cross-session result")
		}
	}
	audit := get("audit?sessionId="+url.QueryEscape(f.sid), 200)
	if strings.Contains(audit, "PRIVATE_") || !strings.Contains(audit, tx.RunID) {
		t.Fatal("unsafe or missing audit")
	}
	body := get("transactions?sessionId="+url.QueryEscape(f.sid), 200)
	if !strings.Contains(body, tx.RunID) || !strings.Contains(body, `"status":"revoked"`) {
		t.Fatal("missing status or run")
	}
	for _, bad := range []string{"PRIVATE_", "baseVarsJson", "baseWiStateJson", "allowedTools", "reason"} {
		if strings.Contains(body, bad) {
			t.Errorf("exposed %s", bad)
		}
	}
}
