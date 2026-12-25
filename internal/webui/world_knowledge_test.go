package webui

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWorldKnowledgeHTTPPermissionsAndPrivacy(t *testing.T) {
	f := newMessageStateFixture(t)
	post := func(body any, code int, auth bool) map[string]any {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		op := f.op
		if !auth {
			op = nil
		}
		r := operatorRequest(op, "POST", "/api/sessions/world/knowledge")
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		r.ContentLength = int64(len(raw))
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		var out map[string]any
		if w.Code != code || json.Unmarshal(w.Body.Bytes(), &out) != nil || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("expected %d got %d body=%s", code, w.Code, w.Body.String())
		}
		return out
	}

	// Non-desktop rejected with 403
	post(map[string]any{"action": "inspect", "sessionId": f.sid, "present": []string{}}, 403, false)

	// Unknown field rejected with 400
	post(map[string]any{"action": "inspect", "sessionId": f.sid, "extra": 1}, 400, true)

	const secretVal = "SEALED-SENTINEL-7741"
	const secretSpeech = "WHISPER-SENTINEL-9920"

	// Record private fact visible only to ["player","clerk"]
	res := post(map[string]any{
		"action": "recordFact", "sessionId": f.sid, "present": []string{"player", "clerk"},
		"factId": "fact.sealed", "subject": "letter", "predicate": "sealedContent", "value": secretVal,
	}, 200, true)
	if len(res["facts"].([]any)) != 1 {
		t.Fatalf("expected 1 visible fact for authorized pair, got %v", res["facts"])
	}

	// Record private speech
	post(map[string]any{
		"action": "recordSpeech", "sessionId": f.sid, "present": []string{"player", "clerk"},
		"speaker": "clerk", "text": secretSpeech,
	}, 200, true)

	// Authorized pair sees both
	pairView := post(map[string]any{
		"action": "inspect", "sessionId": f.sid, "present": []string{"player", "clerk"},
	}, 200, true)
	pairJSON, _ := json.Marshal(pairView)
	if !strings.Contains(string(pairJSON), secretVal) || !strings.Contains(string(pairJSON), secretSpeech) {
		t.Fatalf("authorized pair missing expected content: %s", pairJSON)
	}

	// Unauthorized messenger & unknown [] see zero sentinels
	for _, pres := range [][]string{{"messenger"}, {}} {
		hidden := post(map[string]any{
			"action": "inspect", "sessionId": f.sid, "present": pres,
		}, 200, true)
		hiddenJSON, _ := json.Marshal(hidden)
		if strings.Contains(string(hiddenJSON), secretVal) || strings.Contains(string(hiddenJSON), secretSpeech) || strings.Contains(string(hiddenJSON), "fact.sealed") {
			t.Fatalf("unauthorized present=%v leaked private data: %s", pres, hiddenJSON)
		}
	}

	// Propose + decide lifecycle through HTTP
	propRes := post(map[string]any{
		"action": "propose", "sessionId": f.sid, "present": []string{"player", "clerk"},
		"targetFactId": "fact.sealed", "baseRevision": 1, "value": "UPDATED-SEALED-1122",
	}, 200, true)
	props := propRes["proposals"].([]any)
	if len(props) != 1 {
		t.Fatalf("expected 1 proposal, got %v", props)
	}
	propID := props[0].(map[string]any)["proposalId"].(string)

	// Messenger cannot see private proposal count or ID
	msgView := post(map[string]any{
		"action": "inspect", "sessionId": f.sid, "present": []string{"messenger"},
	}, 200, true)
	if len(msgView["proposals"].([]any)) != 0 {
		t.Fatalf("messenger saw private proposal: %v", msgView["proposals"])
	}

	decRes := post(map[string]any{
		"action": "decide", "sessionId": f.sid, "present": []string{"player", "clerk"},
		"proposalId": propID, "targetFactId": "fact.sealed", "baseRevision": 1, "decision": "accepted",
	}, 200, true)
	facts := decRes["facts"].([]any)
	if facts[0].(map[string]any)["value"] != "UPDATED-SEALED-1122" {
		t.Fatalf("proposal accept did not update fact: %v", facts)
	}

	// Lock -> subsequent revise rejected 409 -> unlock -> revise succeeds
	post(map[string]any{
		"action": "lock", "sessionId": f.sid, "present": []string{"player", "clerk"},
		"factId": "fact.sealed", "baseRevision": 2,
	}, 200, true)
	post(map[string]any{
		"action": "revise", "sessionId": f.sid, "present": []string{"player", "clerk"},
		"factId": "fact.sealed", "baseRevision": 3, "value": "BLOCKED-BY-LOCK",
	}, 409, true)
	post(map[string]any{
		"action": "unlock", "sessionId": f.sid, "present": []string{"player", "clerk"},
		"factId": "fact.sealed", "baseRevision": 3,
	}, 200, true)
	unlockedRes := post(map[string]any{
		"action": "revise", "sessionId": f.sid, "present": []string{"player", "clerk"},
		"factId": "fact.sealed", "baseRevision": 4, "value": "AFTER-UNLOCK-3344",
	}, 200, true)
	if unlockedRes["facts"].([]any)[0].(map[string]any)["value"] != "AFTER-UNLOCK-3344" {
		t.Fatalf("revise after unlock failed: %v", unlockedRes["facts"])
	}

	// Strict chat stream without desktop operator credential rejected 403
	sr := operatorRequest(nil, "POST", "/api/chat/stream")
	sbody := `{"sessionId":"` + f.sid + `","content":"hi","strictView":true,"present":["messenger"]}`
	sr.Body = io.NopCloser(strings.NewReader(sbody))
	sr.ContentLength = int64(len(sbody))
	sw := httptest.NewRecorder()
	f.handler.ServeHTTP(sw, sr)
	if sw.Code != 403 {
		t.Fatalf("expected 403 for unauthenticated strictView stream, got %d", sw.Code)
	}
}
