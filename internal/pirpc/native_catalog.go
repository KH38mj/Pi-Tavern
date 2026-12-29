package pirpc

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// NativeModelDef holds one built-in chat model definition read directly from the
// locked Pi runtime's catalog (zero hardcoded model tables, zero network requests).
type NativeModelDef struct {
	ID                            string         `json:"id"`
	Name                          string         `json:"name,omitempty"`
	API                           string         `json:"api,omitempty"`
	BaseURL                       string         `json:"baseUrl,omitempty"`
	Provider                      string         `json:"provider,omitempty"`
	Reasoning                     bool           `json:"reasoning,omitempty"`
	ThinkingLevelMap              map[string]any `json:"thinkingLevelMap,omitempty"`
	Input                         []string       `json:"input,omitempty"`
	InputLimits                   map[string]any `json:"inputLimits,omitempty"`
	Cost                          map[string]any `json:"cost,omitempty"`
	PromptCache                   map[string]any `json:"promptCache,omitempty"`
	ContextWindow                 int            `json:"contextWindow,omitempty"`
	MaxTokens                     int            `json:"maxTokens,omitempty"`
	SamplingParams                map[string]any `json:"samplingParams,omitempty"`
	SamplingParamsByThinkingLevel map[string]any `json:"samplingParamsByThinkingLevel,omitempty"`
	Headers                       map[string]string `json:"headers,omitempty"`
	Compat                        map[string]any `json:"compat,omitempty"`
	Type                          string         `json:"type,omitempty"`
}

// SupportsVision reports whether this native model declares "image" input support.
func (m NativeModelDef) SupportsVision() bool {
	return modelSupportsInput(m.Input, "image")
}

// ToModelsJSONEntry converts this native model into a Pi models.json ModelDefinitionSchema
// object (omitting provider/baseUrl/type which belong to the provider entry or internal metadata).
func (m NativeModelDef) ToModelsJSONEntry() map[string]any {
	entry := map[string]any{
		"id":        m.ID,
		"reasoning": m.Reasoning,
	}
	if strings.TrimSpace(m.Name) != "" {
		entry["name"] = m.Name
	} else {
		entry["name"] = m.ID
	}
	if strings.TrimSpace(m.API) != "" {
		entry["api"] = m.API
	}
	if len(m.Input) > 0 {
		entry["input"] = append([]string(nil), m.Input...)
	} else {
		entry["input"] = []string{"text"}
	}
	if m.ContextWindow > 0 {
		entry["contextWindow"] = m.ContextWindow
	}
	if m.MaxTokens > 0 {
		entry["maxTokens"] = m.MaxTokens
	}
	if len(m.ThinkingLevelMap) > 0 {
		entry["thinkingLevelMap"] = cloneAnyMap(m.ThinkingLevelMap)
	}
	if len(m.InputLimits) > 0 {
		entry["inputLimits"] = cloneAnyMap(m.InputLimits)
	}
	if len(m.Cost) > 0 {
		entry["cost"] = cloneAnyMap(m.Cost)
	}
	if len(m.PromptCache) > 0 {
		entry["promptCache"] = cloneAnyMap(m.PromptCache)
	}
	if len(m.SamplingParams) > 0 {
		entry["samplingParams"] = cloneAnyMap(m.SamplingParams)
	}
	if len(m.SamplingParamsByThinkingLevel) > 0 {
		entry["samplingParamsByThinkingLevel"] = cloneAnyMap(m.SamplingParamsByThinkingLevel)
	}
	if len(m.Headers) > 0 {
		hc := make(map[string]string, len(m.Headers))
		for k, v := range m.Headers {
			hc[k] = v
		}
		entry["headers"] = hc
	}
	if len(m.Compat) > 0 {
		entry["compat"] = cloneAnyMap(m.Compat)
	}
	return entry
}

