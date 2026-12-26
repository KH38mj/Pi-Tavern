package webui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

type extensionUIFakeRuntime struct {
	resp pirpc.ExtensionUIResponse
	got  bool
}

func (f *extensionUIFakeRuntime) GetStatus(context.Context) pirpc.Status {
	return pirpc.Status{Available: true}
}
func (f *extensionUIFakeRuntime) ListModels(context.Context) ([]pirpc.ModelInfo, string, error) {
	return []pirpc.ModelInfo{{ID: "qa/qa-model", Provider: "qa", ModelID: "qa-model"}}, "qa/qa-model", nil
}
func (f *extensionUIFakeRuntime) SelectModel(context.Context, string) (string, error) {
	return "qa/qa-model", nil
}
func (f *extensionUIFakeRuntime) CaptureResourceApproval() (*pirpc.ResourceApproval, error) {
	return nil, nil
}
func (f *extensionUIFakeRuntime) CaptureResourceApprovalForScope(_ pirpc.ResourceScope) (*pirpc.ResourceApproval, error) {
	return nil, nil
}
func (f *extensionUIFakeRuntime) Close()                      {}
func (f *extensionUIFakeRuntime) Abort(context.Context) error { return nil }
func (f *extensionUIFakeRuntime) RunTurn(ctx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
	if req.Callbacks.OnExtensionUIRequest == nil {
		return pirpc.TurnResult{}, fmt.Errorf("missing ui callback")
	}
	resp, _ := req.Callbacks.OnExtensionUIRequest(pirpc.ExtensionUIRequest{ID: "ui-req-1", Method: "input", Title: "Approval", Placeholder: "value"})
	f.resp = resp
	f.got = true
	return pirpc.TurnResult{FinalText: "dialog accepted"}, nil
}

func TestChatStreamExtensionUIDialogResponseAndStaleRejection(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ui.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{"name": "UI卡", "description": "测试", "first_mes": "你好"},
	})
	if err := os.WriteFile(filepath.Join(tmp, "uicard.json"), cardBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan: %v %d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveSettings(ctx, store.AppSettings{ProviderType: "openai", BaseURL: "http://127.0.0.1:1/v1", APIKey: "sk-fixture", DefaultModel: "qa/qa-model", UserName: "玩家", Temperature: 0.7, RuntimeMode: "pi_rpc"}); err != nil {
		t.Fatal(err)
	}
	sess, err := st.CreateSession(ctx, "ui_session", summaries[0].ID, "UI会话", "你好", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	fake := &extensionUIFakeRuntime{}
	h := NewHandlerWithOptions(st, Options{PiRuntime: fake, AllowLoopbackUpstream: true})
	srv := httptest.NewServer(h)
	defer srv.Close()

	body, _ := json.Marshal(map[string]any{"sessionId": sess.ID, "content": "hello", "model": "qa/qa-model"})
	res, err := http.Post(srv.URL+"/api/chat/stream", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 4096), 1<<20)
	sawUI := false
	sawDone := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			break
		}
		var ev map[string]any
		if json.Unmarshal([]byte(payload), &ev) != nil {
			continue
		}
		if ev["type"] == "done" {
			sawDone = true
		}
		if ev["type"] != "extension_ui" {
			continue
		}
		sawUI = true
		// Stale session id must be rejected while pending.
		stale, _ := json.Marshal(map[string]any{"id": "ui-req-1", "sessionId": "other-session", "value": "wrong"})
		staleRes, err := http.Post(srv.URL+"/api/pi/extension-ui-response", "application/json", bytes.NewReader(stale))
		if err != nil {
			t.Fatal(err)
		}
		staleRes.Body.Close()
		if staleRes.StatusCode != http.StatusConflict {
			t.Fatalf("stale session response status=%d", staleRes.StatusCode)
		}
		answer, _ := json.Marshal(map[string]any{"id": "ui-req-1", "sessionId": sess.ID, "value": "accepted-value"})
		ansRes, err := http.Post(srv.URL+"/api/pi/extension-ui-response", "application/json", bytes.NewReader(answer))
		if err != nil {
			t.Fatal(err)
		}
		ansRes.Body.Close()
		if ansRes.StatusCode != http.StatusOK {
			t.Fatalf("valid response status=%d", ansRes.StatusCode)
		}
	}
	if !sawUI || !sawDone {
		t.Fatalf("expected extension_ui and done events, ui=%v done=%v", sawUI, sawDone)
	}
	if !fake.got || fake.resp.Value == nil || *fake.resp.Value != "accepted-value" || fake.resp.Cancelled {
		t.Fatalf("dialog response not delivered: %+v", fake.resp)
	}
	// Late duplicate after resolution is rejected.
	late, _ := json.Marshal(map[string]any{"id": "ui-req-1", "sessionId": sess.ID, "value": "too-late"})
	lateRes, err := http.Post(srv.URL+"/api/pi/extension-ui-response", "application/json", bytes.NewReader(late))
	if err != nil {
		t.Fatal(err)
	}
	lateRes.Body.Close()
	if lateRes.StatusCode != http.StatusConflict {
		t.Fatalf("late response status=%d", lateRes.StatusCode)
	}
}
