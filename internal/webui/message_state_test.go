package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

const (
	messageStateOrigin = "http://127.0.0.1:4329"
)

type messageStateReply struct {
	Views       []store.MessageView   `json:"views"`
	OK          bool                  `json:"ok"`
	Error       string                `json:"error"`
	GrantID     string                `json:"grantId"`
	FrameHandle string                `json:"frameHandle"`
	ExpiresAt   int64                 `json:"expiresAt"`
	Page        *store.MessagePage    `json:"page"`
	Receipt     *store.MessageReceipt `json:"receipt"`
}

type messageStateFixture struct {
	ctx       context.Context
	st        *store.Store
	op        *DesktopOperator
	handler   http.Handler
	cardPath  string
	cardID    string
	source    string
	sid       string
	otherSID  string
	turnID    int64
	otherTurn int64
	page      store.MessagePage
	otherPage store.MessagePage
}

func writeSyntheticScriptCard(t *testing.T, path, content string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{
			"name": "合成脚本卡", "description": "合成测试角色", "first_mes": "开场",
			"extensions": map[string]any{
				"tavern_helper": map[string]any{
					"scripts": []map[string]any{{
						"id": "s1", "name": "合成页脚本", "content": content, "enabled": true,
					}},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func newMessageStateFixture(t *testing.T) *messageStateFixture {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	cardsDir := filepath.Join(tmp, "cards")
	if err := os.MkdirAll(cardsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cardPath := filepath.Join(cardsDir, "synthetic-script-card.json")
	writeSyntheticScriptCard(t, cardPath, "console.log('v1')")
	summaries, _, err := card.ScanDirectory(ctx, cardsDir, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan synthetic card: %v count=%d", err, len(summaries))
	}
	st, err := store.Open(filepath.Join(tmp, "message_state_fixture.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatal(err)
	}
	cardID := summaries[0].ID
	parsed, err := card.ParseFile(cardPath)
	if err != nil {
		t.Fatal(err)
	}
	source := scriptSourceVersion(cardID, parsed.TavernScripts)
	if source == "" {
		t.Fatal("synthetic card script source version is empty")
	}
	sid, otherSID := "sess_ms_a", "sess_ms_b"
	if _, err := st.CreateSessionWithSwipes(ctx, sid, cardID, "合成A", []string{"开场甲", "开场乙"}, 0, `{"coins":1}`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSessionWithSwipes(ctx, otherSID, cardID, "合成B", []string{"开场丙", "开场丁"}, 0, `{"coins":9}`); err != nil {
		t.Fatal(err)
	}
	turnID, page := tailPage(t, st, sid)
	otherTurn, otherPage := tailPage(t, st, otherSID)
	op, err := NewDesktopOperator(messageStateOrigin)
	if err != nil {
		t.Fatal(err)
	}
	return &messageStateFixture{
		ctx: ctx, st: st, op: op, handler: NewHandlerWithOptions(st, Options{Operator: op, AllowLoopbackUpstream: true}),
		cardPath: cardPath, cardID: cardID, source: source,
		sid: sid, otherSID: otherSID, turnID: turnID, otherTurn: otherTurn,
		page: page, otherPage: otherPage,
	}
}

func tailPage(t *testing.T, st *store.Store, sid string) (int64, store.MessagePage) {
	t.Helper()
	turns, err := st.ListTurns(context.Background(), sid)
	if err != nil || len(turns) == 0 {
		t.Fatalf("ListTurns(%q): len=%d err=%v", sid, len(turns), err)
	}
	turnID := turns[len(turns)-1].ID
	p, slot, err := st.SelectedMessageTail(context.Background(), sid, turnID)
	if err != nil || slot != 0 {
		t.Fatalf("SelectedMessageTail(%q,%d): slot=%d err=%v", sid, turnID, slot, err)
	}
	return turnID, p
}

func postMessageState(t *testing.T, h http.Handler, op *DesktopOperator, raw []byte) (int, messageStateReply) {
	t.Helper()
	req := operatorRequest(op, http.MethodPost, "/api/sessions/message-state")
	req.Body = io.NopCloser(bytes.NewReader(raw))
	req.ContentLength = int64(len(raw))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("message-state Cache-Control = %q, want no-store", cc)
	}
	var reply messageStateReply
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatalf("decode message-state response %q: %v", w.Body.String(), err)
	}
	return w.Code, reply
}

func (f *messageStateFixture) post(t *testing.T, op *DesktopOperator, raw []byte) (int, messageStateReply) {
	t.Helper()
	return postMessageState(t, f.handler, op, raw)
}

func (f *messageStateFixture) grantAndBind(t *testing.T, sid string, turnID int64, source string) (string, string) {
	t.Helper()
	code, reply := f.post(t, f.op, grantBody(t, sid, turnID, source))
	if code != http.StatusOK || !reply.OK || reply.GrantID == "" || reply.ExpiresAt <= 0 || reply.Page == nil {
		t.Fatalf("grant: code=%d reply=%+v", code, reply)
	}
	grantID := reply.GrantID
	code, reply = f.post(t, f.op, bindBody(t, sid, turnID, grantID, source))
	if code != http.StatusOK || !reply.OK || reply.FrameHandle == "" || reply.Page == nil {
		t.Fatalf("bind: code=%d reply=%+v", code, reply)
	}
	return grantID, reply.FrameHandle
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func grantBody(t *testing.T, sid string, turnID int64, source string) []byte {
	t.Helper()
	return mustJSON(t, map[string]any{"action": "grant", "sessionId": sid, "turnId": turnID, "sourceVersion": source})
}

func bindBody(t *testing.T, sid string, turnID int64, grantID, source string) []byte {
	t.Helper()
	return mustJSON(t, map[string]any{"action": "bind", "sessionId": sid, "turnId": turnID, "grantId": grantID, "sourceVersion": source})
}

func revokeBody(t *testing.T, grantID string) []byte {
	t.Helper()
	return mustJSON(t, map[string]any{"action": "revoke", "grantId": grantID})
}

func writeEnvelope(t *testing.T, frame, source string, write map[string]any) []byte {
	t.Helper()
	return mustJSON(t, map[string]any{"action": "write", "frameHandle": frame, "sourceVersion": source, "write": write})
}

func pageWrite(t *testing.T, sid string, turnID int64, p store.MessagePage, operationID, action string, baseRevision int64, value string) map[string]any {
	t.Helper()
	return map[string]any{
		"version": 1, "sessionId": sid, "turnId": turnID, "candidateId": p.CandidateID,
		"selectionEpoch": p.SelectionEpoch, "operationId": operationID, "baseRevision": baseRevision,
		"action": action, "value": json.RawMessage(value),
	}
}

func fixturePages(t *testing.T, st *store.Store, sid string, tid int64) []store.MessagePage {
	t.Helper()
	pages, err := st.MessagePages(context.Background(), sid, tid)
	if err != nil {
		t.Fatalf("MessagePages(%q,%d): %v", sid, tid, err)
	}
	return pages
}

func requirePageValue(t *testing.T, st *store.Store, sid string, tid int64, candID string, wantRevision int64, wantValue string) {
	t.Helper()
	for _, p := range fixturePages(t, st, sid, tid) {
		if p.CandidateID != candID {
			continue
		}
		if p.Revision != wantRevision || string(p.Value) != wantValue {
			t.Fatalf("page %q revision/value = %d %s, want %d %s", candID, p.Revision, string(p.Value), wantRevision, wantValue)
		}
		return
	}
	t.Fatalf("candidate %q not found in session %q turn %d", candID, sid, tid)
}

func requireReceipt(t *testing.T, reply messageStateReply, operationID string, revision int64) {
	t.Helper()
	if reply.Receipt == nil || reply.Receipt.OperationID != operationID || reply.Receipt.Revision != revision || reply.Receipt.Origin != "stored" {
		t.Fatalf("receipt = %+v, want op=%q rev=%d stored", reply.Receipt, operationID, revision)
	}
}

func TestMessageStateRouteAuthorizesWriteAndPersists(t *testing.T) {
	f := newMessageStateFixture(t)
	if f.page.Revision != 1 || f.page.SelectionEpoch != 1 || !f.page.Selected {
		t.Fatalf("unexpected fixture page %+v", f.page)
	}
	code, reply := f.post(t, nil, grantBody(t, f.sid, f.turnID, f.source))
	if code != http.StatusForbidden || reply.Error != "denied" {
		t.Fatalf("grant without operator: code=%d reply=%+v", code, reply)
	}
	_, frame := f.grantAndBind(t, f.sid, f.turnID, f.source)
	value := `{"stat_data":{"coins":2}}`
	code, reply = f.post(t, f.op, writeEnvelope(t, frame, f.source, pageWrite(t, f.sid, f.turnID, f.page, "op_route_ok", "message.replace", f.page.Revision, value)))
	if code != http.StatusOK || !reply.OK {
		t.Fatalf("authorized write: code=%d reply=%+v", code, reply)
	}
	requireReceipt(t, reply, "op_route_ok", 2)
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 2, value)
	for _, p := range fixturePages(t, f.st, f.sid, f.turnID) {
		if p.CandidateID != f.page.CandidateID && (p.Revision != 1 || string(p.Value) != "{}") {
			t.Fatalf("unselected page mutated: %+v", p)
		}
	}
	sess, err := f.st.GetSession(f.ctx, f.sid)
	if err != nil || sess.VarsJSON != `{"coins":1}` {
		t.Fatalf("session vars changed by page write: %+v err=%v", sess, err)
	}
}

func TestMessageStateRouteRevokeAndReapprove(t *testing.T) {
	f := newMessageStateFixture(t)
	g1, frame1 := f.grantAndBind(t, f.sid, f.turnID, f.source)
	code, reply := f.post(t, f.op, revokeBody(t, g1))
	if code != http.StatusOK || !reply.OK {
		t.Fatalf("revoke: code=%d reply=%+v", code, reply)
	}
	code, reply = f.post(t, f.op, writeEnvelope(t, frame1, f.source, pageWrite(t, f.sid, f.turnID, f.page, "op_after_revoke", "message.replace", 1, `{"x":1}`)))
	if code != http.StatusForbidden || reply.Error != "denied" {
		t.Fatalf("write after revoke: code=%d reply=%+v", code, reply)
	}
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 1, `{}`)
	code, reply = f.post(t, f.op, bindBody(t, f.sid, f.turnID, g1, f.source))
	if code != http.StatusForbidden || reply.Error != "denied" {
		t.Fatalf("bind revoked grant: code=%d reply=%+v", code, reply)
	}
	code, reply = f.post(t, f.op, grantBody(t, f.sid, f.turnID, f.source))
	if code != http.StatusOK || !reply.OK || reply.GrantID == "" || reply.GrantID == g1 {
		t.Fatalf("re-grant: code=%d reply=%+v (old %q)", code, reply, g1)
	}
	g2 := reply.GrantID
	code, reply = f.post(t, f.op, revokeBody(t, g1))
	if code != http.StatusForbidden || reply.Error != "denied" {
		t.Fatalf("old grant revoke: code=%d reply=%+v", code, reply)
	}
	code, reply = f.post(t, f.op, bindBody(t, f.sid, f.turnID, g2, f.source))
	if code != http.StatusOK || !reply.OK || reply.FrameHandle == "" || reply.FrameHandle == frame1 {
		t.Fatalf("bind re-grant: code=%d reply=%+v", code, reply)
	}
	frame2 := reply.FrameHandle
	code, reply = f.post(t, f.op, writeEnvelope(t, frame1, f.source, pageWrite(t, f.sid, f.turnID, f.page, "op_old_frame", "message.replace", 1, `{"x":2}`)))
	if code != http.StatusForbidden || reply.Error != "denied" {
		t.Fatalf("old frame after re-grant: code=%d reply=%+v", code, reply)
	}
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 1, `{}`)
	value := `{"stat_data":{"coins":8}}`
	code, reply = f.post(t, f.op, writeEnvelope(t, frame2, f.source, pageWrite(t, f.sid, f.turnID, f.page, "op_new_frame", "message.replace", 1, value)))
	if code != http.StatusOK || !reply.OK {
		t.Fatalf("re-approved write: code=%d reply=%+v", code, reply)
	}
	requireReceipt(t, reply, "op_new_frame", 2)
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 2, value)
}

func TestMessageStateRouteSecondOperatorAndCrossSessionDenied(t *testing.T) {
	f := newMessageStateFixture(t)
	grantID, frame := f.grantAndBind(t, f.sid, f.turnID, f.source)
	otherOp, err := NewDesktopOperator(messageStateOrigin)
	if err != nil {
		t.Fatal(err)
	}
	if otherOp == f.op || otherOp.token == f.op.token {
		t.Fatal("second window operator must not share the first credential")
	}
	code, reply := f.post(t, otherOp, writeEnvelope(t, frame, f.source, pageWrite(t, f.sid, f.turnID, f.page, "op_other_op", "message.replace", 1, `{"x":1}`)))
	if code != http.StatusForbidden || reply.Error != "denied" {
		t.Fatalf("second operator write: code=%d reply=%+v", code, reply)
	}
	code, reply = f.post(t, otherOp, revokeBody(t, grantID))
	if code != http.StatusForbidden || reply.Error != "denied" {
		t.Fatalf("second operator revoke: code=%d reply=%+v", code, reply)
	}
	code, reply = f.post(t, otherOp, grantBody(t, f.sid, f.turnID, f.source))
	if code != http.StatusForbidden || reply.Error != "denied" {
		t.Fatalf("second operator grant: code=%d reply=%+v", code, reply)
	}
	cross := pageWrite(t, f.otherSID, f.otherTurn, f.otherPage, "op_cross_write", "message.replace", 1, `{"x":2}`)
	code, reply = f.post(t, f.op, writeEnvelope(t, frame, f.source, cross))
	if code != http.StatusForbidden || reply.Error != "denied" {
		t.Fatalf("cross-session write: code=%d reply=%+v", code, reply)
	}
	code, reply = f.post(t, f.op, bindBody(t, f.otherSID, f.otherTurn, grantID, f.source))
	if code != http.StatusForbidden || reply.Error != "denied" {
		t.Fatalf("cross-session bind: code=%d reply=%+v", code, reply)
	}
	requirePageValue(t, f.st, f.otherSID, f.otherTurn, f.otherPage.CandidateID, 1, `{}`)
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 1, `{}`)
	value := `{"stat_data":{"coins":3}}`
	code, reply = f.post(t, f.op, writeEnvelope(t, frame, f.source, pageWrite(t, f.sid, f.turnID, f.page, "op_after_denied", "message.replace", 1, value)))
	if code != http.StatusOK || !reply.OK {
		t.Fatalf("write after denied callers: code=%d reply=%+v", code, reply)
	}
	requireReceipt(t, reply, "op_after_denied", 2)
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 2, value)
	requirePageValue(t, f.st, f.otherSID, f.otherTurn, f.otherPage.CandidateID, 1, `{}`)
}

