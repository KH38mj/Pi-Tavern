package webui

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestStrictViewDualSessionFinalModelRequestRegression captures the final HTTP
// request bodies sent to a loopback OpenAI-compatible upstream across two
// sessions (A and B) sharing the same card, where only B contains a private
// fact visible to ["player", "clerk"]. Verifies:
// - A -> B -> A isolation (unconfirmed B public-only [] sees zero sentinel)
// - unauthorized participant ["messenger"] in B sees zero sentinel
// - explicit grant ["player", "clerk"] in B sees the sentinel
// - revocation back to [] (both normal send and regenerate) sees zero sentinel
// - --web mode (no desktop operator header) cannot use strictView or world knowledge
func TestStrictViewDualSessionFinalModelRequestRegression(t *testing.T) {
	const sentinel = "W7-DUAL-SESSION-PRIVATE-SENTINEL-8419"

	var (
		mu       sync.Mutex
		captured []string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = append(captured, string(raw))
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/models") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"mock-model","object":"model"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":0,\"model\":\"mock-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":null}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":0,\"model\":\"mock-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	f := newMessageStateFixture(t)
	sessA, sessB := f.sid, f.otherSID

	// Configure settings to point at loopback mock upstream in direct mode.
	cfgBody, err := json.Marshal(map[string]any{
		"runtimeMode":         "direct",
		"providerType":        "openai",
		"apiKey":              "test-key",
		"baseUrl":             upstream.URL + "/v1",
		"defaultModel":        "mock-model",
		"models":              []string{"mock-model"},
		"magicContextEnabled": false,
		"contextWindow":       65536,
		"contextRetry":        false,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgReq := httptest.NewRequest(http.MethodPost, "/api/settings", strings.NewReader(string(cfgBody)))
	cfgReq.Header.Set("Content-Type", "application/json")
	cfgW := httptest.NewRecorder()
	f.handler.ServeHTTP(cfgW, cfgReq)
	if cfgW.Code != http.StatusOK {
		t.Fatalf("POST /api/settings status=%d body=%s", cfgW.Code, cfgW.Body.String())
	}

	postKnowledge := func(body any, auth bool, wantCode int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		op := f.op
		if !auth {
			op = nil
		}
		r := operatorRequest(op, http.MethodPost, "/api/sessions/world/knowledge")
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		r.ContentLength = int64(len(raw))
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		if w.Code != wantCode {
			t.Fatalf("world/knowledge want %d got %d body=%s", wantCode, w.Code, w.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}

	// Initialize a public fact in session A so A has a valid world anchor (no private sentinel).
	inspectA := postKnowledge(map[string]any{
		"action":    "inspect",
		"sessionId": sessA,
		"present":   []string{},
	}, true, http.StatusOK)
	scopeA, _ := inspectA["scope"].(string)
	if scopeA == "" {
		t.Fatalf("missing scope from inspectA: %v", inspectA)
	}
	postKnowledge(map[string]any{
		"action":    "recordFact",
		"sessionId": sessA,
		"present":   []string{},
		"scope":     scopeA,
		"factId":    "fact.public_a",
		"subject":   "shop",
		"predicate": "status",
		"value":     "open",
	}, true, http.StatusOK)

	// Record private fact ONLY in session B, visible only to ["player", "clerk"].
	inspectB := postKnowledge(map[string]any{
		"action":    "inspect",
		"sessionId": sessB,
		"present":   []string{"player", "clerk"},
	}, true, http.StatusOK)
	scopeB, _ := inspectB["scope"].(string)
	if scopeB == "" {
		t.Fatalf("missing scope from inspectB: %v", inspectB)
	}
	postKnowledge(map[string]any{
		"action":    "recordFact",
		"sessionId": sessB,
		"present":   []string{"player", "clerk"},
		"scope":     scopeB,
		"factId":    "fact.sealed_b",
		"subject":   "letter",
		"predicate": "sealedBody",
		"value":     sentinel,
	}, true, http.StatusOK)

	streamTurn := func(sessionID, content string, regenerate, strictView bool, present []string, auth bool, wantCode int) string {
		t.Helper()
		mu.Lock()
		before := len(captured)
		mu.Unlock()

		payload := map[string]any{
			"sessionId":  sessionID,
			"content":    content,
			"model":      "mock-model",
			"regenerate": regenerate,
		}
		if strictView {
			payload["strictView"] = true
			payload["present"] = present
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		op := f.op
		if !auth {
			op = nil
		}
		r := operatorRequest(op, http.MethodPost, "/api/chat/stream")
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		r.ContentLength = int64(len(raw))
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		if w.Code != wantCode {
			t.Fatalf("chat/stream(session=%s, strict=%v, present=%v, auth=%v) want %d got %d body=%s",
				sessionID, strictView, present, auth, wantCode, w.Code, w.Body.String())
		}
		mu.Lock()
		defer mu.Unlock()
		if wantCode != http.StatusOK {
			if len(captured) != before {
				t.Fatalf("denied request must not hit upstream model, got %d new requests", len(captured)-before)
			}
			return ""
		}
		if len(captured) <= before {
			t.Fatalf("expected upstream model request for session=%s, got none; sse=%s", sessionID, w.Body.String())
		}
		return captured[len(captured)-1]
	}

	// 1. Session A with strictView=true, present=["clerk"]: zero B sentinel.
	reqA1 := streamTurn(sessA, "检查柜台状态", false, true, []string{"clerk"}, true, http.StatusOK)
	if strings.Contains(reqA1, sentinel) {
		t.Fatalf("session A leaked session B sentinel: %s", reqA1)
	}

	// 2. Switch A -> B: unconfirmed view defaults to public/unknown present=[]: zero sentinel.
	reqBPublic := streamTurn(sessB, "现在公开状态是什么", false, true, []string{}, true, http.StatusOK)
	if strings.Contains(reqBPublic, sentinel) {
		t.Fatalf("session B public/unknown [] leaked private sentinel: %s", reqBPublic)
	}

	// 3. Session B with unauthorized present=["messenger"]: zero sentinel.
	reqBMessenger := streamTurn(sessB, "信使看到了什么", false, true, []string{"messenger"}, true, http.StatusOK)
	if strings.Contains(reqBMessenger, sentinel) {
		t.Fatalf("session B messenger leaked private sentinel: %s", reqBMessenger)
	}

	// 4. Session B with explicit grant present=["player","clerk"]: MUST contain sentinel.
	reqBGranted := streamTurn(sessB, "店员核对封内内容", false, true, []string{"player", "clerk"}, true, http.StatusOK)
	if !strings.Contains(reqBGranted, sentinel) {
		t.Fatalf("session B explicit grant [player, clerk] missing sentinel: %s", reqBGranted)
	}

	// 5. Session B after revocation back to public [] (normal send AND regenerate): zero sentinel.
	reqBRevoked := streamTurn(sessB, "撤回视角后再问一次", false, true, []string{}, true, http.StatusOK)
	if strings.Contains(reqBRevoked, sentinel) {
		t.Fatalf("session B after revoke [] leaked private sentinel: %s", reqBRevoked)
	}
	reqBRegen := streamTurn(sessB, "", true, true, []string{}, true, http.StatusOK)
	if strings.Contains(reqBRegen, sentinel) {
		t.Fatalf("session B regenerate after revoke [] leaked private sentinel: %s", reqBRegen)
	}

	// 6. Switch B -> A (A -> B -> A): A with ["clerk"] still sees zero B sentinel.
	reqA2 := streamTurn(sessA, "回到 A 局继续", false, true, []string{"clerk"}, true, http.StatusOK)
	if strings.Contains(reqA2, sentinel) {
		t.Fatalf("session A after B->A leaked session B sentinel: %s", reqA2)
	}

	// 7. --web mode (no desktop operator credential) cannot use strictView or world knowledge.
	streamTurn(sessB, "web 模式尝试严格视角", false, true, []string{"player", "clerk"}, false, http.StatusForbidden)
	postKnowledge(map[string]any{
		"action":    "inspect",
		"sessionId": sessB,
		"present":   []string{"player", "clerk"},
	}, false, http.StatusForbidden)
}
