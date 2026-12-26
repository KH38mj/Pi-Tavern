package webui

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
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

// TestStrictViewUISessionSwitchFinalModelHTTPRegression drives the real WebUI
// DOM in headless Chromium with DesktopOperator.Preload() across 3 independent
// sessions A, B, C on the same card (without manually passing strictView over
// HTTP) and asserts on the final HTTP request bodies sent to the loopback
// OpenAI-compatible upstream:
//   - A(strict ON, clerk) -> B(first visit: public-only) -> B(messenger) ->
//     B(player, clerk) -> B(revoke) produces [false, false, true, false] for
//     B's private sentinel and zero un-annotated history leaks.
//   - B(strict OFF) -> A(restored strict ON) -> C(first visit) MUST keep C in
//     strict mode (public-only, never downgraded to "严格视角: 关") and MUST
//     NOT leak C's un-annotated history marker into the final model HTTP body.
func TestStrictViewUISessionSwitchFinalModelHTTPRegression(t *testing.T) {
	pyBin, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available for real UI browser regression")
	}
	if err := exec.Command(pyBin, "-c", "import playwright.sync_api").Run(); err != nil {
		t.Skipf("playwright python package not available: %v", err)
	}

	const (
		sentinelB    = "W7-UI-B-PRIVATE-SENTINEL-8419"
		histMarkerB  = "UNANNOTATED-HIST-B-7711"
		histMarkerC  = "UNANNOTATED-HIST-C-9922"
	)

	var (
		mu       sync.Mutex
		captured []string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/models") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"mock-model","object":"model"}]}`))
			return
		}
		mu.Lock()
		captured = append(captured, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-ui\",\"object\":\"chat.completion.chunk\",\"created\":0,\"model\":\"mock-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":null}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-ui\",\"object\":\"chat.completion.chunk\",\"created\":0,\"model\":\"mock-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	ctx := context.Background()
	tmp := t.TempDir()
	cardsDir := filepath.Join(tmp, "cards")
	if err := os.MkdirAll(cardsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cardPath := filepath.Join(cardsDir, "synthetic-script-card.json")
	writeSyntheticScriptCard(t, cardPath, "console.log('ui-strict')")
	summaries, _, err := card.ScanDirectory(ctx, cardsDir, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: err=%v count=%d", err, len(summaries))
	}
	st, err := store.Open(filepath.Join(tmp, "ui_strict_view.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatal(err)
	}
	cardID := summaries[0].ID

	// Create 3 independent sessions A, B, C on the same card. B and C carry
	// un-annotated history markers that are only excluded when strictView=true.
	sessA, sessB, sessC := "sess_ui_a", "sess_ui_b", "sess_ui_c"
	if _, err := st.CreateSessionWithSwipes(ctx, sessA, cardID, "会话A", []string{"A开场白"}, 0, `{}`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSessionWithSwipes(ctx, sessB, cardID, "会话B", []string{"B开场 " + histMarkerB}, 0, `{}`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSessionWithSwipes(ctx, sessC, cardID, "会话C", []string{"C开场 " + histMarkerC}, 0, `{}`); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	origin := "http://" + ln.Addr().String()
	op, err := NewDesktopOperator(origin)
	if err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	handler := NewHandlerWithOptions(st, Options{Operator: op, AllowLoopbackUpstream: true})
	srv := httptest.NewUnstartedServer(handler)
	srv.Listener = ln
	srv.Start()
	defer srv.Close()

	// Configure settings to point to loopback mock upstream.
	cfgBody, _ := json.Marshal(map[string]any{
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
	cfgReq := httptest.NewRequest(http.MethodPost, "/api/settings", strings.NewReader(string(cfgBody)))
	cfgReq.Header.Set("Content-Type", "application/json")
	cfgW := httptest.NewRecorder()
	handler.ServeHTTP(cfgW, cfgReq)
	if cfgW.Code != http.StatusOK {
		t.Fatalf("POST /api/settings status=%d body=%s", cfgW.Code, cfgW.Body.String())
	}

	postKnowledge := func(body any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(body)
		r := operatorRequest(op, http.MethodPost, "/api/sessions/world/knowledge")
		r.Host = strings.TrimPrefix(origin, "http://")
		r.Header.Set("Origin", origin)
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		r.ContentLength = int64(len(raw))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("world/knowledge status=%d body=%s", w.Code, w.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}

	// Give A, B, C valid world anchors; record private sentinel ONLY in B for ["player", "clerk"].
	for _, item := range []struct {
		sid     string
		present []string
		factID  string
		value   string
	}{
		{sessA, []string{}, "fact.pub_a", "open_a"},
		{sessB, []string{"player", "clerk"}, "fact.sealed_b", sentinelB},
		{sessC, []string{}, "fact.pub_c", "open_c"},
	} {
		ins := postKnowledge(map[string]any{
			"action":    "inspect",
			"sessionId": item.sid,
			"present":   item.present,
		})
		scope, _ := ins["scope"].(string)
		if scope == "" {
			t.Fatalf("missing scope for %s: %v", item.sid, ins)
		}
		postKnowledge(map[string]any{
			"action":    "recordFact",
			"sessionId": item.sid,
			"present":   item.present,
			"scope":     scope,
			"factId":    item.factID,
			"subject":   "letter",
			"predicate": "sealedBody",
			"value":     item.value,
		})
	}

	// Drive the real WebUI in headless Chromium using the production DesktopOperator.Preload().
	pyScript := `
import sys
from playwright.sync_api import sync_playwright

origin = sys.argv[1]
preload = sys.argv[2]

def ensure_popover_open(page):
    if not page.locator('#composerContextPopover').evaluate('el => el.matches(":popover-open")'):
        page.click('#composerContextPill')
        page.wait_for_function('() => document.querySelector("#composerContextPopover").matches(":popover-open")')

def switch_session(page, title):
    # Dismiss popover if open so sidebar clicks are unobstructed.
    if page.locator('#composerContextPopover').evaluate('el => el.matches(":popover-open")'):
        page.keyboard.press('Escape')
    page.locator('#projectTree .thread-title', has_text=title).click()
    page.wait_for_function(
        '(want) => document.querySelector("#projectTree .thread-item.is-active .thread-title")?.textContent?.trim() === want && !document.querySelector("#btnSend").disabled',
        arg=title,
    )

def send_turn(page, text):
    if page.locator('#composerContextPopover').evaluate('el => el.matches(":popover-open")'):
        page.keyboard.press('Escape')
    before = page.locator('#messageList .msg-row').count()
    page.fill('#composerInput', text)
    page.click('#btnSend')
    page.wait_for_function(
        '(prev) => document.querySelectorAll("#messageList .msg-row").length >= prev + 2 && document.querySelector("#btnSend").textContent.includes("发送")',
        arg=before,
    )

with sync_playwright() as p:
    browser = p.chromium.launch(headless=True, args=['--no-sandbox'])
    context = browser.new_context(viewport={'width': 1280, 'height': 800})
    context.add_init_script(preload)
    page = context.new_page()
    page.goto(origin + '/', wait_until='networkidle')
    page.wait_for_selector('#projectTree .thread-title')

    # 1. Session A: enable strict mode, set clerk, send once.
    switch_session(page, '会话A')
    ensure_popover_open(page)
    page.check('#strictViewToggle')
    page.fill('#strictPresentCustomInput', 'clerk')
    send_turn(page, 'A局检查')

    # 2. Switch A -> B (first visit): must stay strict, public-only, input cleared.
    switch_session(page, '会话B')
    pill_b = page.locator('#composerContextPill').text_content() or ''
    assert '严格视角: 仅公开' in pill_b and '严格视角: 关' not in pill_b, f'unexpected B pill: {pill_b}'
    ensure_popover_open(page)
    assert page.is_checked('#strictViewToggle'), 'B must stay strict on first switch'
    assert page.input_value('#strictPresentCustomInput') == '', 'B input must be empty'
    send_turn(page, 'B局公开查询')

    # 3. B unauthorized messenger -> B authorized player, clerk -> B revoke.
    ensure_popover_open(page)
    page.fill('#strictPresentCustomInput', 'messenger')
    send_turn(page, 'B局信使查询')

    ensure_popover_open(page)
    page.fill('#strictPresentCustomInput', 'player, clerk')
    send_turn(page, 'B局店员核对')

    ensure_popover_open(page)
    page.click('#btnStrictPresentClear')
    send_turn(page, 'B局撤回后查询')

    # 4. In B, explicitly turn strict OFF.
    ensure_popover_open(page)
    page.uncheck('#strictViewToggle')
    pill_b_off = page.locator('#composerContextPill').text_content() or ''
    assert '严格视角: 关' in pill_b_off, f'expected B strict OFF pill, got: {pill_b_off}'

    # 5. Switch back to A: must restore A strict ON + clerk.
    switch_session(page, '会话A')
    ensure_popover_open(page)
    assert page.is_checked('#strictViewToggle'), 'A must restore strict ON'
    assert page.input_value('#strictPresentCustomInput') == 'clerk', 'A must restore clerk'

    # 6. First switch from A to unvisited C: MUST NOT downgrade to "严格视角: 关".
    switch_session(page, '会话C')
    pill_c = page.locator('#composerContextPill').text_content() or ''
    assert '严格视角: 仅公开' in pill_c and '严格视角: 关' not in pill_c, f'C downgraded unexpectedly: {pill_c}'
    ensure_popover_open(page)
    assert page.is_checked('#strictViewToggle'), 'C must stay strict ON when switched from strict A'
    assert page.input_value('#strictPresentCustomInput') == '', 'C input must be empty'
    send_turn(page, 'C局首次查询')

    # 7. Send a second time in C (still strict ON, public-only).
    send_turn(page, 'C局二次查询')

    # 8. Positive control: explicitly turn strict OFF in C -> un-annotated history IS sent;
    # then turn strict back ON -> un-annotated history is excluded again.
    ensure_popover_open(page)
    page.uncheck('#strictViewToggle')
    send_turn(page, 'C局关闭严格视角查询')

    ensure_popover_open(page)
    page.check('#strictViewToggle')
    send_turn(page, 'C局恢复严格视角查询')

    browser.close()
`
	cmd := exec.Command(pyBin, "-c", pyScript, origin, op.Preload())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("real UI Playwright driver failed: %v\noutput:\n%s", err, string(out))
	}

	mu.Lock()
	reqs := append([]string(nil), captured...)
	mu.Unlock()

	if len(reqs) != 9 {
		t.Fatalf("expected 9 final upstream model HTTP requests, got %d", len(reqs))
	}

	// Request 0: A (strict ON, clerk) -> no B sentinel, no B/C un-annotated history.
	if strings.Contains(reqs[0], sentinelB) || strings.Contains(reqs[0], histMarkerB) || strings.Contains(reqs[0], histMarkerC) {
		t.Fatalf("session A leaked foreign marker: %s", reqs[0])
	}

	// Requests 1..4: B public / messenger / player,clerk / revoke -> [false, false, true, false].
	bSentinelHits := []bool{
		strings.Contains(reqs[1], sentinelB),
		strings.Contains(reqs[2], sentinelB),
		strings.Contains(reqs[3], sentinelB),
		strings.Contains(reqs[4], sentinelB),
	}
	wantBSentinel := []bool{false, false, true, false}
	if !reflect.DeepEqual(bSentinelHits, wantBSentinel) {
		t.Fatalf("B sentinel hits = %v, want %v", bSentinelHits, wantBSentinel)
	}
	for i := 1; i <= 4; i++ {
		if strings.Contains(reqs[i], histMarkerB) {
			t.Fatalf("B strict request #%d leaked un-annotated history marker %s", i, histMarkerB)
		}
	}

	// Requests 5..8: C after A(strict ON) -> B(strict OFF) -> A -> C:
	// [first visit strict ON, second send strict ON, explicit strict OFF positive control, re-enabled strict ON]
	// MUST be [false, false, true, false] (never leaking on first visit after A->B(OFF)->A->C).
	cHistHits := []bool{
		strings.Contains(reqs[5], histMarkerC),
		strings.Contains(reqs[6], histMarkerC),
		strings.Contains(reqs[7], histMarkerC),
		strings.Contains(reqs[8], histMarkerC),
	}
	wantCHist := []bool{false, false, true, false}
	if !reflect.DeepEqual(cHistHits, wantCHist) {
		t.Fatalf("C un-annotated history hits after A->B(OFF)->A->C = %v, want %v", cHistHits, wantCHist)
	}
	for i := 5; i <= 8; i++ {
		if strings.Contains(reqs[i], sentinelB) {
			t.Fatalf("C request #%d leaked B sentinel %s", i, sentinelB)
		}
	}
}