func TestMessageStateRouteSourceVersionChange(t *testing.T) {
	f := newMessageStateFixture(t)
	grantID, frame := f.grantAndBind(t, f.sid, f.turnID, f.source)
	writeSyntheticScriptCard(t, f.cardPath, "console.log('v2')")
	parsed, err := card.ParseFile(f.cardPath)
	if err != nil {
		t.Fatal(err)
	}
	newSource := scriptSourceVersion(f.cardID, parsed.TavernScripts)
	if newSource == "" || newSource == f.source {
		t.Fatalf("synthetic script source did not change: old=%q new=%q", f.source, newSource)
	}
	code, reply := f.post(t, f.op, writeEnvelope(t, frame, f.source, pageWrite(t, f.sid, f.turnID, f.page, "op_stale_source", "message.replace", 1, `{"x":1}`)))
	if code != http.StatusForbidden || reply.Error != "denied" {
		t.Fatalf("write after source change: code=%d reply=%+v", code, reply)
	}
	code, reply = f.post(t, f.op, grantBody(t, f.sid, f.turnID, f.source))
	if code != http.StatusForbidden || reply.Error != "denied" {
		t.Fatalf("grant with stale source: code=%d reply=%+v", code, reply)
	}
	code, reply = f.post(t, f.op, bindBody(t, f.sid, f.turnID, grantID, f.source))
	if code != http.StatusForbidden || reply.Error != "denied" {
		t.Fatalf("bind with stale source: code=%d reply=%+v", code, reply)
	}
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 1, `{}`)
	code, reply = f.post(t, f.op, grantBody(t, f.sid, f.turnID, newSource))
	if code != http.StatusOK || !reply.OK || reply.GrantID == "" || reply.Page == nil {
		t.Fatalf("grant with new source: code=%d reply=%+v", code, reply)
	}
	newGrant := reply.GrantID
	code, reply = f.post(t, f.op, bindBody(t, f.sid, f.turnID, newGrant, newSource))
	if code != http.StatusOK || !reply.OK || reply.FrameHandle == "" || reply.FrameHandle == frame {
		t.Fatalf("bind with new source: code=%d reply=%+v", code, reply)
	}
	newFrame := reply.FrameHandle
	code, reply = f.post(t, f.op, writeEnvelope(t, frame, newSource, pageWrite(t, f.sid, f.turnID, f.page, "op_old_frame_new_source", "message.replace", 1, `{"x":2}`)))
	if code != http.StatusForbidden || reply.Error != "denied" {
		t.Fatalf("old frame with new source: code=%d reply=%+v", code, reply)
	}
	code, reply = f.post(t, f.op, writeEnvelope(t, newFrame, f.source, pageWrite(t, f.sid, f.turnID, f.page, "op_new_frame_old_source", "message.replace", 1, `{"x":3}`)))
	if code != http.StatusForbidden || reply.Error != "denied" {
		t.Fatalf("new frame with stale source: code=%d reply=%+v", code, reply)
	}
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 1, `{}`)
	value := `{"stat_data":{"coins":5}}`
	code, reply = f.post(t, f.op, writeEnvelope(t, newFrame, newSource, pageWrite(t, f.sid, f.turnID, f.page, "op_new_source", "message.replace", 1, value)))
	if code != http.StatusOK || !reply.OK {
		t.Fatalf("write with new source: code=%d reply=%+v", code, reply)
	}
	requireReceipt(t, reply, "op_new_source", 2)
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 2, value)
}

