package pirpc

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// RuntimeResources is the host-approved allowlist of Pi resources loaded into a
// bundled runtime. Discovery stays disabled; an item is loaded only when the
// host manifest names it and it stays confined to the dedicated agent dir.
type RuntimeResources struct {
	Extensions      []string `json:"extensions,omitempty"`
	Skills          []string `json:"skills,omitempty"`
	PromptTemplates []string `json:"promptTemplates,omitempty"`
	MCPConfig       string   `json:"mcpConfig,omitempty"`
}

const runtimeResourcesFile = "runtime-resources.json"

func loadRuntimeResources(agentDir string) (RuntimeResources, error) {
	var res RuntimeResources
	if strings.TrimSpace(agentDir) == "" {
		return res, nil
	}
	raw, err := os.ReadFile(filepath.Join(agentDir, runtimeResourcesFile))
	if errors.Is(err, os.ErrNotExist) {
		return res, nil
	}
	if err != nil {
		return res, fmt.Errorf("runtime resources manifest unreadable: %w", err)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil {
		return res, fmt.Errorf("runtime resources manifest invalid: %w", err)
	}
	root, err := filepath.Abs(agentDir)
	if err != nil {
		return res, err
	}
	resolve := func(label, rel string, wantDirAllowed bool) (string, error) {
		if strings.TrimSpace(rel) == "" {
			return "", fmt.Errorf("%s path is empty", label)
		}
		if filepath.IsAbs(rel) {
			return "", fmt.Errorf("%s path must be relative to the agent dir", label)
		}
		abs, err := filepath.Abs(filepath.Join(root, rel))
		if err != nil {
			return "", err
		}
		relToRoot, err := filepath.Rel(root, abs)
		if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("%s path escapes the agent dir", label)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return "", fmt.Errorf("%s not accessible: %w", label, err)
		}
		if !wantDirAllowed && info.IsDir() {
			return "", fmt.Errorf("%s must be a file", label)
		}
		realRoot, rErr := filepath.EvalSymlinks(root)
		realTarget, tErr := filepath.EvalSymlinks(abs)
		if rErr == nil && tErr == nil {
			relReal, err := filepath.Rel(realRoot, realTarget)
			if err != nil || relReal == ".." || strings.HasPrefix(relReal, ".."+string(filepath.Separator)) {
				return "", fmt.Errorf("%s resolves outside the agent dir", label)
			}
		}
		return abs, nil
	}
	for i, p := range res.Extensions {
		q, err := resolve("extension", p, false)
		if err != nil {
			return res, err
		}
		res.Extensions[i] = q
	}
	for i, p := range res.Skills {
		q, err := resolve("skill", p, true)
		if err != nil {
			return res, err
		}
		res.Skills[i] = q
	}
	for i, p := range res.PromptTemplates {
		q, err := resolve("prompt template", p, true)
		if err != nil {
			return res, err
		}
		res.PromptTemplates[i] = q
	}
	if res.MCPConfig != "" {
		q, err := resolve("mcp config", res.MCPConfig, false)
		if err != nil {
			return res, err
		}
		raw, err := os.ReadFile(q)
		if err != nil {
			return res, fmt.Errorf("mcp config unreadable: %w", err)
		}
		if len(raw) > 1<<20 {
			return res, errors.New("mcp config exceeds 1 MiB")
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			return res, fmt.Errorf("mcp config invalid JSON: %w", err)
		}
		if _, ok := doc["mcpServers"].(map[string]any); !ok {
			return res, errors.New("mcp config must contain an mcpServers object")
		}
		if filepath.Clean(q) != filepath.Join(root, "mcp.json") {
			return res, errors.New("mcpConfig must be mcp.json in the agent dir")
		}
		res.MCPConfig = q
	}
	return res, nil
}
