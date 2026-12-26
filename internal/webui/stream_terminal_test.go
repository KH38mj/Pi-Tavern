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
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestReviewChatStreamRejectsTruncatedProtocolsWithoutCommit(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "stream_terminal.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{"name": "终态验收卡", "description": "合成角色", "first_mes": "开场"},
	})
	if err := os.WriteFile(filepath.Join(tmp, "terminal-card.json"), cardBytes, 0644); err != nil {
		t.Fatal(err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatal(err)
	}
	mode := "gemini-stop"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		switch mode {
		case "chat-length":
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"半截\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n")
		case "chat-content-filter":
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"半截\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"content_filter\"}]}\n\ndata: [DONE]\n\n")
		case "chat-length-tool":
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"update_vars\",\"arguments\":\"{\\\"patch\\\":{\\\"credits\\\":999}}\"}}]},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n")
		case "chat-nonstream-length":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"content":"半截非流"},"finish_reason":"length"}]}`)
		case "gemini-stop":
			fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"完整成功\"}]},\"finishReason\":\"STOP\"}]}\n\n")
		case "gemini-truncated":
			fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"半截\",\"functionCall\":{\"name\":\"update_vars\",\"args\":{\"patch\":{\"credits\":999}}}}]}}]}\n\n")
		case "responses-incomplete":
			if r.URL.Path == "/v1/chat/completions" {
				http.Error(w, `{"error":{"message":"requires /v1/responses"}}`, http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"半截\"}\n\nevent: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}\n\n")
		case "responses-truncated":
			if r.URL.Path == "/v1/chat/completions" {
				http.Error(w, `{"error":{"message":"requires /v1/responses"}}`, http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"bad1\",\"name\":\"update_vars\",\"arguments\":\"{\\\"patch\\\":{\\\"credits\\\":999}}\"}}\n\nevent: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"半截\"}\n\ndata: [DONE]\n\n")
		}
	}))
	defer upstream.Close()
	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: "", AllowLoopbackUpstream: true}))
	defer srv.Close()
	runCase := func(t *testing.T, provider, baseURL, content string, wantDone bool, wantErr string) {
		t.Helper()
		if _, err := st.SaveSettings(ctx, store.AppSettings{ProviderType: provider, BaseURL: baseURL, APIKey: "fixture", DefaultModel: "fixture-model", MagicContextEnabled: false}); err != nil {
			t.Fatal(err)
		}
		sess, err := st.CreateSessionWithSwipes(ctx, "s_"+strings.ReplaceAll(content, " ", "_"), summaries[0].ID, "终态", []string{"开场"}, 0, `{"credits":100}`)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]any{"sessionId": sess.ID, "content": "正式入口发送 " + content, "model": "fixture-model"})
		res, err := http.Post(srv.URL+"/api/chat/stream", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var types, errs []string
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
			typ, _ := ev["type"].(string)
			if typ != "" {
				types = append(types, typ)
			}
			if typ == "error" {
				errs = append(errs, fmt.Sprint(ev["error"]))
			}
		}
		sawDone := false
		for _, typ := range types {
			if typ == "done" {
				sawDone = true
			}
		}
		if sawDone != wantDone {
			t.Fatalf("done=%v want %v events=%v errors=%v", sawDone, wantDone, types, errs)
		}
		if wantErr != "" {
			if len(errs) == 0 || !strings.Contains(strings.Join(errs, " "), wantErr) {
				t.Fatalf("missing explicit error %q: errors=%v types=%v", wantErr, errs, types)
			}
			turns, _ := st.ListTurns(ctx, sess.ID)
			for _, tr := range turns {
				if tr.Role == "assistant" && tr.Content != "开场" {
					t.Fatalf("truncated reply was committed: %+v", tr)
				}
			}
			after, _ := st.GetSession(ctx, sess.ID)
			if strings.Contains(after.VarsJSON, "999") {
				t.Fatalf("tool ran after failed stream: %s", after.VarsJSON)
			}
		}
	}
	t.Run("gemini-stop-success", func(t *testing.T) {
		mode = "gemini-stop"
		runCase(t, "gemini", upstream.URL, "成功", true, "")
	})
	t.Run("gemini-truncated", func(t *testing.T) {
		mode = "gemini-truncated"
		runCase(t, "gemini", upstream.URL, "断流", false, "finishReason")
	})
	t.Run("responses-incomplete", func(t *testing.T) {
		mode = "responses-incomplete"
		runCase(t, "openai", upstream.URL+"/v1", "不完整", false, "max_output_tokens")
	})
	t.Run("responses-truncated", func(t *testing.T) {
		mode = "responses-truncated"
		runCase(t, "openai", upstream.URL+"/v1", "提前截断", false, "response.completed")
	})
	t.Run("chat-completions-length", func(t *testing.T) {
		mode = "chat-length"
		runCase(t, "openai", upstream.URL+"/v1", "聊天截断", false, "length")
	})
	t.Run("chat-completions-content-filter", func(t *testing.T) {
		mode = "chat-content-filter"
		runCase(t, "openai", upstream.URL+"/v1", "聊天过滤", false, "content_filter")
	})
	t.Run("chat-completions-length-tool", func(t *testing.T) {
		mode = "chat-length-tool"
		runCase(t, "openai", upstream.URL+"/v1", "聊天工具截断", false, "length")
	})
	t.Run("chat-completions-nonstream-length", func(t *testing.T) {
		mode = "chat-nonstream-length"
		runCase(t, "openai", upstream.URL+"/v1", "非流截断", false, "length")
	})
}