func TestMessageStateRouteRejectsInvalidShapes(t *testing.T) {
	f := newMessageStateFixture(t)
	_, frame := f.grantAndBind(t, f.sid, f.turnID, f.source)
	cases := []struct {
		name string
		body []byte
	}{
		{"empty", []byte{}},
		{"malformed", []byte("{")},
		{"non-object", []byte("[]")},
		{"missing-action", []byte(`{"sessionId":"sess_ms_a"}`)},
		{"unknown-action", []byte(`{"action":"delete"}`)},
		{"grant-extra-key", []byte(`{"action":"grant","sessionId":"sess_ms_a","turnId":1,"sourceVersion":"x","extra":1}`)},
		{"write-without-frame", []byte(`{"action":"write","sourceVersion":"x"}`)},
		{"mixed-actions", []byte(`{"action":"grant","sessionId":"sess_ms_a","turnId":1,"sourceVersion":"x","frameHandle":"y"}`)},
	}
	for _, tc := range cases {
		code, reply := f.post(t, f.op, tc.body)
		if code != http.StatusBadRequest || reply.Error != "invalid_shape" || reply.OK {
			t.Errorf("%s: code=%d reply=%+v, want 400 invalid_shape", tc.name, code, reply)
		}
	}
	badWrite := mustJSON(t, map[string]any{"action": "write", "frameHandle": frame, "sourceVersion": f.source, "write": map[string]any{}})
	code, reply := f.post(t, f.op, badWrite)
	if code != http.StatusBadRequest || reply.Error != "invalid_shape" {
		t.Fatalf("nested write shape: code=%d reply=%+v", code, reply)
	}
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 1, `{}`)
	value := `{"stat_data":{"coins":6}}`
	code, reply = f.post(t, f.op, writeEnvelope(t, frame, f.source, pageWrite(t, f.sid, f.turnID, f.page, "op_after_invalid", "message.replace", 1, value)))
	if code != http.StatusOK || !reply.OK {
		t.Fatalf("write after invalid shapes: code=%d reply=%+v", code, reply)
	}
	requireReceipt(t, reply, "op_after_invalid", 2)
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 2, value)
}