// ToModelInfo converts this native model into a catalog ModelInfo entry.
func (m NativeModelDef) ToModelInfo(providerKey string) ModelInfo {
	name := strings.TrimSpace(m.Name)
	if name == "" {
		name = m.ID
	}
	inp := append([]string(nil), m.Input...)
	if len(inp) == 0 {
		inp = []string{"text"}
	}
	return ModelInfo{
		ID:             providerKey + "/" + m.ID,
		Provider:       providerKey,
		ModelID:        m.ID,
		Name:           name,
		API:            m.API,
		ContextWindow:  m.ContextWindow,
		MaxOutput:      m.MaxTokens,
		Reasoning:      m.Reasoning,
		Input:          inp,
		Source:         "pi",
		CatalogVisible: true,
	}
}

func cloneAnyMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	raw, err := json.Marshal(in)
	if err != nil {
		out := make(map[string]any, len(in))
		for k, v := range in {
			out[k] = v
		}
		return out
	}
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

type nativeCatalogCacheKey struct {
	kind        string
	root        string
	entryPath   string
	bin         string
	version     string
	manifestSHA string
}

var (
	nativeCatalogCache   sync.Map // nativeCatalogCacheKey -> map[string][]NativeModelDef
	nativeCatalogLoadMu  sync.Mutex
	nativeCatalogTestMu  sync.RWMutex
	nativeCatalogTestMap map[string][]NativeModelDef
)

// SetNativeCatalogForTest injects a deterministic native catalog for unit tests
// that do not have a Pi runtime installed. Pass nil to restore normal discovery.
func SetNativeCatalogForTest(catalog map[string][]NativeModelDef) {
	nativeCatalogTestMu.Lock()
	defer nativeCatalogTestMu.Unlock()
	if catalog == nil {
		nativeCatalogTestMap = nil
		return
	}
	cp := make(map[string][]NativeModelDef, len(catalog))
	for k, v := range catalog {
		cp[strings.TrimSpace(k)] = append([]NativeModelDef(nil), v...)
	}
	nativeCatalogTestMap = cp
}

// ClearNativeCatalogCache clears the in-memory native catalog cache (for tests).
func ClearNativeCatalogCache() {
	nativeCatalogCache.Range(func(k, _ any) bool {
		nativeCatalogCache.Delete(k)
		return true
	})
}

// LoadNativeProviderModels returns the built-in chat models for a native provider
// from the locked Pi runtime (zero network, zero hardcoded model tables).
func LoadNativeProviderModels(policy SourcePolicy, provider string) []NativeModelDef {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return nil
	}
	cat := LoadNativeProviderCatalog(policy)
	if len(cat) == 0 {
		return nil
	}
	list := cat[provider]
	if len(list) == 0 {
		return nil
	}
	return append([]NativeModelDef(nil), list...)
}

// FindNativeProviderModel looks up one built-in model on a native provider.
func FindNativeProviderModel(policy SourcePolicy, provider, modelID string) (NativeModelDef, bool) {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return NativeModelDef{}, false
	}
	for _, m := range LoadNativeProviderModels(policy, provider) {
		if m.ID == modelID {
			return m, true
		}
	}
	return NativeModelDef{}, false
}

