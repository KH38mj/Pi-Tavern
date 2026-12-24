package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditPrivacyAtRestAndOnRead(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const secret = "PRIVATE_AUDIT"
	sess, err := st.CreateSession(ctx, "s_audit", "card", "test", "", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := st.BeginTurnTransaction(ctx, sess.ID, "send", []string{"card_lore", secret})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.AuthorizeTurnToolCall(ctx, tx, secret, "card_lore", `{}`); err != nil {
		t.Fatal(err)
	}
	if err = st.CompleteTurnToolCall(ctx, tx, secret, secret, "completed"); err != nil {
		t.Fatal(err)
	}
	if _, err = st.AuthorizeTurnToolCall(ctx, tx, "second", secret+"_denied", `{}`); err == nil {
		t.Fatal("expected denial")
	}
	if err = st.RevokeTurnTransaction(ctx, tx.RunID, "runtime resource approval revoked: "+secret); err != nil {
		t.Fatal(err)
	}
	var leaks int
	if err := st.db.QueryRow(`SELECT (SELECT count(*) FROM turn_audit WHERE instr(call_id||tool_name||detail,?)>0)+(SELECT count(*) FROM turn_transactions WHERE instr(reason,?)>0)`, secret, secret).Scan(&leaks); err != nil || leaks != 0 {
		t.Errorf("sensitive rows=%d err=%v", leaks, err)
	}
	if _, err = st.db.Exec(`INSERT INTO turn_audit(run_id,session_id,call_id,tool_name,action,allowed,detail,created_at) VALUES(?,?,?,?,'tool_denied',0,?,1)`, tx.RunID, sess.ID, secret, secret, secret); err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListTurnAudit(ctx, sess.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(rows)
	if strings.Contains(string(b), secret) {
		t.Error("read exposed legacy payload")
	}
	count := 0
	for _, row := range rows {
		if row.CallID == toolActivityCallID(secret) {
			count++
		}
	}
	if count != 3 || !strings.Contains(string(b), "approval revoked") {
		t.Error("lost correlation or revoke category")
	}
}
