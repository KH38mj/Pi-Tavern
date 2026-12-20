package pirpc

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ResourceApproval is a snapshot of the host-approved runtime resources that
// were in force when a bundled Pi turn started. Revoked reports whether any of
// those approved resources has since been removed from the manifest or changed
// on disk. Empty approvals are represented by a nil value so ordinary turns
// without approved resources never depend on this check.
type ResourceApproval struct {
	agentDir  string
	resources RuntimeResources
	digests   map[string]string
}

// CaptureResourceApproval snapshots the approved resources for an isolated
// bundled runtime. External Pi sources and empty manifests return (nil, nil).
func (c *Client) CaptureResourceApproval() (*ResourceApproval, error) {
	src, err := c.resolveSource()
	if err != nil {
		return nil, err
	}
	if !src.Isolated {
		return nil, nil
	}
	agentDir := resolvePiAgentDir(c.dataDir, src)
	res, err := loadRuntimeResources(agentDir)
	if err != nil {
		return nil, err
	}
	if len(res.Extensions) == 0 && len(res.Skills) == 0 && len(res.PromptTemplates) == 0 && res.MCPConfig == "" {
		return nil, nil
	}
	approval := &ResourceApproval{agentDir: agentDir, resources: res, digests: make(map[string]string)}
	for _, p := range res.Extensions {
		approval.digests[p] = approvalPathDigest(p)
	}
	for _, p := range res.Skills {
		approval.digests[p] = approvalPathDigest(p)
	}
	for _, p := range res.PromptTemplates {
		approval.digests[p] = approvalPathDigest(p)
	}
	if res.MCPConfig != "" {
		approval.digests[res.MCPConfig] = approvalPathDigest(res.MCPConfig)
	}
	return approval, nil
}

// Revoked returns nil while every resource approved at capture time is still
// present, unchanged and still named by the host manifest. Adding a new
// unrelated resource does not revoke the turn; removing or modifying an
// approved one does.
func (a *ResourceApproval) Revoked() error {
	if a == nil {
		return nil
	}
	current, err := loadRuntimeResources(a.agentDir)
	if err != nil {
		return fmt.Errorf("runtime resource approval unreadable: %w", err)
	}
	if err := requireApprovedPaths("extension", a.resources.Extensions, current.Extensions); err != nil {
		return err
	}
	if err := requireApprovedPaths("skill", a.resources.Skills, current.Skills); err != nil {
		return err
	}
	if err := requireApprovedPaths("prompt template", a.resources.PromptTemplates, current.PromptTemplates); err != nil {
		return err
	}
	if a.resources.MCPConfig != "" {
		if err := requireApprovedPaths("mcp config", []string{a.resources.MCPConfig}, sliceIfNotEmpty(current.MCPConfig)); err != nil {
			return err
		}
	}
	for path, want := range a.digests {
		if got := approvalPathDigest(path); got != want {
			return fmt.Errorf("approved runtime resource changed: %s", path)
		}
	}
	return nil
}

func sliceIfNotEmpty(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return []string{s}
}

func requireApprovedPaths(label string, approved, current []string) error {
	currentSet := make(map[string]bool, len(current))
	for _, p := range current {
		currentSet[p] = true
	}
	for _, p := range approved {
		if !currentSet[p] {
			return fmt.Errorf("%s approval revoked: %s", label, p)
		}
	}
	return nil
}

func approvalPathDigest(path string) string {
	h := sha256.New()
	info, err := os.Stat(path)
	if err != nil {
		return "missing"
	}
	if !info.IsDir() {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "unreadable"
		}
		h.Write(raw)
		return hex.EncodeToString(h.Sum(nil))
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
		rel, _ := filepath.Rel(path, f)
		h.Write([]byte(rel))
		h.Write([]byte{0})
		raw, err := os.ReadFile(f)
		if err != nil {
			h.Write([]byte("unreadable"))
		} else {
			h.Write(raw)
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
