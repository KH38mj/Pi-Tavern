package pirpc

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
//
// All config files, manifests, and referenced resources are always verified by
// reading their actual bytes from disk; file metadata (size, mode, mtime) is
// never trusted to skip content verification.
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

	// Known config files are always read and hashed byte-for-byte even if
	// temporarily invalid, so additions, removals, and equal-length same-mtime
	// rewrites all invalidate an old worker instance immediately.
	manifestPath := filepath.Join(agentDir, runtimeResourcesFile)
	rawManifest, manifestSHA, manifestErr := readAndHashFile(manifestPath)
	if manifestErr == nil {
		write("file:"+runtimeResourcesFile, hex.EncodeToString(manifestSHA[:]))
	} else {
		write("file-missing:"+runtimeResourcesFile, "")
	}

	mcpFilePath := filepath.Join(agentDir, "mcp.json")
	rawMCP, mcpSHA, mcpErr := readAndHashFile(mcpFilePath)
	var mcpDigest string
	if mcpErr == nil {
		mcpDigest = hex.EncodeToString(mcpSHA[:])
		write("file:mcp.json", mcpDigest)
	} else {
		write("file-missing:mcp.json", "")
	}

	fileHash := sha256.New()
	for _, name := range []string{"models.json", "auth.json", "provider-profiles.json"} {
		digest, err := hashFileContentWith(fileHash, filepath.Join(agentDir, name))
		if err == nil {
			write("file:"+name, digest)
		} else {
			write("file-missing:"+name, "")
		}
	}
	managedMarkerPath := filepath.Join(filepath.Dir(agentDir), "pi-models-managed.json")
	if digest, err := hashFileContentWith(fileHash, managedMarkerPath); err == nil {
		write("file:pi-models-managed.json", digest)
	} else {
		write("file-missing:pi-models-managed.json", "")
	}

	root, rootErr := filepath.Abs(agentDir)
	if rootErr != nil {
		write("resources.error", rootErr.Error())
		return hex.EncodeToString(h.Sum(nil))
	}

	var res RuntimeResources
	if manifestErr == nil {
		var err error
		res, _, err = resolveRuntimeResourcesFromBytes(root, rawManifest, manifestSHA, rawMCP, mcpSHA, mcpErr == nil, scope, now)
		if err != nil {
			write("resources.error", err.Error())
			return hex.EncodeToString(h.Sum(nil))
		}
	} else if !errors.Is(manifestErr, os.ErrNotExist) {
		write("resources.error", fmt.Errorf("runtime resources manifest unreadable: %w", manifestErr).Error())
		return hex.EncodeToString(h.Sum(nil))
	}

	write("extensions", strings.Join(res.Extensions, "\n"))
	write("skills", strings.Join(res.Skills, "\n"))
	write("prompts", strings.Join(res.PromptTemplates, "\n"))
	write("mcp", res.MCPConfig)
	expectedMCP := filepath.Join(root, "mcp.json")
	hashPath := func(label, path string) {
		info, statErr := os.Stat(path)
		if statErr != nil {
			write(label+":missing", path)
			return
		}
		if !info.IsDir() {
			if label == "mcp-file" && mcpErr == nil && filepath.Clean(path) == expectedMCP {
				write(label, path+"\x00"+mcpDigest)
				return
			}
			if digest, err := hashFileContentWith(fileHash, path); err == nil {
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
			digest, _ := hashFileContentWith(fileHash, f)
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