func TestMessageStateRouteOldPageWritesDoNotPersist(t *testing.T) {
	f := newMessageStateFixture(t)
	_, frame := f.grantAndBind(t, f.sid, f.turnID, f.source)
	value1 := `{"stat_data":{"coins":2}}`
	first := writeEnvelope(t, frame, f.source, pageWrite(t, f.sid, f.turnID, f.page, "op_first", "message.replace", 1, value1))
	code, reply := f.post(t, f.op, first)
	if code != http.StatusOK || !reply.OK {
		t.Fatalf("first write: code=%d reply=%+v", code, reply)
	}
	requireReceipt(t, reply, "op_first", 2)
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 2, value1)
	code, reply = f.post(t, f.op, writeEnvelope(t, frame, f.source, pageWrite(t, f.sid, f.turnID, f.page, "op_old_base", "message.replace", 1, `{"x":1}`)))
	if code != http.StatusConflict || reply.Error != "revision_conflict" {
		t.Fatalf("old base revision: code=%d reply=%+v", code, reply)
	}
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 2, value1)
	code, reply = f.post(t, f.op, first)
	if code != http.StatusOK || !reply.OK {
		t.Fatalf("replay first op: code=%d reply=%+v", code, reply)
	}
	requireReceipt(t, reply, "op_first", 2)
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 2, value1)
	changed := writeEnvelope(t, frame, f.source, pageWrite(t, f.sid, f.turnID, f.page, "op_first", "message.replace", 1, `{"stat_data":{"coins":99}}`))
	code, reply = f.post(t, f.op, changed)
	if code != http.StatusConflict || reply.Error != "operation_conflict" {
		t.Fatalf("same op new digest: code=%d reply=%+v", code, reply)
	}
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 2, value1)
	_, freshFrame := f.grantAndBind(t, f.sid, f.turnID, f.source)
	code, reply = f.post(t, f.op, writeEnvelope(t, freshFrame, f.source, pageWrite(t, f.sid, f.turnID, f.page, "op_fresh_old_base", "message.replace", 1, `{"x":2}`)))
	if code != http.StatusConflict || reply.Error != "revision_conflict" {
		t.Fatalf("fresh frame old base: code=%d reply=%+v", code, reply)
	}
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 2, value1)
	value2 := `{"stat_data":{"coins":3}}`
	code, reply = f.post(t, f.op, writeEnvelope(t, freshFrame, f.source, pageWrite(t, f.sid, f.turnID, f.page, "op_second", "message.replace", 2, value2)))
	if code != http.StatusOK || !reply.OK {
		t.Fatalf("write on current revision: code=%d reply=%+v", code, reply)
	}
	requireReceipt(t, reply, "op_second", 3)
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 3, value2)
	sess, err := f.st.GetSession(f.ctx, f.sid)
	if err != nil || sess.VarsJSON != `{"coins":1}` {
		t.Fatalf("session vars changed by old-page writes: %+v err=%v", sess, err)
	}
}

