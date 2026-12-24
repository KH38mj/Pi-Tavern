package store

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditDetailAllowsOnlyCanonicalCommitSummary(t *testing.T) {
	valid := []string{
		"turn_id=1 ops=0",
		"turn_id=42 ops=7",
		"turn_id=9223372036854775807 ops=0",
		"turn_id=1 ops=9223372036854775807",
	}
	for _, detail := range valid {
		if got := auditDetail("commit", detail); got != detail {
			t.Errorf("commit %q => %q, want kept", detail, got)
		}
		if got := (TurnAudit{Action: "commit", Detail: detail}).public().Detail; got != detail {
			t.Errorf("public commit %q => %q, want kept", detail, got)
		}
	}
	invalid := []string{
		"", "completed",
		"turn_id=0 ops=0",
		"turn_id=01 ops=1",
		"turn_id=1 ops=01",
		"turn_id=1 ops=00",
		"turn_id=-1 ops=0",
		"turn_id=+1 ops=0",
		"turn_id=1 ops=-1",
		"turn_id=1 ops=+0",
		"turn_id= 1 ops=0",
		"turn_id=1  ops=0",
		"turn_id=1\tops=0",
		"turn_id=1 ops=0 ",
		" turn_id=1 ops=0",
		"turn_id=1 ops=0\n",
		"turn_id=1 ops=0\r\n",
		"\nturn_id=1 ops=0",
		"turn_id=1 ops=0\nturn_id=2 ops=0",
		"turn_id=1 ops=0 secret",
		"turn_id=1 ops=0 ops=1",
		"turn_id=9223372036854775808 ops=0",
		"turn_id=1 ops=9223372036854775808",
		"turn_id=99999999999999999999 ops=1",
		"turn_id=1.0 ops=0",
		"turn_id=0x1 ops=0",
	}
	for _, detail := range invalid {
		if got := auditDetail("commit", detail); got != "" {
			t.Errorf("commit %q => %q, want dropped", detail, got)
		}
		if got := (TurnAudit{Action: "commit", Detail: detail}).public().Detail; got != "" {
			t.Errorf("public commit %q => %q, want dropped", detail, got)
		}
	}
	for _, action := range []string{"begin", "stage", "tool_allowed", "tool_denied", "tool_complete", "tool_replayed", "call_id_conflict", "commit_rejected", "unknown"} {
		if got := auditDetail(action, "turn_id=1 ops=0"); got != "" {
			t.Errorf("%s allowed commit summary: %q", action, got)
		}
	}
	for _, action := range []string{"revoke", "recover_revoke"} {
		if got := auditDetail(action, "turn_id=1 ops=0"); got != "revoked" {
			t.Errorf("%s detail %q", action, got)
		}
	}
	legacy := []struct{ action, detail, want string }{
		{"tool_denied", "not allowed", "not allowed"},
		{"tool_complete", "failed", "failed"},
		{"commit_rejected", "version conflict", "version conflict"},
		{"commit_rejected", "completed", "completed"},
		{"revoke", "runtime resource approval revoked: secret", "runtime resource approval revoked"},
		{"revoke", "other reason", "revoked"},
		{"stage", "tool not in allowed list", "tool not in allowed list"},
	}
	for _, c := range legacy {
		if got := auditDetail(c.action, c.detail); got != c.want {
			t.Errorf("legacy %s %q => %q, want %q", c.action, c.detail, got, c.want)
		}
	}
}

func TestAuditPublicSerializationKeepsOnlyCanonicalCommitSummary(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "audit_commit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sess, err := st.CreateSession(ctx, "s_audit_commit", "card", "test", "", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := st.BeginTurnTransaction(ctx, sess.ID, "send", []string{"update_vars"})
	if err != nil {
		t.Fatal(err)
	}
	args := `{"patch":{"affinity":2}}`
	if _, err = st.AuthorizeTurnToolCall(ctx, tx, "call_vars", "update_vars", args); err != nil {
		t.Fatal(err)
	}
	if err = st.StageTurnOperation(ctx, tx, "call_vars", "vars_patch", map[string]any{"patch": map[string]any{"affinity": 2}}); err != nil {
		t.Fatal(err)
	}
	if err = st.CompleteTurnToolCall(ctx, tx, "call_vars", "ok", "completed"); err != nil {
		t.Fatal(err)
	}
	saved, err := st.CommitTurnTransaction(ctx, tx, TurnCommitPayload{Content: "reply", StateJSON: `{}`, VarsJSON: `{"affinity":2}`, VarsSource: "agent_tool", VarsReason: "turn commit"})
	if err != nil {
		t.Fatal(err)
	}
	wantCommit := fmt.Sprintf("turn_id=%d ops=1", saved.ID)
	legacy := []struct{ run, action, detail string }{
		{"legacy-commit", "commit", "turn_id=7 ops=3"},
		{"legacy-newline", "commit", "turn_id=7 ops=3\n"},
		{"legacy-leading", "commit", "turn_id=07 ops=3"},
		{"legacy-overflow", "commit", "turn_id=9223372036854775808 ops=3"},
		{"legacy-secret", "commit", "turn_id=7 ops=3 PRIVATE_AUDIT"},
		{"legacy-stage", "stage", "turn_id=7 ops=3"},
		{"legacy-complete", "tool_complete", "completed"},
		{"legacy-revoke", "revoke", "runtime resource approval revoked: PRIVATE_AUDIT"},
	}
	for _, row := range legacy {
		if _, err = st.db.Exec(`INSERT INTO turn_audit(run_id,session_id,call_id,tool_name,action,allowed,detail,created_at) VALUES(?,?,?,?,?,?,?,1)`, row.run, sess.ID, "", "", row.action, 1, row.detail); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := st.ListTurnAudit(ctx, sess.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	byRun := map[string]string{}
	for _, row := range rows {
		if row.RunID == tx.RunID && row.Action != "commit" {
			continue
		}
		byRun[row.RunID] = row.Detail
	}
	if byRun[tx.RunID] != wantCommit {
		t.Errorf("commit detail = %q, want %q", byRun[tx.RunID], wantCommit)
	}
	want := map[string]string{
		"legacy-commit": "turn_id=7 ops=3", "legacy-newline": "", "legacy-leading": "",
		"legacy-overflow": "", "legacy-secret": "", "legacy-stage": "",
		"legacy-complete": "completed", "legacy-revoke": "runtime resource approval revoked",
	}
	for run, detail := range want {
		if byRun[run] != detail {
			t.Errorf("%s detail = %q, want %q", run, byRun[run], detail)
		}
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "PRIVATE_AUDIT") || !strings.Contains(string(raw), wantCommit) {
		t.Errorf("unexpected serialized audit: %s", raw)
	}
}
