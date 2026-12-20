package pirpc

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
)

func TestReviewBundledAgentDirIgnoresAmbientEnv(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(t.TempDir(), "personal-pi"))
	dataDir := t.TempDir()
	got := resolvePiAgentDir(dataDir, PiSource{Kind: "bundled"})
	want := filepath.Join(dataDir, "pi")
	if got != want {
		t.Fatalf("bundled agent dir leaked ambient env: got %q want %q", got, want)
	}
	t.Setenv(EnvPiRuntimeDir, t.TempDir())
	got = resolvePiAgentDir(dataDir, PiSource{})
	if got != want {
		t.Fatalf("explicit bundled runtime agent dir leaked ambient env: got %q want %q", got, want)
	}
}

func TestReviewExpectedPiRuntimeFailsClosedForExplicitBundled(t *testing.T) {
	t.Setenv(EnvPiRuntimeDir, "")
	t.Setenv(EnvPiBin, "")
	if !ExpectedPiRuntime(SourcePolicy{AllowPackaged: true, Preference: "bundled"}) {
		t.Fatalf("explicit bundled policy must keep Pi selected even when runtime is damaged")
	}
	t.Setenv(EnvPiRuntimeDir, t.TempDir())
	if !ExpectedPiRuntime(SourcePolicy{AllowPackaged: false}) {
		t.Fatalf("explicit runtime dir must keep Pi selected even when manifest is damaged")
	}
}

func TestReviewBridgeForwardsCallIDAndMemoryMetadata(t *testing.T) {
	if !bytes.Contains([]byte(BridgeExtensionTS), []byte(`callId: String(_id || "")`)) {
		t.Fatalf("bridge extension no longer forwards model tool call id")
	}
	c := &Client{bridgeToken: "test-token"}
	if err := c.startBridgeHTTP(); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var gotCallID, gotAction, gotContent string
	var gotImportance int
	var gotConfidence float64
	c.turnMu.Lock()
	c.activeTools = ToolHandlers{
		OnMemoryStoreCall: func(callID, action, query, category, content string, id int64, importance int, confidence float64) (string, error) {
			gotCallID, gotAction, gotContent, gotImportance, gotConfidence = callID, action, content, importance, confidence
			return "ok", nil
		},
	}
	c.turnMu.Unlock()
	body, _ := json.Marshal(map[string]any{
		"callId": "same_call", "action": "save", "category": "fact", "content": "remember me",
		"importance": 86, "confidence": 0.97,
	})
	req, _ := http.NewRequest(http.MethodPost, c.bridgeURL+"/tool/memory_store", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if gotCallID != "same_call" || gotAction != "save" || gotContent != "remember me" || gotImportance != 86 || gotConfidence != 0.97 {
		t.Fatalf("bridge dropped call id or metadata: callId=%q action=%q content=%q importance=%d confidence=%v", gotCallID, gotAction, gotContent, gotImportance, gotConfidence)
	}
}
