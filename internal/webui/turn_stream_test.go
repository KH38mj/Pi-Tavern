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

func TestChatStreamFormalEntrySuccessAndFailureInjection(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "stream_tx.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{"name": "入口验收卡", "description": "测试用角色", "first_mes": "你好"},
	})
	if err := os.WriteFile(filepath.Join(tmp, "entrycard.json"), cardBytes, 0644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}

	mode := "success"
	reqCount := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount++
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if reqCount%2 == 1 {
			content := "must not leak via stream"
			patch := `{"credits":50}`
			if mode == "success" {
				content = "stream remembered truth"
				patch = `{"credits":880}`
			}
			patchEsc := strings.ReplaceAll(patch, `"`, `\"`)
			line := fmt.Sprintf(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"http_vars_%d","function":{"name":"update_vars","arguments":"{\"patch\":%s}"}},{"index":1,"id":"http_mem_%d","function":{"name":"memory_store","arguments":"{\"action\":\"save\",\"category\":\"fact\",\"content\":\"%s\",\"importance\":80,\"confidence\":0.9}"}}]}}]}`, reqCount, patchEsc, reqCount, content)
			fmt.Fprintln(w, line)
			fmt.Fprintln(w)
			flusher.Flush()
			fmt.Fprintln(w, "data: [DONE]")
			fmt.Fprintln(w)
			flusher.Flush()
			return
		}
		if mode == "fail" {
			http.Error(w, "upstream failed after staging", http.StatusInternalServerError)
			return
		}
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"正式入口已提交。"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, "data: [DONE]")
		fmt.Fprintln(w)
		flusher.Flush()
	}))
	defer upstream.Close()
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		ProviderType: "openai", BaseURL: upstream.URL + "/v1", APIKey: "sk-test",
		DefaultModel: "mock-model", UserName: "玩家", Temperature: 0.7,
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	sess, err := st.CreateSession(ctx, "s_http_entry", summaries[0].ID, "正式入口", "你好", `{"credits":100}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: ""}))
	defer srv.Close()

	post := func(content string) (types []string, errorsSeen []string) {
		body, _ := json.Marshal(map[string]any{"sessionId": sess.ID, "content": content, "model": "mock-model"})
		res, err := http.Post(srv.URL+"/api/chat/stream", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("POST stream: %v", err)
		}
		defer res.Body.Close()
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
			types = append(types, typ)
			if typ == "error" {
				msg, _ := ev["error"].(string)
				errorsSeen = append(errorsSeen, msg)
			}
		}
		return types, errorsSeen
	}
	hasType := func(types []string, want string) bool {
		for _, x := range types {
			if x == want {
				return true
			}
		}
		return false
	}
	httpJSON := func(path string, out any) {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer res.Body.Close()
		if err := json.NewDecoder(res.Body).Decode(out); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
	}

	// Success through the real HTTP entry.
	mode = "success"
	reqCount = 0
	types, errs := post("通过正式入口提交")
	if !hasType(types, "user_turn") || !hasType(types, "tool_trace") || !hasType(types, "done") || len(errs) != 0 {
		t.Fatalf("success stream events unexpected: types=%v errors=%v", types, errs)
	}
	got, _ := st.GetSession(ctx, sess.ID)
	mems, _ := st.SearchMemories(ctx, summaries[0].ID, "stream remembered truth", 10)
	turns, _ := st.ListTurns(ctx, sess.ID)
	if !strings.Contains(got.VarsJSON, "880") || len(mems) != 1 || len(turns) != 3 {
		t.Fatalf("success HTTP commit mismatch: vars=%s mems=%d turns=%d", got.VarsJSON, len(mems), len(turns))
	}
	var memAPI struct {
		Memories []store.MemoryItem `json:"memories"`
	}
	httpJSON("/api/memories?sessionId="+sess.ID+"&query=stream", &memAPI)
	var varAPI struct {
		Events []store.VariableEvent `json:"events"`
	}
	httpJSON("/api/sessions/vars/events?sessionId="+sess.ID, &varAPI)
	var detailAPI struct {
		Turns []store.Turn `json:"turns"`
	}
	httpJSON("/api/sessions/detail?id="+sess.ID, &detailAPI)
	if len(memAPI.Memories) != 1 || len(varAPI.Events) != 1 || len(detailAPI.Turns) != 3 {
		t.Fatalf("cross-check APIs mismatch: mem=%d events=%d turns=%d", len(memAPI.Memories), len(varAPI.Events), len(detailAPI.Turns))
	}

	// Upstream failure after tool staging through the real HTTP entry.
	mode = "fail"
	reqCount = 0
	types, errs = post("上游失败注入")
	if !hasType(types, "user_turn") || !hasType(types, "error") || hasType(types, "done") || len(errs) == 0 {
		t.Fatalf("failure stream events unexpected: types=%v errors=%v", types, errs)
	}
	got, _ = st.GetSession(ctx, sess.ID)
	mems, _ = st.SearchMemories(ctx, summaries[0].ID, "", 10)
	turns, _ = st.ListTurns(ctx, sess.ID)
	for _, m := range mems {
		if strings.Contains(m.Content, "must not leak") {
			t.Fatalf("failure HTTP leaked staged memory: %+v", m)
		}
	}
	// Only the allowed user turn was persisted; no assistant turn or staged facts.
	if !strings.Contains(got.VarsJSON, "880") || len(mems) != 1 || len(turns) != 4 {
		t.Fatalf("failure HTTP leaked facts: vars=%s mems=%d turns=%d", got.VarsJSON, len(mems), len(turns))
	}
	var txAPI struct {
		Transactions []store.TurnTransaction `json:"transactions"`
	}
	httpJSON("/api/turn/transactions?sessionId="+sess.ID, &txAPI)
	var auditAPI struct {
		Audit []store.TurnAudit `json:"audit"`
	}
	httpJSON("/api/turn/audit?sessionId="+sess.ID, &auditAPI)
	hasRevoked, hasCommit := false, false
	for _, tx := range txAPI.Transactions {
		if tx.Status == "revoked" {
			hasRevoked = true
		}
		if tx.Status == "committed" {
			hasCommit = true
		}
	}
	if !hasRevoked || !hasCommit || len(auditAPI.Audit) == 0 {
		t.Fatalf("HTTP audit/transactions missing: txs=%+v audit=%d", txAPI.Transactions, len(auditAPI.Audit))
	}
}