func TestMessageStateRouteStaleFrameDenied(t *testing.T) {
	f := newMessageStateFixture(t)
	grantID, frame1 := f.grantAndBind(t, f.sid, f.turnID, f.source)
	code, reply := f.post(t, f.op, bindBody(t, f.sid, f.turnID, grantID, f.source))
	if code != http.StatusOK || !reply.OK || reply.FrameHandle == "" || reply.FrameHandle == frame1 {
		t.Fatalf("rebind: code=%d reply=%+v", code, reply)
	}
	frame2 := reply.FrameHandle
	code, reply = f.post(t, f.op, writeEnvelope(t, frame1, f.source, pageWrite(t, f.sid, f.turnID, f.page, "op_retired_frame", "message.replace", 1, `{"x":1}`)))
	if code != http.StatusConflict || reply.Error != "stale_target" {
		t.Fatalf("retired frame write: code=%d reply=%+v", code, reply)
	}
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 1, `{}`)
	value := `{"stat_data":{"coins":4}}`
	code, reply = f.post(t, f.op, writeEnvelope(t, frame2, f.source, pageWrite(t, f.sid, f.turnID, f.page, "op_current_frame", "message.replace", 1, value)))
	if code != http.StatusOK || !reply.OK {
		t.Fatalf("current frame write: code=%d reply=%+v", code, reply)
	}
	requireReceipt(t, reply, "op_current_frame", 2)
	requirePageValue(t, f.st, f.sid, f.turnID, f.page.CandidateID, 2, value)
}

