package card

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/workspace"
)

const (
	// WorkspaceModeLegacy is the default zero-hop mode: no workspace tools exposed,
	// identical tool list, prompt guidance, and card_lore behavior as baseline.
	WorkspaceModeLegacy = "legacy"
	// WorkspaceModeHybrid exposes read-only workspace tools alongside traditional WorldInfo and card_lore.
	WorkspaceModeHybrid = "hybrid"
	// WorkspaceModeFirst exposes read-only workspace tools and suppresses duplicate card_lore hits.
	WorkspaceModeFirst = "workspace_first"

	// MaxWorkspaceReadBytes caps a single workspace_read response.
	MaxWorkspaceReadBytes = 32 << 10 // 32 KiB
	// MaxWorkspaceListEntries caps workspace_list results.
	MaxWorkspaceListEntries = 200
	// MaxWorkspaceSearchFiles caps files scanned during workspace_search.
	MaxWorkspaceSearchFiles = 256
)

var (
	ErrWorkspaceUnavailable   = errors.New("workspace: directory missing or empty")
	ErrWorkspacePathForbidden = errors.New("workspace: path escapes workspace root")
	workspaceCardIDRe         = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
)

// ValidWorkspaceMode reports whether mode is one of legacy, hybrid, or workspace_first.
func ValidWorkspaceMode(mode string) bool {
	switch strings.TrimSpace(mode) {
	case WorkspaceModeLegacy, WorkspaceModeHybrid, WorkspaceModeFirst:
		return true
	default:
		return false
	}
}

// NormalizeWorkspaceMode returns a valid mode, defaulting to legacy for empty/unknown values.
func NormalizeWorkspaceMode(mode string) string {
	m := strings.TrimSpace(mode)
	if ValidWorkspaceMode(m) {
		return m
	}
	return WorkspaceModeLegacy
}

// WorkspaceDir returns the managed read-only workspace root: <dataDir>/cards/<cardId>/workspace.
func WorkspaceDir(dataDir, cardID string) (string, error) {
	if strings.TrimSpace(dataDir) == "" || !workspaceCardIDRe.MatchString(cardID) {
		return "", ErrWorkspacePathForbidden
	}
	return filepath.Join(dataDir, "cards", cardID, "workspace"), nil
}

// HasValidWorkspace reports whether <dataDir>/cards/<cardId>/workspace exists and
// contains at least one readable regular file.
func HasValidWorkspace(dataDir, cardID string) bool {
	root, err := WorkspaceDir(dataDir, cardID)
	if err != nil {
		return false
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return false
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	pol := workspace.LoadPolicy(realRoot)
	found := false
	_ = filepath.WalkDir(realRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || found {
			return nil
		}
		if p == realRoot {
			return nil
		}
		if rel, rErr := filepath.Rel(realRoot, p); rErr == nil {
			relSlash := filepath.ToSlash(rel)
			if pol.IsDenied(relSlash) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		if d.IsDir() {
			return nil
		}
		if d.Type().IsRegular() {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// WorkspaceFileInfo represents one entry returned by WorkspaceList.
type WorkspaceFileInfo struct {
	Path  string `json:"path"`
	IsDir bool   `json:"isDir"`
	Size  int64  `json:"size"`
}

// WorkspaceSearchHit represents one matching snippet returned by WorkspaceSearch.
type WorkspaceSearchHit struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Snippet string `json:"snippet"`
}

func resolveConfinedWorkspacePath(root, relPath string) (string, string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", "", err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", "", ErrWorkspaceUnavailable
	}
	cleanRel := filepath.Clean(strings.TrimSpace(relPath))
	if cleanRel == "." || cleanRel == "" {
		return realRoot, realRoot, nil
	}
	if filepath.IsAbs(cleanRel) || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
		return "", "", ErrWorkspacePathForbidden
	}
	candidate := filepath.Join(realRoot, cleanRel)
	realCand, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", "", err
	}
	relCheck, err := filepath.Rel(realRoot, realCand)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", "", ErrWorkspacePathForbidden
	}
	return realRoot, realCand, nil
}

