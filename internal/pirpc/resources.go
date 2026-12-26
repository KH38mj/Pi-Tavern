package pirpc

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/workspace"
)

// ResourceScope identifies the active card and session for evaluating
// card-scoped Pi resource grants.
type ResourceScope struct {
	CardID      string
	CardVersion string
	SessionID   string
}

// ResourceGrant is an optional scoped grant entry inside runtime-resources.json.
// When CardID or CardVersion is non-empty, the grant applies only to turns
// matching that card/version. Expired grants are ignored (fail closed).
type ResourceGrant struct {
	ID              string   `json:"id,omitempty"`
	Source          string   `json:"source,omitempty"`
	Version         string   `json:"version,omitempty"`
	CardID          string   `json:"card_id,omitempty"`
	CardVersion     string   `json:"card_version,omitempty"`
	Operation       string   `json:"operation,omitempty"`
	TargetScope     string   `json:"target_scope,omitempty"`
	ExpiresAt       string   `json:"expires_at,omitempty"`
	Extensions      []string `json:"extensions,omitempty"`
	Skills          []string `json:"skills,omitempty"`
	PromptTemplates []string `json:"promptTemplates,omitempty"`
	MCPConfig       string   `json:"mcpConfig,omitempty"`
}

// RuntimeResources is the host-approved allowlist of Pi resources loaded into a
// bundled runtime. Discovery stays disabled; an item is loaded only when the
// host manifest names it, its scope/expiry matches, and it stays confined to
// the dedicated agent dir.
type RuntimeResources struct {
	Extensions      []string        `json:"extensions,omitempty"`
	Skills          []string        `json:"skills,omitempty"`
	PromptTemplates []string        `json:"promptTemplates,omitempty"`
	MCPConfig       string          `json:"mcpConfig,omitempty"`
	CardID          string          `json:"card_id,omitempty"`
	CardVersion     string          `json:"card_version,omitempty"`
	ExpiresAt       string          `json:"expires_at,omitempty"`
	Grants          []ResourceGrant `json:"grants,omitempty"`
}

const runtimeResourcesFile = "runtime-resources.json"

func loadRuntimeResources(agentDir string) (RuntimeResources, error) {
	res, _, err := loadRuntimeResourcesForScope(agentDir, ResourceScope{}, time.Now())
	return res, err
}

