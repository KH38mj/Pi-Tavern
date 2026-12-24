package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

const (
	worldPrivacySpeech      = "PRIVATE-LINE-TEXT-9f4c1a7e"
	worldPrivacySpeaker     = "PRIVATE-SPEAKER-ROLE-c41f9e"
	worldPrivacyListener    = "PRIVATE-LISTENER-ROLE-7d2a"
	worldPrivacyFactKey     = "PRIVATE-FACT-KEY-c5a9d1"
	worldPrivacyFactSubject = "PRIVATE-FACT-SUBJECT-7e4b"
	worldPrivacyFactPred    = "PRIVATE-FACT-PREDICATE-3a8f"
	worldPrivacyFactValue   = "PRIVATE-FACT-VALUE-d02c6b"
	worldPrivacyForgeText   = "FORGED-SCRIPT-NOTE-2b7e5d"
)

var worldPrivacySentinels = []string{
	worldPrivacySpeech, worldPrivacySpeaker, worldPrivacyListener,
	worldPrivacyFactKey, worldPrivacyFactSubject, worldPrivacyFactPred, worldPrivacyFactValue,
}

func worldPrivacyWrite(t *testing.T, st *store.Store, v store.WorldView, rule, subject string, amount int64, knowledge string) store.WorldView {
	t.Helper()
	op := store.NewWorldOperation(v.SessionID)
	_, err := st.ApplyWorld(context.Background(), store.WorldWrite{
		Base:  v.WorldAnchor,
		Actor: "desktop",
		Command: world.Command{
			OperationID: op,
			TriggerID:   op,
			TurnID:      v.TurnID,
			CandidateID: v.CandidateID,
			Rule:        rule,
			Subject:     subject,
			Amount:      amount,
			Knowledge:   knowledge,
		},
	})
	if err != nil {
		t.Fatalf("ApplyWorld(%s): %v", rule, err)
	}
	out, err := st.WorldView(context.Background(), v.SessionID)
	if err != nil {
		t.Fatalf("WorldView after %s: %v", rule, err)
	}
	return out
}

func worldPrivacyRead(t *testing.T, st *store.Store, sid string) store.WorldView {
	t.Helper()
	v, err := st.WorldView(context.Background(), sid)
	if err != nil {
		t.Fatalf("WorldView(%s): %v", sid, err)
	}
	return v
}

func worldPrivacyEncode(t *testing.T, note world.Note) string {
	t.Helper()
	raw, err := world.EncodeNote(note)
	if err != nil {
		t.Fatalf("EncodeNote(%s): %v", note.Kind, err)
	}
	return raw
}

func worldPrivacyNoLeak(t *testing.T, label, body string) {
	t.Helper()
	for _, s := range append(worldPrivacySentinels, worldPrivacyForgeText) {
		if strings.Contains(body, s) {
			t.Fatalf("%s leaked private sentinel %q: %s", label, s, body)
		}
	}
}

