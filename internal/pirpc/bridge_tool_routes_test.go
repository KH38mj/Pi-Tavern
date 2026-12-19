package pirpc

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestBridgeExtensionDeclaresTavernTools(t *testing.T) {
	for _, name := range []string{"card_lore", "update_vars", "recall_history", "memory_store", "preset_tool"} {
		if !strings.Contains(BridgeExtensionTS, `name: "`+name+`"`) {
			t.Fatalf("bridge extension missing tool declaration %q", name)
		}
		if !strings.Contains(BridgeExtensionTS, `"/tool/`+name+`"`) {
			t.Fatalf("bridge extension missing bridge call for %q", name)
		}
	}
}

func TestBridgeMemoryStoreRouteInvokesHandler(t *testing.T) {
	c := &Client{bridgeToken: "test-token"}
	if err := c.startBridgeHTTP(); err != nil {
		t.Fatalf("startBridgeHTTP: %v", err)
	}
	defer c.Close()

	var gotAction, gotQuery, gotCategory, gotContent string
	var gotID int64
	c.turnMu.Lock()
	c.activeTools = ToolHandlers{
		OnMemoryStore: func(action, query, category, content string, id int64) (string, error) {
			gotAction, gotQuery, gotCategory, gotContent, gotID = action, query, category, content, id
			return "已记录长期记忆 #7", nil
		},
	}
	c.turnMu.Unlock()

	body, _ := json.Marshal(map[string]any{
		"action":   "save",
		"query":    "q",
		"category": "promise",
		"content":  "雨夜约定",
		"id":       7,
	})
	req, _ := http.NewRequest(http.MethodPost, c.bridgeURL+"/tool/memory_store", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /tool/memory_store: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("unexpected status %d", res.StatusCode)
	}
	var out struct {
		Result  string `json:"result"`
		IsError bool   `json:"isError"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if out.IsError || out.Result != "已记录长期记忆 #7" {
		t.Fatalf("unexpected response: %+v", out)
	}
	if gotAction != "save" || gotQuery != "q" || gotCategory != "promise" || gotContent != "雨夜约定" || gotID != 7 {
		t.Fatalf("handler args mismatch: %q %q %q %q id=%d", gotAction, gotQuery, gotCategory, gotContent, gotID)
	}
}

func TestBridgePresetToolRouteInvokesHandler(t *testing.T) {
	c := &Client{bridgeToken: "test-token"}
	if err := c.startBridgeHTTP(); err != nil {
		t.Fatalf("startBridgeHTTP: %v", err)
	}
	defer c.Close()
	var gotName string
	var gotX any
	c.turnMu.Lock()
	c.activeTools = ToolHandlers{
		OnPresetTool: func(name string, args map[string]any) (string, error) {
			gotName = name
			gotX = args["x"]
			return `{"ok":true}`, nil
		},
	}
	c.turnMu.Unlock()
	body, _ := json.Marshal(map[string]any{"name": "ping_tool", "arguments": map[string]any{"x": "hi"}})
	req, _ := http.NewRequest(http.MethodPost, c.bridgeURL+"/tool/preset_tool", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /tool/preset_tool: %v", err)
	}
	defer res.Body.Close()
	var out struct {
		Result  string `json:"result"`
		IsError bool   `json:"isError"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil || out.IsError || out.Result != `{"ok":true}` {
		t.Fatalf("unexpected response: %+v err=%v", out, err)
	}
	if gotName != "ping_tool" || gotX != "hi" {
		t.Fatalf("handler args mismatch: name=%q x=%v", gotName, gotX)
	}
}