// WorkspaceList lists files and subdirectories under relDir inside the read-only workspace root.
func WorkspaceList(root, relDir string) ([]WorkspaceFileInfo, error) {
	realRoot, target, err := resolveConfinedWorkspacePath(root, relDir)
	if err != nil {
		return nil, err
	}
	pol := workspace.LoadPolicy(realRoot)
	if relTarget, rErr := filepath.Rel(realRoot, target); rErr == nil {
		if relSlash := filepath.ToSlash(relTarget); relSlash != "." && pol.IsDenied(relSlash) {
			return nil, ErrWorkspacePathForbidden
		}
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return nil, err
	}
	out := make([]WorkspaceFileInfo, 0, len(entries))
	for _, entry := range entries {
		if len(out) >= MaxWorkspaceListEntries {
			break
		}
		full := filepath.Join(target, entry.Name())
		// Reject symlinks escaping root or pointing to denied paths
		if entry.Type()&os.ModeSymlink != 0 {
			realFull, err := filepath.EvalSymlinks(full)
			if err != nil {
				continue
			}
			relCheck, err := filepath.Rel(realRoot, realFull)
			if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
				continue
			}
			if pol.IsDenied(filepath.ToSlash(relCheck)) {
				continue
			}
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(realRoot, full)
		if err != nil {
			continue
		}
		relSlash := filepath.ToSlash(rel)
		if pol.IsDenied(relSlash) {
			continue
		}
		out = append(out, WorkspaceFileInfo{
			Path:  relSlash,
			IsDir: entry.IsDir(),
			Size:  info.Size(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// WorkspaceRead reads a single UTF-8/text file inside the read-only workspace root.
func WorkspaceRead(root, relPath string, maxBytes int) (string, error) {
	if strings.TrimSpace(relPath) == "" {
		return "", errors.New("workspace: path is required")
	}
	if maxBytes <= 0 || maxBytes > MaxWorkspaceReadBytes {
		maxBytes = MaxWorkspaceReadBytes
	}
	realRoot, target, err := resolveConfinedWorkspacePath(root, relPath)
	if err != nil {
		return "", err
	}
	pol := workspace.LoadPolicy(realRoot)
	if pol.IsDenied(filepath.ToSlash(filepath.Clean(strings.TrimSpace(relPath)))) {
		return "", ErrWorkspacePathForbidden
	}
	if relTarget, rErr := filepath.Rel(realRoot, target); rErr == nil && pol.IsDenied(filepath.ToSlash(relTarget)) {
		return "", ErrWorkspacePathForbidden
	}
	info, err := os.Stat(target)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("workspace: %q is a directory", relPath)
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return "", err
	}
	if len(raw) > maxBytes {
		return string(raw[:maxBytes]) + "\n…(truncated)", nil
	}
	return string(raw), nil
}

// WorkspaceSearch performs a bounded, read-only case-insensitive search across text files in the workspace.
func WorkspaceSearch(root, query string, limit int) ([]WorkspaceSearchHit, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil, errors.New("workspace: query is required")
	}
	if limit <= 0 || limit > 20 {
		limit = 8
	}
	realRoot, _, err := resolveConfinedWorkspacePath(root, "")
	if err != nil {
		return nil, err
	}
	pol := workspace.LoadPolicy(realRoot)
	tokens := strings.Fields(q)
	var (
		hits    []WorkspaceSearchHit
		scanned int
	)
	_ = filepath.WalkDir(realRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || len(hits) >= limit || scanned >= MaxWorkspaceSearchFiles {
			return nil
		}
		if p != realRoot {
			if rel, rErr := filepath.Rel(realRoot, p); rErr == nil && pol.IsDenied(filepath.ToSlash(rel)) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		switch ext {
		case ".md", ".txt", ".json", ".yaml", ".yml":
		default:
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > 256<<10 {
			return nil
		}
		scanned++
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(realRoot, p)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		lines := strings.Split(string(raw), "\n")
		for idx, line := range lines {
			lower := strings.ToLower(line)
			matched := false
			if strings.Contains(lower, q) {
				matched = true
			} else if len(tokens) > 1 {
				allFound := true
				for _, tok := range tokens {
					if !strings.Contains(lower, tok) {
						allFound = false
						break
					}
				}
				matched = allFound
			}
			if matched {
				snippet := strings.TrimSpace(line)
				if len([]rune(snippet)) > 240 {
					snippet = string([]rune(snippet)[:240]) + "…"
				}
				hits = append(hits, WorkspaceSearchHit{
					Path:    relSlash,
					Line:    idx + 1,
					Snippet: snippet,
				})
				if len(hits) >= limit {
					return fs.SkipAll
				}
				break // at most one hit per file to diversify results
			}
		}
		return nil
	})
	return hits, nil
}