func worldPrivacyRequest(t *testing.T, h http.Handler, op *DesktopOperator, method, path, raw string) (int, http.Header, string) {
	t.Helper()
	r := httptest.NewRequest(method, path, bytes.NewReader([]byte(raw)))
	if op != nil {
		r = operatorRequest(op, method, path)
		r.Body = io.NopCloser(strings.NewReader(raw))
		r.ContentLength = int64(len(raw))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code, w.Header(), w.Body.String()
}

func TestWorldPrivacyPrivateNotesStayOutOfHTTPRoutes(t *testing.T) {
	f := newMessageStateFixture(t)
	ctx := context.Background()
	v := worldPrivacyRead(t, f.st, f.sid)
	if v.TurnID == 0 || v.CandidateID == "" {
		t.Fatalf("fixture world anchor incomplete: %+v", v.WorldAnchor)
	}
	v = worldPrivacyWrite(t, f.st, v, world.AdvanceClock, "", 30, "")
	speech := world.Note{
		Kind: "speech", Speaker: worldPrivacySpeaker, Listeners: []string{worldPrivacyListener},
		Text: worldPrivacySpeech, Scope: world.Audience{Readers: []string{worldPrivacySpeaker, worldPrivacyListener}},
	}
	v = worldPrivacyWrite(t, f.st, v, world.RecordNote, "", 0, worldPrivacyEncode(t, speech))
	fact := world.Note{
		Kind: "initial", FactID: worldPrivacyFactKey, Subject: worldPrivacyFactSubject,
		Predicate: worldPrivacyFactPred, Value: worldPrivacyFactValue,
		Scope: world.Audience{Readers: []string{worldPrivacySpeaker, worldPrivacyListener}},
	}
	v = worldPrivacyWrite(t, f.st, v, world.RecordNote, "", 0, worldPrivacyEncode(t, fact))
	if v.Minute != 30 || v.Version != 3 {
		t.Fatalf("world expected state wrong: minute=%d version=%d", v.Minute, v.Version)
	}

	allowed := []string{worldPrivacySpeaker, worldPrivacyListener}
	got, err := f.st.WorldKnowledge(ctx, v.WorldAnchor, v.Minute, allowed)
	if err != nil {
		t.Fatalf("WorldKnowledge allowed: %v", err)
	}
	if len(got.Speech) != 1 || got.Speech[0].Text != worldPrivacySpeech || got.Speech[0].Speaker != worldPrivacySpeaker {
		t.Fatalf("approved speech read wrong: %+v", got.Speech)
	}
	if len(got.Facts) != 1 || got.Facts[0] != (world.KnownFact{Subject: worldPrivacyFactSubject, Predicate: worldPrivacyFactPred, Value: worldPrivacyFactValue}) {
		t.Fatalf("approved fact read wrong: %+v", got.Facts)
	}
	for _, present := range [][]string{nil, {}, {"guest"}, {worldPrivacySpeaker, "guest"}} {
		hidden, err := f.st.WorldKnowledge(ctx, v.WorldAnchor, v.Minute, present)
		if err != nil || len(hidden.Speech) != 0 || len(hidden.Facts) != 0 {
			t.Fatalf("unapproved present %v got knowledge=%+v err=%v", present, hidden, err)
		}
	}

	statusRaw := fmt.Sprintf(`{"action":"status","sessionId":%q}`, f.sid)
	code, header, body := worldPrivacyRequest(t, f.handler, f.op, "POST", "/api/sessions/world", statusRaw)
	if code != 200 || header.Get("Cache-Control") != "no-store" {
		t.Fatalf("world status code=%d header=%v body=%s", code, header, body)
	}
	worldPrivacyNoLeak(t, "world status", body)
	var status map[string]any
	if json.Unmarshal([]byte(body), &status) != nil || status["minute"] != float64(30) || status["version"] != float64(3) {
		t.Fatalf("world status expected state wrong: %s", body)
	}
	scope, _ := status["scope"].(string)
	if scope == "" {
		t.Fatalf("world status missing scope: %s", body)
	}

	varsRaw := fmt.Sprintf(`{"sessionId":%q,"varsJson":%q,"source":"manual"}`, f.sid, `{"coins":2,"publicVar":"PUBLIC-VAR-CONTROL"}`)
	code, _, body = worldPrivacyRequest(t, f.handler, nil, "POST", "/api/sessions/vars", varsRaw)
	if code != 200 || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("vars write code=%d body=%s", code, body)
	}
	worldPrivacyNoLeak(t, "vars write", body)
	code, _, body = worldPrivacyRequest(t, f.handler, nil, "GET", "/api/sessions/vars/events?sessionId="+f.sid, "")
	if code != 200 || !strings.Contains(body, "PUBLIC-VAR-CONTROL") {
		t.Fatalf("vars events code=%d body=%s", code, body)
	}
	worldPrivacyNoLeak(t, "vars events", body)

	code, _, body = worldPrivacyRequest(t, f.handler, nil, "GET", "/api/sessions/detail?id="+f.sid, "")
	if code != 200 || !strings.Contains(body, "开场甲") || !strings.Contains(body, "PUBLIC-VAR-CONTROL") {
		t.Fatalf("session detail code=%d body=%s", code, body)
	}
	worldPrivacyNoLeak(t, "session detail", body)

	code, _, body = worldPrivacyRequest(t, f.handler, nil, "GET", "/api/usage?sessionId="+f.sid, "")
	if code != 200 || !strings.Contains(body, `"attempts"`) || !strings.Contains(body, `"activity"`) {
		t.Fatalf("usage activity code=%d body=%s", code, body)
	}
	worldPrivacyNoLeak(t, "usage activity", body)

	code, _, body = worldPrivacyRequest(t, f.handler, nil, "GET", "/api/turn/audit?sessionId="+f.sid, "")
	if code != 200 || !strings.Contains(body, `"audit"`) {
		t.Fatalf("turn audit code=%d body=%s", code, body)
	}
	worldPrivacyNoLeak(t, "turn audit", body)

	code, _, body = worldPrivacyRequest(t, f.handler, nil, "GET", "/api/sessions/export?id="+f.sid, "")
	if code != 200 || !strings.Contains(body, "开场甲") || !strings.Contains(body, "pi_tavern_session_id") {
		t.Fatalf("session export code=%d body=%s", code, body)
	}
	worldPrivacyNoLeak(t, "session export", body)

	beforeForge := worldPrivacyRead(t, f.st, f.sid)
	beforeKnowledge, err := f.st.WorldKnowledge(ctx, beforeForge.WorldAnchor, beforeForge.Minute, allowed)
	if err != nil {
		t.Fatalf("WorldKnowledge before forged note: %v", err)
	}
	beforeKnowledgeJSON, _ := json.Marshal(beforeKnowledge)
	code, _, body = worldPrivacyRequest(t, f.handler, f.op, "POST", "/api/sessions/world", statusRaw)
	if code != 200 {
		t.Fatalf("world status before forged note code=%d body=%s", code, body)
	}
	worldPrivacyNoLeak(t, "world status before forged note", body)
	var forgeStatus map[string]any
	if json.Unmarshal([]byte(body), &forgeStatus) != nil || forgeStatus["minute"] != float64(30) || forgeStatus["version"] != float64(3) {
		t.Fatalf("world status before forged note wrong: %s", body)
	}
	scope, _ = forgeStatus["scope"].(string)
	if scope == "" {
		t.Fatalf("world status before forged note missing scope: %s", body)
	}
	plainForge := fmt.Sprintf(`{"action":"apply","sessionId":%q,"scope":%q,"rule":%q,"subject":"forged","amount":0}`, f.sid, scope, world.RecordNote)
	extraForge := fmt.Sprintf(`{"action":"apply","sessionId":%q,"scope":%q,"rule":%q,"subject":"forged","amount":0,"knowledge":%q}`, f.sid, scope, world.RecordNote, fmt.Sprintf(`{"Text":%q}`, worldPrivacyForgeText))
	if !json.Valid([]byte(extraForge)) {
		t.Fatal("malformed forgery fixture")
	}
	code, _, body = worldPrivacyRequest(t, f.handler, nil, "POST", "/api/sessions/world", extraForge)
	if code != 403 || !strings.Contains(body, "denied") {
		t.Fatalf("unauthenticated recordNote code=%d body=%s", code, body)
	}
	worldPrivacyNoLeak(t, "unauthenticated recordNote", body)
	for _, raw := range []string{plainForge, extraForge} {
		code, _, body = worldPrivacyRequest(t, f.handler, f.op, "POST", "/api/sessions/world", raw)
		if code != 400 || !strings.Contains(body, "invalid_shape") {
			t.Fatalf("forged recordNote code=%d body=%s", code, body)
		}
		worldPrivacyNoLeak(t, "forged recordNote", body)
	}

	afterForge := worldPrivacyRead(t, f.st, f.sid)
	if afterForge.WorldAnchor != beforeForge.WorldAnchor {
		t.Fatalf("forged recordNote changed anchor: got %+v want %+v", afterForge.WorldAnchor, beforeForge.WorldAnchor)
	}
	afterKnowledge, err := f.st.WorldKnowledge(ctx, afterForge.WorldAnchor, afterForge.Minute, allowed)
	if err != nil {
		t.Fatalf("WorldKnowledge after forged note: %v", err)
	}
	afterKnowledgeJSON, _ := json.Marshal(afterKnowledge)
	if !bytes.Equal(beforeKnowledgeJSON, afterKnowledgeJSON) || strings.Contains(string(afterKnowledgeJSON), worldPrivacyForgeText) {
		t.Fatalf("forged recordNote changed knowledge: before=%s after=%s", beforeKnowledgeJSON, afterKnowledgeJSON)
	}
	code, _, body = worldPrivacyRequest(t, f.handler, f.op, "POST", "/api/sessions/world", statusRaw)
	if code != 200 {
		t.Fatalf("world status after reject code=%d body=%s", code, body)
	}
	var afterStatus map[string]any
	if json.Unmarshal([]byte(body), &afterStatus) != nil || afterStatus["minute"] != float64(30) || afterStatus["version"] != float64(3) || afterStatus["scope"] != scope {
		t.Fatalf("world status after reject changed: %s", body)
	}
	worldPrivacyNoLeak(t, "world status after reject", body)
}
