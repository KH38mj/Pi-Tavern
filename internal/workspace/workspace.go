package workspace

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
)

const (
	ScopeWorkspace = "workspace"
	ScopeCard      = "card"
	ScopeSkill     = "skill"
)

// VirtualEntry represents a pre-indexed entry inside a virtual archive (e.g., .charx).
type VirtualEntry struct {
	Path string
	Size int64
}

// SkillRoot describes one host-approved skill root directory or single SKILL.md file.
type SkillRoot struct {
	Name      string
	ID        string
	RootDir   string // confined directory root (empty if single file only)
	SkillFile string // confined SKILL.md path
}

// Context provides the host-owned roots and budget limits for a single turn's
// read-only workspace operations. None of these fields are model-controlled.
type Context struct {
	DataDir        string
	CardID         string
	CharxEntries   []VirtualEntry
	ReadCharx      func(entryPath string, maxBytes int64) ([]byte, error)
	ApprovedSkills []SkillRoot
	ContextWindow  int
}

// ListRequest defines parameters for workspace_list.
type ListRequest struct {
	Scope    string `json:"scope,omitempty"`
	Subdir   string `json:"subdir,omitempty"`
	Prefix   string `json:"prefix,omitempty"`
	MaxDepth int    `json:"max_depth,omitempty"`
	Skill    string `json:"skill,omitempty"`
}

// ListEntry is one sanitized item returned by workspace_list.
type ListEntry struct {
	Path string `json:"path"`
	Type string `json:"type"` // "file" | "dir"
	Size int64  `json:"size,omitempty"`
}

// ListResult is the structured result of workspace_list.
type ListResult struct {
	Scope         string      `json:"scope"`
	Entries       []ListEntry `json:"entries"`
	TotalReturned int         `json:"total_returned"`
	Truncated     bool        `json:"truncated"`
}

