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

	inspect := func(present []string) map[string]any {
		return post(map[string]any{"action": "inspect", "sessionId": f.sid, "present": present}, 200, true)
	}
	scopeOf := func(res map[string]any) string {
		t.Helper()
		scope, _ := res["scope"].(string)
		if scope == "" {
			t.Fatalf("response missing scope: %v", res)
		}
		return scope
	}

	// Non-desktop rejected with 403
	post(map[string]any{"action": "inspect", "sessionId": f.sid, "present": []string{}}, 403, false)

	// Unknown field rejected with 400
	post(map[string]any{"action": "inspect", "sessionId": f.sid, "extra": 1}, 400, true)

	const secretVal = "SEALED-SENTINEL-7741"
	const secretSpeech = "WHISPER-SENTINEL-9920"
	pair := []string{"player", "clerk"}

	// Every write action requires a non-empty scope; omitting it is 400 invalid_shape.
	for _, action := range []string{"recordFact", "record_fact", "recordSpeech", "record_speech",
		"lock", "unlock", "revise", "propose", "decide"} {
		errRes := post(map[string]any{
			"action": action, "sessionId": f.sid, "present": pair,
			"factId": "fact.sealed", "subject": "letter", "predicate": "sealedContent", "value": secretVal,
			"speaker": "clerk", "text": secretSpeech, "targetFactId": "fact.sealed",
			"baseRevision": 1, "proposalId": "prop-missing-scope", "decision": "accepted",
		}, 400, true)
		if errRes["error"] != "invalid_shape" {
			t.Fatalf("action %s without scope: %v", action, errRes)
		}
	}

	// A scope that was never issued is rejected as stale.
	post(map[string]any{
		"action": "recordFact", "sessionId": f.sid, "present": pair, "scope": "k-never-issued",
		"factId": "fact.sealed", "subject": "letter", "predicate": "sealedContent", "value": secretVal,
	}, 409, true)

	// Record private fact visible only to ["player","clerk"] using the scope from inspect.
	writeScope := scopeOf(inspect(pair))
	res := post(map[string]any{
		"action": "recordFact", "sessionId": f.sid, "present": pair, "scope": writeScope,
		"factId": "fact.sealed", "subject": "letter", "predicate": "sealedContent", "value": secretVal,
	}, 200, true)
	if len(res["facts"].([]any)) != 1 {
		t.Fatalf("expected 1 visible fact for authorized pair, got %v", res["facts"])
	}
	rotated := scopeOf(res)
	if rotated == writeScope {
		t.Fatalf("expected scope rotation after write, got %q", rotated)
	}

	// Reusing the previous scope after the anchor advanced is 409 stale_target.
	post(map[string]any{
		"action": "recordSpeech", "sessionId": f.sid, "present": pair, "scope": writeScope,
		"speaker": "clerk", "text": secretSpeech,
	}, 409, true)

	// Record private speech with the rotated scope.
	speechRes := post(map[string]any{
		"action": "recordSpeech", "sessionId": f.sid, "present": pair, "scope": rotated,
		"speaker": "clerk", "text": secretSpeech,
	}, 200, true)
	writeScope = scopeOf(speechRes)

	// Authorized pair sees both
	pairView := inspect(pair)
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
		"action": "propose", "sessionId": f.sid, "present": pair, "scope": writeScope,
		"targetFactId": "fact.sealed", "baseRevision": 1, "value": "UPDATED-SEALED-1122",
	}, 200, true)
	props := propRes["proposals"].([]any)
	if len(props) != 1 {
		t.Fatalf("expected 1 proposal, got %v", props)
	}
	propID := props[0].(map[string]any)["proposalId"].(string)
	writeScope = scopeOf(propRes)

	// Messenger cannot see private proposal count or ID
	msgView := inspect([]string{"messenger"})
	if len(msgView["proposals"].([]any)) != 0 {
		t.Fatalf("messenger saw private proposal: %v", msgView["proposals"])
	}

	decRes := post(map[string]any{
		"action": "decide", "sessionId": f.sid, "present": pair, "scope": writeScope,
		"proposalId": propID, "targetFactId": "fact.sealed", "baseRevision": 1, "decision": "accepted",
	}, 200, true)
	facts := decRes["facts"].([]any)
	if facts[0].(map[string]any)["value"] != "UPDATED-SEALED-1122" {
		t.Fatalf("proposal accept did not update fact: %v", facts)
	}
	writeScope = scopeOf(decRes)

	// Lock -> subsequent revise rejected 409 -> unlock -> revise succeeds
	lockRes := post(map[string]any{
		"action": "lock", "sessionId": f.sid, "present": pair, "scope": writeScope,
		"factId": "fact.sealed", "baseRevision": 2,
	}, 200, true)
	writeScope = scopeOf(lockRes)
	post(map[string]any{
		"action": "revise", "sessionId": f.sid, "present": pair, "scope": writeScope,
		"factId": "fact.sealed", "baseRevision": 3, "value": "BLOCKED-BY-LOCK",
	}, 409, true)
	unlockRes := post(map[string]any{
		"action": "unlock", "sessionId": f.sid, "present": pair, "scope": writeScope,
		"factId": "fact.sealed", "baseRevision": 3,
	}, 200, true)
	writeScope = scopeOf(unlockRes)
	unlockedRes := post(map[string]any{
		"action": "revise", "sessionId": f.sid, "present": pair, "scope": writeScope,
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
