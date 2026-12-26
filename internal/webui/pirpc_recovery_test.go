package webui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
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

type truncatedRecoveryFakeRuntime struct {
	rollbackCalls int
	commitCalls   int
}

func (f *truncatedRecoveryFakeRuntime) GetStatus(context.Context) pirpc.Status {
	return pirpc.Status{Available: true}
}
func (f *truncatedRecoveryFakeRuntime) ListModels(context.Context) ([]pirpc.ModelInfo, string, error) {
	return []pirpc.ModelInfo{{ID: "qa/qa-model", Provider: "qa", ModelID: "qa-model"}}, "qa/qa-model", nil
}
func (f *truncatedRecoveryFakeRuntime) SelectModel(context.Context, string) (string, error) {
	return "qa/qa-model", nil
}
func (f *truncatedRecoveryFakeRuntime) CaptureResourceApproval() (*pirpc.ResourceApproval, error) {
	return nil, nil
}
func (f *truncatedRecoveryFakeRuntime) CaptureResourceApprovalForScope(_ pirpc.ResourceScope) (*pirpc.ResourceApproval, error) {
	return nil, nil
}
func (f *truncatedRecoveryFakeRuntime) Close()                      {}
func (f *truncatedRecoveryFakeRuntime) Abort(context.Context) error { return nil }
func (f *truncatedRecoveryFakeRuntime) RunTurn(ctx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
	cb := req.Callbacks
	if cb.OnTextDelta != nil {
		cb.OnTextDelta("unfinished fragment")
	}
	if cb.OnRollback != nil {
		f.rollbackCalls++
		cb.OnRollback()
	}
	if cb.OnTextDelta != nil {
		cb.OnTextDelta("after tool")
	}
	if cb.OnCommitted != nil {
		f.commitCalls++
		cb.OnCommitted()
	}
	return pirpc.TurnResult{FinalText: "after tool", ActiveModel: req.Model}, nil
}

func TestChatStreamPiRecoveryResetsFailedFragmentAndCommitsOnlySuccess(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "recovery.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{"name": "恢复验收卡", "description": "合成角色", "first_mes": "开场"},
	})
	if err := os.WriteFile(filepath.Join(tmp, "recovery-card.json"), cardBytes, 0644); err != nil {
		t.Fatal(err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai", BaseURL: "http://127.0.0.1:1/v1", APIKey: "fixture",
		DefaultModel: "qa/qa-model", UserName: "玩家", Temperature: 0.7, RuntimeMode: "pi_rpc",
	}); err != nil {
		t.Fatal(err)
	}
	sess, err := st.CreateSession(ctx, "pi_recovery", summaries[0].ID, "恢复会话", "开场", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	fake := &truncatedRecoveryFakeRuntime{}
	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{PiRuntime: fake, AllowLoopbackUpstream: true}))
	defer srv.Close()

	body, _ := json.Marshal(map[string]any{"sessionId": sess.ID, "content": "测试截断补救", "model": "qa/qa-model"})
	res, err := http.Post(srv.URL+"/api/chat/stream", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	visible := ""
	resetCount := 0
	doneContent := ""
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 4096), 2<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(payload), &ev) != nil {
			continue
		}
		switch ev["type"] {
		case "delta":
			d, _ := ev["delta"].(string)
			visible += d
		case "reset":
			resetCount++
			d, _ := ev["delta"].(string)
			visible = d
		case "done":
			if turn, ok := ev["turn"].(map[string]any); ok {
				doneContent, _ = turn["content"].(string)
			}
		case "error":
			t.Fatalf("unexpected error event: %v", ev["error"])
		}
	}
	if fake.rollbackCalls == 0 || fake.commitCalls == 0 {
		t.Fatalf("runner callbacks not wired: rollback=%d commit=%d", fake.rollbackCalls, fake.commitCalls)
	}
	if resetCount == 0 {
		t.Fatalf("expected reset SSE event before recovered success, visible=%q", visible)
	}
	if visible != "after tool" || doneContent != "after tool" {
		t.Fatalf("stream/final mismatch: visible=%q done=%q", visible, doneContent)
	}
	turns, err := st.ListTurns(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	var assistant *store.Turn
	for i := range turns {
		if turns[i].Role == "assistant" {
			assistant = &turns[i]
		}
	}
	if assistant == nil {
		t.Fatal("missing committed assistant turn")
	}
	if assistant.Content != "after tool" || strings.Contains(assistant.Content, "unfinished fragment") {
		t.Fatalf("stored assistant content = %q", assistant.Content)
	}
}