// LoadNativeProviderCatalog loads all built-in provider chat models from the
// resolved locked Pi runtime without performing any network requests or touching
// personal Pi configuration.
func LoadNativeProviderCatalog(policy SourcePolicy) map[string][]NativeModelDef {
	nativeCatalogTestMu.RLock()
	if nativeCatalogTestMap != nil {
		out := make(map[string][]NativeModelDef, len(nativeCatalogTestMap))
		for k, v := range nativeCatalogTestMap {
			out[k] = append([]NativeModelDef(nil), v...)
		}
		nativeCatalogTestMu.RUnlock()
		return out
	}
	nativeCatalogTestMu.RUnlock()

	src, err := ResolvePiSourceWithPolicy(policy)
	if err != nil {
		return nil
	}
	key := nativeCatalogCacheKey{
		kind:        src.Kind,
		root:        src.Root,
		entryPath:   src.EntryPath,
		bin:         src.Bin,
		version:     src.PiVersion,
		manifestSHA: src.manifestSHA,
	}
	if cached, ok := nativeCatalogCache.Load(key); ok {
		return cached.(map[string][]NativeModelDef)
	}

	nativeCatalogLoadMu.Lock()
	defer nativeCatalogLoadMu.Unlock()
	if cached, ok := nativeCatalogCache.Load(key); ok {
		return cached.(map[string][]NativeModelDef)
	}

	var catalog map[string][]NativeModelDef
	// Fast path: read @earendil-works/pi-ai/dist/providers/data/*.json directly (0ms, no subprocess).
	if dataDir := locatePiAIProvidersDataDir(src); dataDir != "" {
		catalog = readProvidersDataDir(dataDir)
	}
	// Bundled path: invoke bundled Node once against dist/bundle/index.js with an empty isolated agentDir.
	if len(catalog) == 0 {
		if indexPath := locatePiBundleIndexJS(src); indexPath != "" {
			catalog = loadCatalogViaBundleIndex(src, indexPath)
		}
	}
	if len(catalog) > 0 {
		nativeCatalogCache.Store(key, catalog)
	}
	return catalog
}

func resolvePiPackageCandidates(src PiSource) []string {
	var bases []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if resolved, err := filepath.EvalSymlinks(p); err == nil && resolved != "" {
			p = resolved
		}
		bases = append(bases, p)
	}
	if src.EntryPath != "" {
		add(filepath.Dir(src.EntryPath))
		add(filepath.Dir(filepath.Dir(src.EntryPath)))
		add(filepath.Dir(filepath.Dir(filepath.Dir(src.EntryPath))))
	}
	for _, a := range src.BaseArgs {
		if strings.HasSuffix(strings.ToLower(a), ".js") {
			add(filepath.Dir(a))
			add(filepath.Dir(filepath.Dir(a)))
			add(filepath.Dir(filepath.Dir(filepath.Dir(a))))
		}
	}
	if src.Root != "" {
		add(src.Root)
		add(filepath.Join(src.Root, "pi"))
	}
	if src.Bin != "" {
		add(filepath.Dir(src.Bin))
		// If src.Bin is a small wrapper script referencing a cli.js path, extract it.
		if raw, err := os.ReadFile(src.Bin); err == nil && len(raw) < 4096 {
			text := string(raw)
			for _, field := range strings.Fields(text) {
				cleaned := strings.Trim(field, `"'`)
				if strings.HasSuffix(cleaned, "cli.js") && filepath.IsAbs(cleaned) {
					if _, stErr := os.Stat(cleaned); stErr == nil {
						add(filepath.Dir(cleaned))
						add(filepath.Dir(filepath.Dir(cleaned)))
						add(filepath.Dir(filepath.Dir(filepath.Dir(cleaned))))
					}
				}
			}
		}
	}
	return bases
}

func locatePiAIProvidersDataDir(src PiSource) string {
	seen := make(map[string]bool)
	for _, base := range resolvePiPackageCandidates(src) {
		candidates := []string{
			filepath.Join(base, "node_modules", "@earendil-works", "pi-ai", "dist", "providers", "data"),
			filepath.Join(base, "..", "pi-ai", "dist", "providers", "data"),
			filepath.Join(base, "..", "..", "@earendil-works", "pi-ai", "dist", "providers", "data"),
		}
		for _, c := range candidates {
			clean := filepath.Clean(c)
			if seen[clean] {
				continue
			}
			seen[clean] = true
			if st, err := os.Stat(clean); err == nil && st.IsDir() {
				return clean
			}
		}
	}
	return ""
}

func locatePiBundleIndexJS(src PiSource) string {
	seen := make(map[string]bool)
	for _, base := range resolvePiPackageCandidates(src) {
		candidates := []string{
			filepath.Join(base, "index.js"),
			filepath.Join(base, "bundle", "index.js"),
			filepath.Join(base, "dist", "bundle", "index.js"),
		}
		for _, c := range candidates {
			clean := filepath.Clean(c)
			if seen[clean] {
				continue
			}
			seen[clean] = true
			if st, err := os.Stat(clean); err == nil && !st.IsDir() {
				return clean
			}
		}
	}
	return ""
}

