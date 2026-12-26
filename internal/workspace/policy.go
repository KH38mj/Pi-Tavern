package workspace

import (
	"encoding/json"
	"path"
	"path/filepath"
	"strings"
)

const (
	MaxReadLinesCeiling     = 400
	MaxReadBytesCeiling     = 32768
	MaxListDepthCeiling     = 3
	MaxListEntriesCeiling   = 200
	MaxSearchMatchesCeiling = 50
	MaxSearchBytesCeiling   = 16384
	MaxSearchFileBytes      = 256 * 1024
	MaxReadFileBytes        = 4 * 1024 * 1024
	MaxCharxEntryBytes      = 4 * 1024 * 1024
)

// SafeTextExtensions is the host-enforced ceiling of allowed plain-text
// extensions. hooks.json may select a subset of these, never expand beyond them.
var SafeTextExtensions = map[string]bool{
	".md":   true,
	".txt":  true,
	".json": true,
	".yaml": true,
	".yml":  true,
	".csv":  true,
	".toml": true,
}

// DefaultWorkspaceExtensions is the default allowlist for per-card workspaces.
var DefaultWorkspaceExtensions = map[string]bool{
	".md":   true,
	".txt":  true,
	".json": true,
}

// ImmutableDenyPatterns are always enforced regardless of hooks.json.
var ImmutableDenyPatterns = []string{
	"**/.env",
	"**/.env.*",
	"**/.git/**",
	"private/**",
	"memories/**",
}

// Policy defines the effective host-bounded policy for a workspace scope.
type Policy struct {
	AllowExtensions map[string]bool
	DenyPatterns    []string
	MaxReadLines    int
	MaxReadBytes    int
}

type hooksFile struct {
	Workspace *hooksWorkspacePolicy `json:"workspace"`
}

type hooksWorkspacePolicy struct {
	AllowExtensions []string `json:"allowExtensions"`
	DenyPatterns    []string `json:"denyPatterns"`
	MaxReadLines    int      `json:"maxReadLines"`
	MaxReadBytes    int      `json:"maxReadBytes"`
}

// DefaultPolicy returns the default host policy for a per-card workspace.
func DefaultPolicy() Policy {
	exts := make(map[string]bool, len(DefaultWorkspaceExtensions))
	for k, v := range DefaultWorkspaceExtensions {
		exts[k] = v
	}
	return Policy{
		AllowExtensions: exts,
		DenyPatterns:    append([]string(nil), ImmutableDenyPatterns...),
		MaxReadLines:    MaxReadLinesCeiling,
		MaxReadBytes:    MaxReadBytesCeiling,
	}
}

// VirtualRootPolicy returns the host policy for .charx and approved skill roots.
func VirtualRootPolicy() Policy {
	exts := make(map[string]bool, len(SafeTextExtensions))
	for k, v := range SafeTextExtensions {
		exts[k] = v
	}
	return Policy{
		AllowExtensions: exts,
		DenyPatterns:    append([]string(nil), ImmutableDenyPatterns...),
		MaxReadLines:    MaxReadLinesCeiling,
		MaxReadBytes:    MaxReadBytesCeiling,
	}
}

// LoadPolicy loads the default workspace policy and applies optional,
// downward-only overrides from <workspaceRoot>/hooks.json if present.
// Invalid or missing hooks.json safely falls back to defaults.
func LoadPolicy(workspaceRoot string) Policy {
	pol := DefaultPolicy()
	if strings.TrimSpace(workspaceRoot) == "" {
		return pol
	}
	hooksPath, err := ResolveConfinedPath(workspaceRoot, "hooks.json", false)
	if err != nil {
		return pol
	}
	raw, err := readBoundedFile(hooksPath, 256*1024)
	if err != nil {
		return pol
	}
	var hf hooksFile
	if err := json.Unmarshal(raw, &hf); err != nil || hf.Workspace == nil {
		return pol
	}
	wp := hf.Workspace
	if len(wp.AllowExtensions) > 0 {
		filtered := make(map[string]bool)
		for _, ext := range wp.AllowExtensions {
			norm := strings.ToLower(strings.TrimSpace(ext))
			if norm != "" && !strings.HasPrefix(norm, ".") {
				norm = "." + norm
			}
			if SafeTextExtensions[norm] {
				filtered[norm] = true
			}
		}
		if len(filtered) > 0 {
			pol.AllowExtensions = filtered
		}
	}
	for _, pat := range wp.DenyPatterns {
		p := strings.TrimSpace(strings.ReplaceAll(pat, "\\", "/"))
		if p != "" {
			pol.DenyPatterns = append(pol.DenyPatterns, p)
		}
	}
	if wp.MaxReadLines > 0 && wp.MaxReadLines < pol.MaxReadLines {
		pol.MaxReadLines = wp.MaxReadLines
	}
	if wp.MaxReadBytes > 0 && wp.MaxReadBytes < pol.MaxReadBytes {
		pol.MaxReadBytes = wp.MaxReadBytes
	}
	return pol
}

// IsDenied reports whether a slash-normalized relative path is blocked by
// hidden dotfile rules or any configured deny pattern.
func (p Policy) IsDenied(relSlash string) bool {
	norm := strings.TrimPrefix(path.Clean(strings.ReplaceAll(relSlash, "\\", "/")), "./")
	if norm == "" || norm == "." {
		return false
	}
	segments := strings.Split(norm, "/")
	for _, seg := range segments {
		if strings.HasPrefix(seg, ".") {
			return true
		}
	}
	for _, pat := range p.DenyPatterns {
		if matchGlob(pat, norm) {
			return true
		}
	}
	return false
}

// IsExtensionAllowed reports whether a file path has an allowed plain-text extension.
func (p Policy) IsExtensionAllowed(relSlash string) bool {
	ext := strings.ToLower(filepath.Ext(relSlash))
	return p.AllowExtensions[ext]
}

// matchGlob matches simple glob patterns including leading "**/" and trailing "/**".
func matchGlob(pattern, relPath string) bool {
	pat := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(pattern), "\\", "/"), "./")
	rel := strings.TrimPrefix(strings.ReplaceAll(relPath, "\\", "/"), "./")
	if pat == "" {
		return false
	}
	// Handle "**/X/**"
	if strings.HasPrefix(pat, "**/") && strings.HasSuffix(pat, "/**") {
		mid := strings.TrimSuffix(strings.TrimPrefix(pat, "**/"), "/**")
		if mid == "" {
			return true
		}
		if rel == mid || strings.HasPrefix(rel, mid+"/") || strings.Contains(rel, "/"+mid+"/") || strings.HasSuffix(rel, "/"+mid) {
			return true
		}
		return false
	}
	// Handle "**/X"
	if strings.HasPrefix(pat, "**/") {
		sub := strings.TrimPrefix(pat, "**/")
		if ok, _ := path.Match(sub, rel); ok {
			return true
		}
		if ok, _ := path.Match(sub, path.Base(rel)); ok {
			return true
		}
		parts := strings.Split(rel, "/")
		for i := range parts {
			suffix := strings.Join(parts[i:], "/")
			if ok, _ := path.Match(sub, suffix); ok {
				return true
			}
		}
		return false
	}
	// Handle "X/**"
	if strings.HasSuffix(pat, "/**") {
		prefix := strings.TrimSuffix(pat, "/**")
		return rel == prefix || strings.HasPrefix(rel, prefix+"/")
	}
	if ok, _ := path.Match(pat, rel); ok {
		return true
	}
	return false
}