func loadRuntimeResourcesForScope(agentDir string, scope ResourceScope, now time.Time) (RuntimeResources, time.Time, error) {
	var manifest RuntimeResources
	var earliestExpiry time.Time
	if strings.TrimSpace(agentDir) == "" {
		return manifest, earliestExpiry, nil
	}
	raw, err := os.ReadFile(filepath.Join(agentDir, runtimeResourcesFile))
	if errors.Is(err, os.ErrNotExist) {
		return manifest, earliestExpiry, nil
	}
	if err != nil {
		return RuntimeResources{}, earliestExpiry, fmt.Errorf("runtime resources manifest unreadable: %w", err)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return RuntimeResources{}, earliestExpiry, fmt.Errorf("runtime resources manifest invalid: %w", err)
	}
	root, err := filepath.Abs(agentDir)
	if err != nil {
		return RuntimeResources{}, earliestExpiry, err
	}

	resolve := func(label, rel string, wantDirAllowed bool) (string, error) {
		abs, err := workspace.ResolveConfinedPath(root, rel, wantDirAllowed)
		if err != nil {
			return "", fmt.Errorf("%s: %w", label, err)
		}
		return abs, nil
	}
	validateMCP := func(rel string) (string, error) {
		q, err := resolve("mcp config", rel, false)
		if err != nil {
			return "", err
		}
		rawMCP, err := os.ReadFile(q)
		if err != nil {
			return "", fmt.Errorf("mcp config unreadable: %w", err)
		}
		if len(rawMCP) > 1<<20 {
			return "", errors.New("mcp config exceeds 1 MiB")
		}
		var doc map[string]any
		if err := json.Unmarshal(rawMCP, &doc); err != nil {
			return "", fmt.Errorf("mcp config invalid JSON: %w", err)
		}
		if _, ok := doc["mcpServers"].(map[string]any); !ok {
			return "", errors.New("mcp config must contain an mcpServers object")
		}
		if filepath.Clean(q) != filepath.Join(root, "mcp.json") {
			return "", errors.New("mcpConfig must be mcp.json in the agent dir")
		}
		return q, nil
	}

	var effective RuntimeResources
	seenExt := make(map[string]bool)
	seenSkill := make(map[string]bool)
	seenPrompt := make(map[string]bool)

	recordExpiry := func(t time.Time) {
		if t.IsZero() {
			return
		}
		if earliestExpiry.IsZero() || t.Before(earliestExpiry) {
			earliestExpiry = t
		}
	}

	applySlice := func(cardID, cardVersion, expiresAt string, exts, skills, prompts []string, mcp string) error {
		var expTime time.Time
		if strings.TrimSpace(expiresAt) != "" {
			parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(expiresAt))
			if err != nil {
				return fmt.Errorf("invalid expires_at timestamp: %w", err)
			}
			expTime = parsed
		}
		// Always validate referenced paths even if inactive so corrupt manifests fail closed.
		resolvedExts := make([]string, 0, len(exts))
		for _, p := range exts {
			q, err := resolve("extension", p, false)
			if err != nil {
				return err
			}
			resolvedExts = append(resolvedExts, q)
		}
		resolvedSkills := make([]string, 0, len(skills))
		for _, p := range skills {
			q, err := resolve("skill", p, true)
			if err != nil {
				return err
			}
			resolvedSkills = append(resolvedSkills, q)
		}
		resolvedPrompts := make([]string, 0, len(prompts))
		for _, p := range prompts {
			q, err := resolve("prompt template", p, true)
			if err != nil {
				return err
			}
			resolvedPrompts = append(resolvedPrompts, q)
		}
		resolvedMCP := ""
		if strings.TrimSpace(mcp) != "" {
			q, err := validateMCP(mcp)
			if err != nil {
				return err
			}
			resolvedMCP = q
		}

		// Evaluate scope & expiry match.
		if !expTime.IsZero() && !now.Before(expTime) {
			return nil
		}
		if strings.TrimSpace(cardID) != "" && strings.TrimSpace(cardID) != strings.TrimSpace(scope.CardID) {
			return nil
		}
		if strings.TrimSpace(cardVersion) != "" && strings.TrimSpace(cardVersion) != strings.TrimSpace(scope.CardVersion) {
			return nil
		}

		if len(resolvedExts) > 0 || len(resolvedSkills) > 0 || len(resolvedPrompts) > 0 || resolvedMCP != "" {
			recordExpiry(expTime)
		}
		for _, q := range resolvedExts {
			if !seenExt[q] {
				seenExt[q] = true
				effective.Extensions = append(effective.Extensions, q)
			}
		}
		for _, q := range resolvedSkills {
			if !seenSkill[q] {
				seenSkill[q] = true
				effective.Skills = append(effective.Skills, q)
			}
		}
		for _, q := range resolvedPrompts {
			if !seenPrompt[q] {
				seenPrompt[q] = true
				effective.PromptTemplates = append(effective.PromptTemplates, q)
			}
		}
		if resolvedMCP != "" {
			effective.MCPConfig = resolvedMCP
		}
		return nil
	}

	if err := applySlice(
		manifest.CardID, manifest.CardVersion, manifest.ExpiresAt,
		manifest.Extensions, manifest.Skills, manifest.PromptTemplates, manifest.MCPConfig,
	); err != nil {
		return RuntimeResources{}, time.Time{}, err
	}
	for _, g := range manifest.Grants {
		if err := applySlice(
			g.CardID, g.CardVersion, g.ExpiresAt,
			g.Extensions, g.Skills, g.PromptTemplates, g.MCPConfig,
		); err != nil {
			return RuntimeResources{}, time.Time{}, err
		}
	}

	return effective, earliestExpiry, nil
}

// indexApprovedSkills extracts safe logical skill roots from resolved skill
// paths without exposing raw filesystem paths to prompts or tools.
func indexApprovedSkills(skillPaths []string) []workspace.SkillRoot {
	var out []workspace.SkillRoot
	seen := make(map[string]bool)
	for _, p := range skillPaths {
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		var rootDir, skillFile string
		if info.IsDir() {
			rootDir = p
			candidate := filepath.Join(p, "SKILL.md")
			if st, sErr := os.Stat(candidate); sErr == nil && !st.IsDir() {
				skillFile = candidate
			}
		} else {
			skillFile = p
		}
		name := parseSkillName(skillFile, p)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, workspace.SkillRoot{
			Name:      name,
			ID:        "skill:" + name,
			RootDir:   rootDir,
			SkillFile: skillFile,
		})
	}
	return out
}

func parseSkillName(skillFile, fallbackPath string) string {
	if skillFile != "" {
		if f, err := os.Open(skillFile); err == nil {
			defer f.Close()
			sc := bufio.NewScanner(f)
			inFrontmatter := false
			lineNo := 0
			for sc.Scan() && lineNo < 40 {
				line := strings.TrimSpace(sc.Text())
				lineNo++
				if lineNo == 1 && line == "---" {
					inFrontmatter = true
					continue
				}
				if inFrontmatter {
					if line == "---" {
						break
					}
					if strings.HasPrefix(strings.ToLower(line), "name:") {
						val := strings.TrimSpace(line[len("name:"):])
						val = strings.Trim(val, `"'`)
						if val != "" {
							return val
						}
					}
				}
			}
		}
	}
	base := filepath.Base(fallbackPath)
	if strings.EqualFold(base, "SKILL.md") {
		base = filepath.Base(filepath.Dir(fallbackPath))
	}
	return strings.TrimSuffix(base, filepath.Ext(base))
}