func readProvidersDataDir(dir string) map[string][]NativeModelDef {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make(map[string][]NativeModelDef)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		provID := strings.TrimSuffix(e.Name(), ".json")
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		// Format: map[apiName]map["chat:<id>"]NativeModelDef
		var byAPI map[string]map[string]NativeModelDef
		if err := json.Unmarshal(raw, &byAPI); err != nil {
			continue
		}
		seenID := make(map[string]bool)
		var models []NativeModelDef
		for apiName, mMap := range byAPI {
			for key, def := range mMap {
				if def.Type != "" && def.Type != "chat" {
					continue
				}
				if strings.HasPrefix(key, "image:") || strings.HasPrefix(key, "classifier:") {
					continue
				}
				id := strings.TrimSpace(def.ID)
				if id == "" || seenID[id] {
					continue
				}
				seenID[id] = true
				if def.API == "" {
					def.API = apiName
				}
				if def.Provider == "" {
					def.Provider = provID
				}
				models = append(models, def)
			}
		}
		if len(models) > 0 {
			sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
			out[provID] = models
		}
	}
	return out
}

func loadCatalogViaBundleIndex(src PiSource, indexPath string) map[string][]NativeModelDef {
	nodeBin := ""
	if src.Kind == "bundled" && strings.TrimSpace(src.Bin) != "" {
		nodeBin = src.Bin
	} else if base := strings.ToLower(filepath.Base(src.Bin)); base == "node" || base == "node.exe" {
		nodeBin = src.Bin
	} else if found, err := exec.LookPath("node"); err == nil {
		nodeBin = found
	}
	if nodeBin == "" {
		return nil
	}
	tmpAgentDir, err := os.MkdirTemp("", "pi-tavern-native-cat-*")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(tmpAgentDir)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	script := `import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.env.PI_TAVERN_BUNDLE_INDEX).href);
const rt = await mod.ModelRuntime.create({ refreshOnCreate: false });
const all = rt.getModels();
process.stdout.write(JSON.stringify(all));
`
	cmd := exec.CommandContext(ctx, nodeBin, "--input-type=module", "-e", script)
	hideConsoleWindow(cmd)
	env := filteredChildEnv(tmpAgentDir)
	env = append(env, "PI_TAVERN_BUNDLE_INDEX="+indexPath)
	cmd.Env = env

	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return nil
	}
	var all []NativeModelDef
	if err := json.Unmarshal(stdout.Bytes(), &all); err != nil {
		return nil
	}
	out := make(map[string][]NativeModelDef)
	seen := make(map[string]map[string]bool)
	for _, m := range all {
		if m.Type != "" && m.Type != "chat" {
			continue
		}
		prov := strings.TrimSpace(m.Provider)
		id := strings.TrimSpace(m.ID)
		if prov == "" || id == "" {
			continue
		}
		if seen[prov] == nil {
			seen[prov] = make(map[string]bool)
		}
		if seen[prov][id] {
			continue
		}
		seen[prov][id] = true
		out[prov] = append(out[prov], m)
	}
	for prov := range out {
		sort.Slice(out[prov], func(i, j int) bool { return out[prov][i].ID < out[prov][j].ID })
	}
	return out
}

func filteredChildEnv(agentDir string) []string {
	var env []string
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		if strings.HasPrefix(upper, "PI_CODING_AGENT_DIR=") ||
			strings.HasPrefix(upper, "DEEPSEEK_API_KEY=") ||
			strings.HasPrefix(upper, "OPENAI_API_KEY=") ||
			strings.HasPrefix(upper, "ANTHROPIC_API_KEY=") ||
			strings.HasPrefix(upper, "GEMINI_API_KEY=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "PI_CODING_AGENT_DIR="+agentDir)
}