// ReadRequest defines parameters for workspace_read.
type ReadRequest struct {
	Scope     string `json:"scope,omitempty"`
	Path      string `json:"path"`
	StartLine int    `json:"start_line,omitempty"`
	MaxLines  int    `json:"max_lines,omitempty"`
	Offset    int    `json:"offset,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	Skill     string `json:"skill,omitempty"`
}

// ReadResult is the structured result of workspace_read.
type ReadResult struct {
	Scope           string `json:"scope"`
	Path            string `json:"path"`
	Content         string `json:"content"`
	StartLine       int    `json:"start_line"`
	TotalLines      int    `json:"total_lines"`
	ReturnedLines   int    `json:"returned_lines"`
	Truncated       bool   `json:"truncated"`
	NextStartLine   int    `json:"next_start_line,omitempty"`
	Bytes           int    `json:"bytes"`
	EstimatedTokens int    `json:"estimated_tokens"`
}

// SearchRequest defines parameters for workspace_search.
type SearchRequest struct {
	Query      string `json:"query"`
	Scope      string `json:"scope,omitempty"`
	Dir        string `json:"dir,omitempty"`
	Subdir     string `json:"subdir,omitempty"`
	MaxMatches int    `json:"max_matches,omitempty"`
	Skill      string `json:"skill,omitempty"`
}

// SearchMatch is one bounded snippet match returned by workspace_search.
type SearchMatch struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Snippet string `json:"snippet"`
}

// SearchResult is the structured result of workspace_search.
type SearchResult struct {
	Scope     string        `json:"scope"`
	Query     string        `json:"query"`
	Matches   []SearchMatch `json:"matches"`
	Truncated bool          `json:"truncated"`
}

// CardWorkspaceRoot returns the canonical per-card workspace path under
// <dataDir>/cards/<cardId>/workspace after validating cardId.
func CardWorkspaceRoot(dataDir, cardID string) (string, bool, error) {
	if strings.TrimSpace(dataDir) == "" {
		return "", false, nil
	}
	if err := ValidateSafeIdentifier(cardID); err != nil {
		return "", false, errors.New("invalid card identifier")
	}
	cardsDir := filepath.Join(filepath.Clean(dataDir), "cards")
	cardDir := filepath.Join(cardsDir, cardID)
	absCards, err := filepath.Abs(cardsDir)
	if err != nil {
		return "", false, errors.New("cards root unavailable")
	}
	absCard, err := filepath.Abs(cardDir)
	if err != nil || !isWithinRoot(absCards, absCard) {
		return "", false, errors.New("card workspace path invalid")
	}
	wsRoot := filepath.Join(absCard, "workspace")
	info, err := os.Stat(wsRoot)
	if errors.Is(err, os.ErrNotExist) {
		return wsRoot, false, nil
	}
	if err != nil {
		return "", false, errors.New("workspace directory unreadable")
	}
	if !info.IsDir() {
		return "", false, errors.New("workspace path is not a directory")
	}
	realCards, err := filepath.EvalSymlinks(absCards)
	if err == nil {
		realWS, wErr := filepath.EvalSymlinks(wsRoot)
		if wErr != nil || !isWithinRoot(realCards, realWS) {
			return "", false, errors.New("workspace resolves outside cards directory")
		}
	}
	return wsRoot, true, nil
}

func normalizeScope(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == ScopeWorkspace {
		return ScopeWorkspace, nil
	}
	if s == ScopeCard || s == ScopeSkill {
		return s, nil
	}
	return "", fmt.Errorf("unsupported workspace scope: %q", raw)
}

func effectiveMaxDepth(reqDepth int) int {
	if reqDepth <= 0 || reqDepth > MaxListDepthCeiling {
		return MaxListDepthCeiling
	}
	return reqDepth
}

func effectiveReadCaps(pol Policy, req ReadRequest, contextWindow int) (startLine, maxLines, maxBytes int) {
	startLine = req.StartLine
	if startLine <= 0 && req.Offset > 0 {
		startLine = req.Offset
	}
	if startLine <= 0 {
		startLine = 1
	}
	maxLines = req.MaxLines
	if maxLines <= 0 && req.Limit > 0 {
		maxLines = req.Limit
	}
	if maxLines <= 0 || maxLines > pol.MaxReadLines {
		maxLines = pol.MaxReadLines
	}
	if maxLines > MaxReadLinesCeiling {
		maxLines = MaxReadLinesCeiling
	}
	maxBytes = pol.MaxReadBytes
	if maxBytes <= 0 || maxBytes > MaxReadBytesCeiling {
		maxBytes = MaxReadBytesCeiling
	}
	// Integrate with M3 contextbudget: never let a single workspace_read exceed
	// a safe fraction of the configured context window.
	if contextWindow > 0 {
		budgetBytes := (contextWindow / 4) * 3
		if budgetBytes < 512 {
			budgetBytes = 512
		}
		if budgetBytes < maxBytes {
			maxBytes = budgetBytes
		}
	}
	return startLine, maxLines, maxBytes
}

// List enumerates allowed files and directories within the requested scope.
func List(ctx Context, req ListRequest) (ListResult, error) {
	scope, err := normalizeScope(req.Scope)
	if err != nil {
		return ListResult{}, err
	}
	sub := strings.TrimSpace(req.Subdir)
	if sub == "" {
		sub = strings.TrimSpace(req.Prefix)
	}
	if sub != "" {
		sub, err = ValidateVirtualPath(sub)
		if err != nil {
			return ListResult{}, err
		}
	}
	maxDepth := effectiveMaxDepth(req.MaxDepth)

	switch scope {
	case ScopeWorkspace:
		return listCardWorkspace(ctx, sub, maxDepth)
	case ScopeCard:
		return listCharxEntries(ctx, sub, maxDepth)
	case ScopeSkill:
		return listSkillEntries(ctx, strings.TrimSpace(req.Skill), sub, maxDepth)
	default:
		return ListResult{}, errors.New("unsupported workspace scope")
	}
}

func listCardWorkspace(ctx Context, subdir string, maxDepth int) (ListResult, error) {
	wsRoot, exists, err := CardWorkspaceRoot(ctx.DataDir, ctx.CardID)
	if err != nil {
		return ListResult{}, err
	}
	if !exists {
		return ListResult{Scope: ScopeWorkspace, Entries: []ListEntry{}}, nil
	}
	pol := LoadPolicy(wsRoot)
	walkRoot := wsRoot
	if subdir != "" {
		if pol.IsDenied(subdir) {
			return ListResult{}, errors.New("path is denied by workspace policy")
		}
		resolved, err := ResolveConfinedPath(wsRoot, subdir, true)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return ListResult{Scope: ScopeWorkspace, Entries: []ListEntry{}}, nil
			}
			return ListResult{}, err
		}
		walkRoot = resolved
	}
	entries, truncated, err := walkConfinedDir(wsRoot, walkRoot, "", pol, maxDepth, MaxListEntriesCeiling)
	if err != nil {
		return ListResult{}, err
	}
	return ListResult{
		Scope:         ScopeWorkspace,
		Entries:       entries,
		TotalReturned: len(entries),
		Truncated:     truncated,
	}, nil
}

func walkConfinedDir(confinedRoot, walkRoot, logicalPrefix string, pol Policy, maxDepth, maxEntries int) ([]ListEntry, bool, error) {
	var entries []ListEntry
	err := filepath.WalkDir(walkRoot, func(fullPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if fullPath == walkRoot {
			return nil
		}
		relFromWalk, err := filepath.Rel(walkRoot, fullPath)
		if err != nil {
			return nil
		}
		relFromRoot, err := filepath.Rel(confinedRoot, fullPath)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(relFromRoot)
		depth := strings.Count(filepath.ToSlash(relFromWalk), "/") + 1

		// Always skip hidden/denied paths and do not descend into denied dirs.
		if pol.IsDenied(relSlash) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if depth > maxDepth {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		// Verify symlink confinement for every entry.
		if d.Type()&os.ModeSymlink != 0 {
			if _, cErr := ResolveConfinedPath(confinedRoot, relSlash, d.IsDir()); cErr != nil {
				return nil
			}
		}

		displayPath := relSlash
		if logicalPrefix != "" {
			displayPath = logicalPrefix + "/" + relSlash
		}
		if d.IsDir() {
			entries = append(entries, ListEntry{Path: displayPath, Type: "dir"})
			return nil
		}
		if !d.Type().IsRegular() && d.Type()&os.ModeSymlink == 0 {
			return nil
		}
		if !pol.IsExtensionAllowed(relSlash) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		entries = append(entries, ListEntry{Path: displayPath, Type: "file", Size: info.Size()})
		return nil
	})
	if err != nil {
		return nil, false, errors.New("workspace directory listing failed")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	truncated := false
	if len(entries) > maxEntries {
		entries = entries[:maxEntries]
		truncated = true
	}
	if entries == nil {
		entries = []ListEntry{}
	}
	return entries, truncated, nil
}

func listCharxEntries(ctx Context, prefix string, maxDepth int) (ListResult, error) {
	pol := VirtualRootPolicy()
	if prefix != "" && pol.IsDenied(prefix) {
		return ListResult{}, errors.New("path is denied by workspace policy")
	}
	var entries []ListEntry
	for _, e := range ctx.CharxEntries {
		norm, err := ValidateVirtualPath(e.Path)
		if err != nil {
			continue
		}
		if pol.IsDenied(norm) || !pol.IsExtensionAllowed(norm) {
			continue
		}
		rel := norm
		if prefix != "" {
			if norm != prefix && !strings.HasPrefix(norm, prefix+"/") {
				continue
			}
			rel = strings.TrimPrefix(norm, prefix+"/")
		}
		depth := strings.Count(rel, "/") + 1
		if depth > maxDepth {
			continue
		}
		entries = append(entries, ListEntry{Path: norm, Type: "file", Size: e.Size})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	truncated := false
	if len(entries) > MaxListEntriesCeiling {
		entries = entries[:MaxListEntriesCeiling]
		truncated = true
	}
	if entries == nil {
		entries = []ListEntry{}
	}
	return ListResult{
		Scope:         ScopeCard,
		Entries:       entries,
		TotalReturned: len(entries),
		Truncated:     truncated,
	}, nil
}

func listSkillEntries(ctx Context, skillFilter, subdir string, maxDepth int) (ListResult, error) {
	if len(ctx.ApprovedSkills) == 0 {
		return ListResult{Scope: ScopeSkill, Entries: []ListEntry{}}, nil
	}
	pol := VirtualRootPolicy()
	var all []ListEntry
	matchedSkill := false
	for _, sk := range ctx.ApprovedSkills {
		if skillFilter != "" && !matchesSkill(sk, skillFilter) {
			continue
		}
		matchedSkill = true
		if sk.RootDir != "" {
			walkRoot := sk.RootDir
			if subdir != "" {
				// Allow subdir to be either "<skillName>/sub" or "sub"
				subRel := subdir
				if strings.HasPrefix(subRel, sk.Name+"/") {
					subRel = strings.TrimPrefix(subRel, sk.Name+"/")
				} else if subRel == sk.Name {
					subRel = ""
				}
				if subRel != "" {
					if pol.IsDenied(subRel) {
						return ListResult{}, errors.New("path is denied by workspace policy")
					}
					resolved, err := ResolveConfinedPath(sk.RootDir, subRel, true)
					if err != nil {
						if errors.Is(err, os.ErrNotExist) {
							continue
						}
						return ListResult{}, err
					}
					walkRoot = resolved
				}
			}
			items, _, err := walkConfinedDir(sk.RootDir, walkRoot, sk.Name, pol, maxDepth, MaxListEntriesCeiling)
			if err != nil {
				return ListResult{}, err
			}
			all = append(all, items...)
		} else if sk.SkillFile != "" {
			info, err := os.Stat(sk.SkillFile)
			if err == nil && !info.IsDir() {
				p := sk.Name + "/SKILL.md"
				if subdir == "" || p == subdir || strings.HasPrefix(p, subdir+"/") {
					all = append(all, ListEntry{Path: p, Type: "file", Size: info.Size()})
				}
			}
		}
	}
	if skillFilter != "" && !matchedSkill {
		return ListResult{}, errors.New("unknown or unapproved skill")
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Path < all[j].Path })
	truncated := false
	if len(all) > MaxListEntriesCeiling {
		all = all[:MaxListEntriesCeiling]
		truncated = true
	}
	if all == nil {
		all = []ListEntry{}
	}
	return ListResult{
		Scope:         ScopeSkill,
		Entries:       all,
		TotalReturned: len(all),
		Truncated:     truncated,
	}, nil
}

// Read returns bounded UTF-8 text lines from a single allowed file in the
// requested scope, enforcing line/byte caps and contextbudget limits.
func Read(ctx Context, req ReadRequest) (ReadResult, error) {
	scope, err := normalizeScope(req.Scope)
	if err != nil {
		return ReadResult{}, err
	}
	normPath, err := ValidateVirtualPath(req.Path)
	if err != nil {
		return ReadResult{}, err
	}

	switch scope {
	case ScopeWorkspace:
		wsRoot, exists, err := CardWorkspaceRoot(ctx.DataDir, ctx.CardID)
		if err != nil {
			return ReadResult{}, err
		}
		if !exists {
			return ReadResult{}, errors.New("card workspace does not exist")
		}
		pol := LoadPolicy(wsRoot)
		if pol.IsDenied(normPath) {
			return ReadResult{}, errors.New("path is denied by workspace policy")
		}
		if !pol.IsExtensionAllowed(normPath) {
			return ReadResult{}, errors.New("file extension is not allowed")
		}
		absPath, err := ResolveConfinedPath(wsRoot, normPath, false)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return ReadResult{}, errors.New("file not found")
			}
			return ReadResult{}, err
		}
		raw, err := readBoundedFile(absPath, MaxReadFileBytes)
		if err != nil {
			return ReadResult{}, err
		}
		startLine, maxLines, maxBytes := effectiveReadCaps(pol, req, ctx.ContextWindow)
		return buildReadResult(ScopeWorkspace, normPath, raw, startLine, maxLines, maxBytes)

	case ScopeCard:
		pol := VirtualRootPolicy()
		if pol.IsDenied(normPath) {
			return ReadResult{}, errors.New("path is denied by workspace policy")
		}
		if !pol.IsExtensionAllowed(normPath) {
			return ReadResult{}, errors.New("file extension is not allowed")
		}
		if ctx.ReadCharx == nil {
			return ReadResult{}, errors.New("card archive is not available")
		}
		raw, err := ctx.ReadCharx(normPath, MaxCharxEntryBytes)
		if err != nil {
			return ReadResult{}, err
		}
		startLine, maxLines, maxBytes := effectiveReadCaps(pol, req, ctx.ContextWindow)
		return buildReadResult(ScopeCard, normPath, raw, startLine, maxLines, maxBytes)

	case ScopeSkill:
		pol := VirtualRootPolicy()
		sk, relInsideSkill, err := resolveSkillTarget(ctx.ApprovedSkills, strings.TrimSpace(req.Skill), normPath)
		if err != nil {
			return ReadResult{}, err
		}
		if pol.IsDenied(relInsideSkill) {
			return ReadResult{}, errors.New("path is denied by workspace policy")
		}
		if !pol.IsExtensionAllowed(relInsideSkill) {
			return ReadResult{}, errors.New("file extension is not allowed")
		}
		var absPath string
		if sk.RootDir != "" {
			absPath, err = ResolveConfinedPath(sk.RootDir, relInsideSkill, false)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return ReadResult{}, errors.New("skill file not found")
				}
				return ReadResult{}, err
			}
		} else if strings.EqualFold(relInsideSkill, "SKILL.md") && sk.SkillFile != "" {
			absPath, err = ResolveConfinedPath(filepath.Dir(sk.SkillFile), filepath.Base(sk.SkillFile), false)
			if err != nil {
				return ReadResult{}, err
			}
		} else {
			return ReadResult{}, errors.New("skill file not found")
		}
		raw, err := readBoundedFile(absPath, MaxReadFileBytes)
		if err != nil {
			return ReadResult{}, err
		}
		logicalPath := sk.Name + "/" + relInsideSkill
		startLine, maxLines, maxBytes := effectiveReadCaps(pol, req, ctx.ContextWindow)
		return buildReadResult(ScopeSkill, logicalPath, raw, startLine, maxLines, maxBytes)

	default:
		return ReadResult{}, errors.New("unsupported workspace scope")
	}
}

func buildReadResult(scope, logicalPath string, raw []byte, startLine, maxLines, maxBytes int) (ReadResult, error) {
	if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return ReadResult{}, errors.New("binary or non-UTF-8 file is not allowed")
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" && strings.HasSuffix(text, "\n") {
		lines = lines[:len(lines)-1]
	}
	totalLines := len(lines)
	if totalLines == 0 {
		return ReadResult{
			Scope:      scope,
			Path:       logicalPath,
			StartLine:  1,
			TotalLines: 0,
		}, nil
	}
	if startLine > totalLines {
		return ReadResult{
			Scope:      scope,
			Path:       logicalPath,
			StartLine:  startLine,
			TotalLines: totalLines,
		}, nil
	}

	var sb strings.Builder
	returned := 0
	truncated := false
	for idx := startLine - 1; idx < totalLines; idx++ {
		if returned >= maxLines {
			truncated = true
			break
		}
		line := lines[idx]
		addLen := len(line)
		if returned > 0 {
			addLen++ // newline separator
		}
		if sb.Len()+addLen > maxBytes {
			if returned == 0 {
				// Truncate single oversized line safely on a UTF-8 rune boundary.
				sb.WriteString(truncateUTF8Bytes(line, maxBytes))
				returned = 1
			}
			truncated = true
			break
		}
		if returned > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(line)
		returned++
	}
	if !truncated && startLine-1+returned < totalLines {
		truncated = true
	}
	content := sb.String()
	res := ReadResult{
		Scope:           scope,
		Path:            logicalPath,
		Content:         content,
		StartLine:       startLine,
		TotalLines:      totalLines,
		ReturnedLines:   returned,
		Truncated:       truncated,
		Bytes:           len(content),
		EstimatedTokens: contextbudget.TokensForBytes(len(content)),
	}
	if truncated {
		next := startLine + returned
		if next <= totalLines {
			res.NextStartLine = next
		} else {
			res.NextStartLine = startLine + 1
		}
	}
	return res, nil
}

// Search performs a bounded case-insensitive substring search across allowed
// plain-text files in the requested scope.
func Search(ctx Context, req SearchRequest) (SearchResult, error) {
	scope, err := normalizeScope(req.Scope)
	if err != nil {
		return SearchResult{}, err
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return SearchResult{}, errors.New("search query is empty")
	}
	dir := strings.TrimSpace(req.Dir)
	if dir == "" {
		dir = strings.TrimSpace(req.Subdir)
	}
	maxMatches := req.MaxMatches
	if maxMatches <= 0 || maxMatches > MaxSearchMatchesCeiling {
		maxMatches = MaxSearchMatchesCeiling
	}

	listRes, err := List(ctx, ListRequest{
		Scope:    scope,
		Subdir:   dir,
		MaxDepth: MaxListDepthCeiling,
		Skill:    req.Skill,
	})
	if err != nil {
		return SearchResult{}, err
	}

	queryLow := strings.ToLower(query)
	var matches []SearchMatch
	totalBytes := 0
	truncated := listRes.Truncated

	for _, entry := range listRes.Entries {
		if entry.Type != "file" {
			continue
		}
		if entry.Size > MaxSearchFileBytes {
			continue
		}
		raw, err := readRawEntry(ctx, scope, entry.Path)
		if err != nil || bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
			continue
		}
		lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
		for idx, line := range lines {
			if !strings.Contains(strings.ToLower(line), queryLow) {
				continue
			}
			snippet := strings.TrimSpace(line)
			if len(snippet) > 240 {
				snippet = truncateUTF8Bytes(snippet, 240) + "..."
			}
			entryCost := len(entry.Path) + len(snippet) + 16
			if len(matches) >= maxMatches || totalBytes+entryCost > MaxSearchBytesCeiling {
				truncated = true
				return SearchResult{
					Scope:     scope,
					Query:     query,
					Matches:   matches,
					Truncated: true,
				}, nil
			}
			matches = append(matches, SearchMatch{
				Path:    entry.Path,
				Line:    idx + 1,
				Snippet: snippet,
			})
			totalBytes += entryCost
		}
	}
	if matches == nil {
		matches = []SearchMatch{}
	}
	return SearchResult{
		Scope:     scope,
		Query:     query,
		Matches:   matches,
		Truncated: truncated,
	}, nil
}

func readRawEntry(ctx Context, scope, logicalPath string) ([]byte, error) {
	switch scope {
	case ScopeWorkspace:
		wsRoot, exists, err := CardWorkspaceRoot(ctx.DataDir, ctx.CardID)
		if err != nil || !exists {
			return nil, errors.New("workspace unavailable")
		}
		pol := LoadPolicy(wsRoot)
		if pol.IsDenied(logicalPath) || !pol.IsExtensionAllowed(logicalPath) {
			return nil, errors.New("denied")
		}
		absPath, err := ResolveConfinedPath(wsRoot, logicalPath, false)
		if err != nil {
			return nil, err
		}
		return readBoundedFile(absPath, MaxSearchFileBytes)
	case ScopeCard:
		if ctx.ReadCharx == nil {
			return nil, errors.New("charx unavailable")
		}
		return ctx.ReadCharx(logicalPath, MaxSearchFileBytes)
	case ScopeSkill:
		sk, rel, err := resolveSkillTarget(ctx.ApprovedSkills, "", logicalPath)
		if err != nil {
			return nil, err
		}
		if sk.RootDir != "" {
			absPath, err := ResolveConfinedPath(sk.RootDir, rel, false)
			if err != nil {
				return nil, err
			}
			return readBoundedFile(absPath, MaxSearchFileBytes)
		}
		if strings.EqualFold(rel, "SKILL.md") && sk.SkillFile != "" {
			absPath, err := ResolveConfinedPath(filepath.Dir(sk.SkillFile), filepath.Base(sk.SkillFile), false)
			if err != nil {
				return nil, err
			}
			return readBoundedFile(absPath, MaxSearchFileBytes)
		}
		return nil, errors.New("not found")
	default:
		return nil, errors.New("unsupported scope")
	}
}

func matchesSkill(sk SkillRoot, selector string) bool {
	sel := strings.TrimSpace(selector)
	if sel == "" {
		return false
	}
	return sk.Name == sel || (sk.ID != "" && sk.ID == sel)
}

func resolveSkillTarget(skills []SkillRoot, skillParam, normPath string) (SkillRoot, string, error) {
	if len(skills) == 0 {
		return SkillRoot{}, "", errors.New("no approved skills available")
	}
	if skillParam != "" {
		for _, sk := range skills {
			if matchesSkill(sk, skillParam) {
				rel := normPath
				if strings.HasPrefix(rel, sk.Name+"/") {
					rel = strings.TrimPrefix(rel, sk.Name+"/")
				}
				return sk, rel, nil
			}
		}
		return SkillRoot{}, "", errors.New("unknown or unapproved skill")
	}
	slash := strings.IndexByte(normPath, '/')
	if slash <= 0 {
		// Allow passing just the skill name/id to read its SKILL.md
		for _, sk := range skills {
			if matchesSkill(sk, normPath) {
				return sk, "SKILL.md", nil
			}
		}
		return SkillRoot{}, "", errors.New("skill path must be <skill_name>/<relative_path>")
	}
	prefix := normPath[:slash]
	rel := normPath[slash+1:]
	for _, sk := range skills {
		if matchesSkill(sk, prefix) {
			cleanRel, err := ValidateVirtualPath(rel)
			if err != nil {
				return SkillRoot{}, "", err
			}
			return sk, cleanRel, nil
		}
	}
	return SkillRoot{}, "", errors.New("unknown or unapproved skill")
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	b := []byte(s[:maxBytes])
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}
