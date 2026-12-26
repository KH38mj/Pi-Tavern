// Package workspace implements Go host-owned, read-only workspace inspection
// and shared path-confinement guards for per-card directories, bundled .charx
// text entries, and host-approved skill references.
package workspace

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ResolveConfinedPath resolves a relative path within root, rejecting empty
// paths, NUL bytes, absolute or drive-prefixed paths, parent-directory
// traversal, and symlink/junction escapes outside root. Returned errors never
// include raw host filesystem paths.
func ResolveConfinedPath(root, rel string, allowDir bool) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", errors.New("approved root is not configured")
	}
	if strings.TrimSpace(rel) == "" {
		return "", errors.New("path is empty")
	}
	if strings.ContainsRune(rel, 0) {
		return "", errors.New("path contains invalid character")
	}
	if isAbsoluteOrDrivePrefixed(rel) {
		return "", errors.New("path must be relative to the approved root")
	}

	absRoot, err := filepath.Abs(filepath.Clean(root))
	if err != nil {
		return "", errors.New("approved root is invalid")
	}
	cleanRel := filepath.Clean(filepath.FromSlash(strings.ReplaceAll(rel, "\\", "/")))
	if cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) || filepath.IsAbs(cleanRel) {
		return "", errors.New("path escapes the approved root")
	}

	absTarget, err := filepath.Abs(filepath.Join(absRoot, cleanRel))
	if err != nil {
		return "", errors.New("path could not be resolved")
	}
	if !isWithinRoot(absRoot, absTarget) {
		return "", errors.New("path escapes the approved root")
	}

	// A link into a denied subtree can bypass policy even when its target
	// remains inside the approved root. Check each lexical component.
	current := absRoot
	for _, name := range strings.Split(cleanRel, string(filepath.Separator)) {
		current = filepath.Join(current, name)
		entry, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return "", os.ErrNotExist
		}
		if err != nil || redirectedEntry(entry) {
			return "", errors.New("path component is inaccessible or redirected")
		}
	}
	info, err := os.Stat(absTarget)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", os.ErrNotExist
		}
		return "", errors.New("target path is not accessible")
	}
	if !allowDir && info.IsDir() {
		return "", errors.New("target path must be a file")
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return "", errors.New("target path must be a regular file")
	}

	realRoot, rErr := filepath.EvalSymlinks(absRoot)
	if rErr != nil {
		return "", errors.New("approved root could not be verified")
	}
	realTarget, tErr := filepath.EvalSymlinks(absTarget)
	if tErr != nil {
		return "", errors.New("target path could not be verified")
	}
	if !isWithinRoot(realRoot, realTarget) {
		return "", errors.New("path resolves outside the approved root")
	}
	return absTarget, nil
}

// readBoundedFile reads a regular file up to limit bytes without trusting
// caller-supplied sizes or following an oversized target into memory.
func readBoundedFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("file could not be read")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("target path must be a regular file")
	}
	if info.Size() > limit {
		return nil, errors.New("file exceeds size limit")
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, errors.New("file could not be read")
	}
	if int64(len(raw)) > limit {
		return nil, errors.New("file exceeds size limit")
	}
	return raw, nil
}

// ValidateVirtualPath validates and normalizes a slash-separated virtual path
// (such as a .charx archive entry or logical skill relative path). It rejects
// empty paths, NUL bytes, leading slashes, Windows drive prefixes, and ".."
// segments.
func ValidateVirtualPath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("path is empty")
	}
	if strings.ContainsRune(raw, 0) {
		return "", errors.New("path contains invalid character")
	}
	if isAbsoluteOrDrivePrefixed(raw) {
		return "", errors.New("path must be relative")
	}
	slashed := strings.ReplaceAll(raw, "\\", "/")
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." {
			return "", errors.New("path traversal is not allowed")
		}
	}
	cleaned := path.Clean(slashed)
	if cleaned == "." || cleaned == "" || cleaned == "/" || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", errors.New("path is invalid")
	}
	return cleaned, nil
}

// ValidateSafeIdentifier checks that an identifier (such as cardId) is safe
// to use as a single directory segment without path traversal.
func ValidateSafeIdentifier(id string) error {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return errors.New("identifier is empty or invalid")
	}
	if strings.ContainsAny(trimmed, "/\\\x00:") || strings.Contains(trimmed, "..") {
		return fmt.Errorf("identifier contains invalid path characters")
	}
	return nil
}

func isAbsoluteOrDrivePrefixed(p string) bool {
	if filepath.IsAbs(p) {
		return true
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") {
		return true
	}
	if len(p) >= 2 && p[1] == ':' && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) {
		return true
	}
	return false
}

func isWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}
