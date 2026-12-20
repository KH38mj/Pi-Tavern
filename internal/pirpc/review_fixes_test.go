package pirpc

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReviewRuntimeFingerprintTracksManifestAndReferencedFiles(t *testing.T) {
	agentDir := t.TempDir()
	manifestPath := filepath.Join(agentDir, runtimeResourcesFile)
	extPath := filepath.Join(agentDir, "extensions", "approved.ts")
	if err := os.MkdirAll(filepath.Dir(extPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extPath, []byte("export default {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, []byte(`{"extensions":["extensions/approved.ts"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	src := PiSource{Kind: "bundled", Bin: "node"}
	base := runtimeFingerprint(agentDir, src, extPath)
	if base == "" {
		t.Fatal("empty fingerprint")
	}
	// Unrelated process restart does not mean the same fingerprint after a
	// referenced extension's contents change.
	if err := os.WriteFile(extPath, []byte("export default { revoked: true }"), 0o644); err != nil {
		t.Fatal(err)
	}
	changedFile := runtimeFingerprint(agentDir, src, extPath)
	if changedFile == base {
		t.Fatal("extension content change must change runtime fingerprint")
	}
	// Removing the extension from the manifest must also change it, even if the
	// extension file itself remains on disk.
	if err := os.WriteFile(manifestPath, []byte(`{"extensions":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	revoked := runtimeFingerprint(agentDir, src, extPath)
	if revoked == changedFile || revoked == base {
		t.Fatal("manifest revocation must change runtime fingerprint")
	}
	// Adding an MCP config changes the approval surface and must invalidate.
	mcpPath := filepath.Join(agentDir, "mcp.json")
	if err := os.WriteFile(manifestPath, []byte(`{"mcpConfig":"mcp.json"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	beforeMCP := runtimeFingerprint(agentDir, src, extPath)
	if beforeMCP == revoked {
		t.Fatal("mcp manifest change must change fingerprint")
	}
	if err := os.WriteFile(mcpPath, []byte(`{"mcpServers":{"x":{"command":"cmd"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtimeFingerprint(agentDir, src, extPath) == beforeMCP {
		t.Fatal("MCP config content change must change fingerprint")
	}
}
