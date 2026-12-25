package pirpc

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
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

type resourcePathMeta struct {
	path string
	meta fileMeta
}

type cachedRuntimeResources struct {
	manifestMeta fileMeta
	hasMCP       bool
	mcpMeta      fileMeta
	pathMetas    []resourcePathMeta
	cachedAt     time.Time
	resources    RuntimeResources
}

var (
	runtimeResourcesCacheMu    sync.RWMutex
	runtimeResourcesCache      = map[string]cachedRuntimeResources{}
	runtimeResourcesParseCount atomic.Int64
)

func resetRuntimeResourcesCache() {
	runtimeResourcesCacheMu.Lock()
	runtimeResourcesCache = map[string]cachedRuntimeResources{}
	runtimeResourcesCacheMu.Unlock()
	runtimeResourcesParseCount.Store(0)
}

func cloneRuntimeResources(res RuntimeResources) RuntimeResources {
	out := RuntimeResources{MCPConfig: res.MCPConfig}
	if len(res.Extensions) > 0 {
		out.Extensions = append([]string(nil), res.Extensions...)
	}
	if len(res.Skills) > 0 {
		out.Skills = append([]string(nil), res.Skills...)
	}
	if len(res.PromptTemplates) > 0 {
		out.PromptTemplates = append([]string(nil), res.PromptTemplates...)
	}
	return out
}

func cachedResourcesStillValid(entry cachedRuntimeResources, manifestInfo os.FileInfo, now time.Time) bool {
	if !manifestInfo.Mode().IsRegular() {
		return false
	}
	if entry.manifestMeta != fileMetaFromInfo(manifestInfo) || !isMetadataCacheable(manifestInfo.ModTime(), entry.cachedAt, now) {
		return false
	}
	if entry.hasMCP {
		mcpInfo, err := os.Stat(entry.resources.MCPConfig)
		if err != nil || !mcpInfo.Mode().IsRegular() {
			return false
		}
		if entry.mcpMeta != fileMetaFromInfo(mcpInfo) || !isMetadataCacheable(mcpInfo.ModTime(), entry.cachedAt, now) {
			return false
		}
	}
	for _, pm := range entry.pathMetas {
		li, err := os.Lstat(pm.path)
		if err != nil || fileMetaFromInfo(li) != pm.meta {
			return false
		}
	}
	return true
}

func deleteCachedRuntimeResources(root string) {
	runtimeResourcesCacheMu.Lock()
	delete(runtimeResourcesCache, root)
	runtimeResourcesCacheMu.Unlock()
}

func loadRuntimeResources(agentDir string) (RuntimeResources, error) {
	var res RuntimeResources
	if strings.TrimSpace(agentDir) == "" {
		return res, nil
	}
	root, err := filepath.Abs(agentDir)
	if err != nil {
		return res, err
	}
	manifestPath := filepath.Join(root, runtimeResourcesFile)
	manifestInfo, statErr := os.Stat(manifestPath)
	if errors.Is(statErr, os.ErrNotExist) {
		deleteCachedRuntimeResources(root)
		return res, nil
	}
	if statErr != nil {
		deleteCachedRuntimeResources(root)
		return res, fmt.Errorf("runtime resources manifest unreadable: %w", statErr)
	}
	now := time.Now()
	runtimeResourcesCacheMu.RLock()
	cached, ok := runtimeResourcesCache[root]
	runtimeResourcesCacheMu.RUnlock()
	if ok && cachedResourcesStillValid(cached, manifestInfo, now) {
		return cloneRuntimeResources(cached.resources), nil
	}

	runtimeResourcesParseCount.Add(1)
	raw, err := os.ReadFile(manifestPath)
	if errors.Is(err, os.ErrNotExist) {
		deleteCachedRuntimeResources(root)
		return res, nil
	}
	if err != nil {
		deleteCachedRuntimeResources(root)
		return res, fmt.Errorf("runtime resources manifest unreadable: %w", err)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil {
		deleteCachedRuntimeResources(root)
		return res, fmt.Errorf("runtime resources manifest invalid: %w", err)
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
	var pathMetas []resourcePathMeta
	recordPathMeta := func(p string) {
		if li, lErr := os.Lstat(p); lErr == nil {
			pathMetas = append(pathMetas, resourcePathMeta{path: p, meta: fileMetaFromInfo(li)})
		}
	}
	for i, p := range res.Extensions {
		q, err := resolve("extension", p, false)
		if err != nil {
			deleteCachedRuntimeResources(root)
			return res, err
		}
		res.Extensions[i] = q
		recordPathMeta(q)
	}
	for i, p := range res.Skills {
		q, err := resolve("skill", p, true)
		if err != nil {
			deleteCachedRuntimeResources(root)
			return res, err
		}
		res.Skills[i] = q
		recordPathMeta(q)
	}
	for i, p := range res.PromptTemplates {
		q, err := resolve("prompt template", p, true)
		if err != nil {
			deleteCachedRuntimeResources(root)
			return res, err
		}
		res.PromptTemplates[i] = q
		recordPathMeta(q)
	}
	var hasMCP bool
	var mcpInfo os.FileInfo
	if res.MCPConfig != "" {
		q, err := resolve("mcp config", res.MCPConfig, false)
		if err != nil {
			deleteCachedRuntimeResources(root)
			return res, err
		}
		mcpInfo, err = os.Stat(q)
		if err != nil {
			deleteCachedRuntimeResources(root)
			return res, fmt.Errorf("mcp config unreadable: %w", err)
		}
		raw, err := os.ReadFile(q)
		if err != nil {
			deleteCachedRuntimeResources(root)
			return res, fmt.Errorf("mcp config unreadable: %w", err)
		}
		if len(raw) > 1<<20 {
			deleteCachedRuntimeResources(root)
			return res, errors.New("mcp config exceeds 1 MiB")
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			deleteCachedRuntimeResources(root)
			return res, fmt.Errorf("mcp config invalid JSON: %w", err)
		}
		if _, ok := doc["mcpServers"].(map[string]any); !ok {
			deleteCachedRuntimeResources(root)
			return res, errors.New("mcp config must contain an mcpServers object")
		}
		if filepath.Clean(q) != filepath.Join(root, "mcp.json") {
			deleteCachedRuntimeResources(root)
			return res, errors.New("mcpConfig must be mcp.json in the agent dir")
		}
		res.MCPConfig = q
		hasMCP = true
		recordPathMeta(q)
	}

	canCache := manifestInfo.Mode().IsRegular() && isModTimeCacheable(manifestInfo.ModTime(), now)
	if canCache && hasMCP {
		canCache = mcpInfo != nil && mcpInfo.Mode().IsRegular() && isModTimeCacheable(mcpInfo.ModTime(), now)
	}
	if canCache {
		entry := cachedRuntimeResources{
			manifestMeta: fileMetaFromInfo(manifestInfo),
			hasMCP:       hasMCP,
			pathMetas:    pathMetas,
			cachedAt:     now,
			resources:    cloneRuntimeResources(res),
		}
		if hasMCP {
			entry.mcpMeta = fileMetaFromInfo(mcpInfo)
		}
		runtimeResourcesCacheMu.Lock()
		runtimeResourcesCache[root] = entry
		runtimeResourcesCacheMu.Unlock()
	} else {
		deleteCachedRuntimeResources(root)
	}
	return res, nil
}
