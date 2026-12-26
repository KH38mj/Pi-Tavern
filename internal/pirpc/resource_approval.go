package pirpc

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/workspace"
)

// ResourceApproval is a snapshot of the host-approved runtime resources that
// were in force when a bundled Pi turn started. Revoked reports whether any of
// those approved resources has since been removed from the manifest, expired,
// mismatched in card/version scope, or changed on disk. Empty approvals are
// represented by a nil value so ordinary turns without approved resources never
// depend on this check.
type ResourceApproval struct {
	mu             sync.Mutex
	agentDir       string
	scope          ResourceScope
	resources      RuntimeResources
	skills         []workspace.SkillRoot
	digests        map[string]string
	earliestExpiry time.Time
	nowFn          func() time.Time
	revoked        bool
	revokedReason  string
}

// CaptureResourceApproval snapshots the approved resources for an isolated
// bundled runtime without card-specific scoping (backward-compatible wrapper).
func (c *Client) CaptureResourceApproval() (*ResourceApproval, error) {
	return c.CaptureResourceApprovalForScope(ResourceScope{})
}

// CaptureResourceApprovalForScope snapshots the approved resources for an
// isolated bundled runtime scoped to the active card ID, card version, and
// session ID. External Pi sources and empty effective manifests return (nil, nil).
func (c *Client) CaptureResourceApprovalForScope(scope ResourceScope) (*ResourceApproval, error) {
	src, err := c.resolveSource()
	if err != nil {
		return nil, err
	}
	if !src.Isolated {
		return nil, nil
	}
	agentDir := resolvePiAgentDir(c.dataDir, src)
	return captureApprovalAt(agentDir, scope, time.Now)
}

func captureApprovalAt(agentDir string, scope ResourceScope, nowFn func() time.Time) (*ResourceApproval, error) {
	if nowFn == nil {
		nowFn = time.Now
	}
	res, earliestExpiry, err := loadRuntimeResourcesForScope(agentDir, scope, nowFn())
	if err != nil {
		return nil, errors.New("runtime resource approval unreadable")
	}
	if len(res.Extensions) == 0 && len(res.Skills) == 0 && len(res.PromptTemplates) == 0 && res.MCPConfig == "" {
		return nil, nil
	}
	approval := &ResourceApproval{
		agentDir:       agentDir,
		scope:          scope,
		resources:      res,
		skills:         indexApprovedSkills(res.Skills),
		digests:        make(map[string]string),
		earliestExpiry: earliestExpiry,
		nowFn:          nowFn,
	}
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

// ApprovedSkills returns a copy of the indexed host-approved skill roots for
// this turn snapshot.
func (a *ResourceApproval) ApprovedSkills() []workspace.SkillRoot {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]workspace.SkillRoot, len(a.skills))
	copy(out, a.skills)
	return out
}

// ReadApprovedSkill verifies that the approval is still valid and reads the
// approved skill's SKILL.md (or companion relative file) via confined Go I/O.
func (a *ResourceApproval) ReadApprovedSkill(nameOrID, relPath string, contextWindow int) (workspace.ReadResult, error) {
	if a == nil {
		return workspace.ReadResult{}, errors.New("runtime resource approval unavailable")
	}
	if err := a.Revoked(); err != nil {
		return workspace.ReadResult{}, err
	}
	skills := a.ApprovedSkills()
	if len(skills) == 0 {
		return workspace.ReadResult{}, errors.New("no approved skills available")
	}
	target := strings.TrimSpace(relPath)
	if target == "" {
		target = "SKILL.md"
	}
	return workspace.Read(workspace.Context{
		ApprovedSkills: skills,
		ContextWindow:  contextWindow,
	}, workspace.ReadRequest{
		Scope: workspace.ScopeSkill,
		Skill: strings.TrimSpace(nameOrID),
		Path:  target,
	})
}

// Revoked returns nil while every resource approved at capture time is still
// present, unexpired, unchanged, and still named by the host manifest for the
// same card/version scope. Revocation is sticky for the lifetime of this turn
// snapshot: re-approving the same resources later cannot resurrect an old turn.
func (a *ResourceApproval) Revoked() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	if a.revoked {
		reason := a.revokedReason
		a.mu.Unlock()
		return errors.New(reason)
	}
	a.mu.Unlock()

	reason := a.check()
	if reason == "" {
		// Another caller may have recorded revocation while this check ran
		// without the lock; the snapshot stays sticky.
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.revoked {
			return errors.New(a.revokedReason)
		}
		return nil
	}

	a.mu.Lock()
	if !a.revoked {
		a.revoked = true
		a.revokedReason = reason
	}
	stickyReason := a.revokedReason
	a.mu.Unlock()
	return errors.New(stickyReason)
}

func (a *ResourceApproval) check() string {
	now := time.Now()
	if a.nowFn != nil {
		now = a.nowFn()
	}
	if !a.earliestExpiry.IsZero() && !now.Before(a.earliestExpiry) {
		return "runtime resource approval revoked: grant expired"
	}
	current, _, err := loadRuntimeResourcesForScope(a.agentDir, a.scope, now)
	if err != nil {
		return "runtime resource approval unreadable"
	}
	if reason := requireApprovedPaths("extension", a.resources.Extensions, current.Extensions); reason != "" {
		return reason
	}
	if reason := requireApprovedPaths("skill", a.resources.Skills, current.Skills); reason != "" {
		return reason
	}
	if reason := requireApprovedPaths("prompt template", a.resources.PromptTemplates, current.PromptTemplates); reason != "" {
		return reason
	}
	if a.resources.MCPConfig != "" {
		if reason := requireApprovedPaths("mcp config", []string{a.resources.MCPConfig}, sliceIfNotEmpty(current.MCPConfig)); reason != "" {
			return reason
		}
	}
	for path, want := range a.digests {
		if got := approvalPathDigest(path); got != want {
			return "runtime resource approval revoked: approved resource changed"
		}
	}
	return ""
}

func sliceIfNotEmpty(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return []string{s}
}

func requireApprovedPaths(label string, approved, current []string) string {
	currentSet := make(map[string]bool, len(current))
	for _, p := range current {
		currentSet[p] = true
	}
	for _, p := range approved {
		if !currentSet[p] {
			return "runtime resource approval revoked: " + label
		}
	}
	return ""
}

// approvalPathDigest always hashes the approved bytes. Size, mode and mtime are
// writer-controlled metadata and must never stand in for the content check that
// gates tool execution.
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
