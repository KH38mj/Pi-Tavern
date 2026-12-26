package pirpc

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// runtimeFingerprint captures the host-approved resource manifest, MCP config,
// provider/model config and the files they reference.
func runtimeFingerprint(agentDir string, src PiSource, extPath string) string {
	return runtimeFingerprintForScope(agentDir, src, extPath, ResourceScope{}, time.Now())
}

// runtimeFingerprintForScope includes the active card ID, card version, and
// resolved grant set so switching cards, updating a card version, or expiring a
// grant forces a clean Pi RPC process restart before the next turn starts.
func runtimeFingerprintForScope(agentDir string, src PiSource, extPath string, scope ResourceScope, now time.Time) string {
	h := sha256.New()
	write := func(tag, value string) {
		h.Write([]byte(tag))
		h.Write([]byte{0})
		h.Write([]byte(value))
		h.Write([]byte{0})
	}
	write("source.kind", src.Kind)
	write("source.bin", src.Bin)
	write("source.args", strings.Join(src.BaseArgs, "\x00"))
	write("source.agentDir", agentDir)
	write("bridge.ext", extPath)
	write("scope.cardId", strings.TrimSpace(scope.CardID))
	write("scope.cardVersion", strings.TrimSpace(scope.CardVersion))
	if strings.TrimSpace(agentDir) == "" {
		return hex.EncodeToString(h.Sum(nil))
	}
	// Known config files are hashed byte-for-byte even if temporarily invalid,
	// so both additions and removals invalidate an old instance.
	for _, name := range []string{runtimeResourcesFile, "mcp.json", "models.json", "provider-profiles.json"} {
		digest, err := cachedFileDigest(filepath.Join(agentDir, name))
		if err == nil {
			write("file:"+name, digest)
		} else {
			write("file-missing:"+name, "")
		}
	}
	res, _, err := loadRuntimeResourcesForScopeCached(agentDir, scope, now)
	if err != nil {
		write("resources.error", err.Error())
		return hex.EncodeToString(h.Sum(nil))
	}
	write("extensions", strings.Join(res.Extensions, "\n"))
	write("skills", strings.Join(res.Skills, "\n"))
	write("prompts", strings.Join(res.PromptTemplates, "\n"))
	write("mcp", res.MCPConfig)
	hashPath := func(label, path string) {
		info, statErr := os.Stat(path)
		if statErr != nil {
			write(label+":missing", path)
			return
		}
		if !info.IsDir() {
			if digest, err := cachedFileDigestWithInfo(path, info); err == nil {
				write(label, path+"\x00"+digest)
			}
			return
		}
		var files []string
		_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if !d.IsDir() {
				files = append(files, p)
			}
			return nil
		})
		sort.Strings(files)
		for _, f := range files {
			digest, _ := cachedFileDigest(f)
			write(label+":"+f, digest)
		}
	}
	for _, p := range res.Extensions {
		hashPath("extension", p)
	}
	for _, p := range res.Skills {
		hashPath("skill", p)
	}
	for _, p := range res.PromptTemplates {
		hashPath("prompt", p)
	}
	if res.MCPConfig != "" {
		hashPath("mcp-file", res.MCPConfig)
	}
	return hex.EncodeToString(h.Sum(nil))
}