func TestMessageStateProjectionOnlyAfterBind(t *testing.T) {
	f := newMessageStateFixture(t)
	code, g := f.post(t, f.op, grantBody(t, f.sid, f.turnID, f.source))
	if code != 200 || g.Views != nil {
		t.Fatal("projection leaked on grant")
	}
	code, v := f.post(t, f.op, bindBody(t, f.sid, f.turnID, g.GrantID, f.source))
	if code != 200 || len(v.Views) != 2 {
		t.Fatalf("want two bound candidates, status %d count %d", code, len(v.Views))
	}
	for i, p := range v.Views {
		if p.TurnID != f.turnID || p.Slot != i || p.Revision != 1 || string(p.Value) != "{}" {
			t.Fatalf("unexpected view at %d", i)
		}
	}
	writeSyntheticScriptCard(t, f.cardPath, "console.log('changed')")
	code, _ = f.post(t, f.op, bindBody(t, f.sid, f.turnID, g.GrantID, f.source))
	if code != 403 {
		t.Fatal("changed source allowed")
	}
	writeSyntheticScriptCard(t, f.cardPath, "console.log('v1')")
	code, _ = f.post(t, f.op, bindBody(t, f.sid, f.turnID, g.GrantID, f.source))
	if code != 403 {
		t.Fatal("retired grant revived after restore")
	}
}
