package card

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/pi-tavern/pi-tavern/internal/workspace"
)

// HookSource identifies where a declarative hooks.json document originated so
// the validator can enforce stricter capabilities on untrusted presets.
type HookSource string

const (
	HookSourceWorkspace HookSource = "workspace"
	HookSourcePreset    HookSource = "preset"
)

// Lifecycle points supported by declarative hooks.
const (
	HookLifecycleBeforePromptAssemble = "before_prompt_assemble"
	HookLifecycleAfterWorldInfo       = "after_worldinfo"
	HookLifecycleBeforeSend           = "before_send"
	HookLifecycleAfterResponse        = "after_response"
)

// Typed tail injection slots. Mutating system/msgs[0]/history is strictly forbidden.
const (
	HookSlotTailRequired = "tail_required"
	HookSlotTailOptional = "tail_optional"
)

// Hard host ceilings for declarative hooks. Untrusted cards and presets cannot
// raise any limit above these constants.
const (
	HooksSchemaVersion      = 1
	MaxHooksJSONBytes       = 256 * 1024 // 256 KiB
	DefaultMaxReadLines     = workspace.MaxReadLinesCeiling
	HardMaxReadLines        = workspace.MaxReadLinesCeiling
	DefaultMaxReadBytes     = workspace.MaxReadBytesCeiling
	HardMaxReadBytes        = workspace.MaxReadBytesCeiling
	HardMaxTotalInjectBytes = 65536
	HardMaxRules            = 32
	HardMaxInjectFiles      = 16
	HardMaxInjectTailLines  = 16
	HardMaxVarPredicates    = 16
	HardMaxRegexLen         = 256
	HardMaxTemplateBytes    = 8192
	HardMaxStopStrings      = 8
	HardMaxStopStringBytes  = 128
	HardMaxSamplingTokens   = 32768
	HardMaxTraceNoteBytes   = 512
)

// DefaultWorkspaceAllowExtensions mirrors the shared per-card workspace defaults.
var DefaultWorkspaceAllowExtensions = []string{".md", ".txt", ".json"}

// HostSafePlainTextExtensions is the immutable host ceiling of safe plain-text
// file extensions, shared with internal/workspace.
var HostSafePlainTextExtensions = func() map[string]bool {
	out := make(map[string]bool, len(workspace.SafeTextExtensions))
	for ext, ok := range workspace.SafeTextExtensions {
		out[ext] = ok
	}
	return out
}()

// BuiltinWorkspaceDenyPatterns are immutable deny globs that hooks.json can
// extend additively but never remove or bypass.
var BuiltinWorkspaceDenyPatterns = append([]string(nil), workspace.ImmutableDenyPatterns...)

// HooksConfig is the unified, strictly validated declarative hooks.json schema.
type HooksConfig struct {
	Version      int                   `json:"version"`
	Workspace    *WorkspacePolicy      `json:"workspace,omitempty"`
	SessionStart *SessionStartHooks    `json:"sessionStart,omitempty"`
	Rules        []DeclarativeHookRule `json:"rules,omitempty"`
}

// WorkspacePolicy configures read-only guardrails for card workspace files.
type WorkspacePolicy struct {
	AllowExtensions []string `json:"allowExtensions,omitempty"`
	DenyPatterns    []string `json:"denyPatterns,omitempty"`
	MaxReadLines    *int     `json:"maxReadLines,omitempty"`
	MaxReadBytes    *int     `json:"maxReadBytes,omitempty"`
}

// EffectiveWorkspacePolicy is the host-resolved policy with defaults applied,
// built-in deny patterns merged additively, and host ceilings enforced.
type EffectiveWorkspacePolicy struct {
	AllowExtensions []string
	DenyPatterns    []string
	MaxReadLines    int
	MaxReadBytes    int
}

// SessionStartHooks defines static, deterministic workspace onboarding files.
type SessionStartHooks struct {
	InjectFiles     []string       `json:"injectFiles,omitempty"`
	InjectTailLines []TailLineSpec `json:"injectTailLines,omitempty"`
}

// TailLineSpec injects the trailing N lines of an allowlisted workspace file.
type TailLineSpec struct {
	Path  string `json:"path"`
	Lines int    `json:"lines"`
}

// DeclarativeHookRule defines one pure-Go conditional hook rule.
type DeclarativeHookRule struct {
	ID            string                   `json:"id,omitempty"`
	Name          string                   `json:"name,omitempty"`
	Enabled       *bool                    `json:"enabled,omitempty"`
	Lifecycle     string                   `json:"lifecycle,omitempty"`
	When          *HookCondition           `json:"when,omitempty"`
	Inject        *HookInjectAction        `json:"inject,omitempty"`
	Sampling      *HookSamplingOverride    `json:"sampling,omitempty"`
	AfterResponse *HookAfterResponseAction `json:"afterResponse,omitempty"`
}

// IsEnabled returns true when the rule is enabled (defaults to true if omitted).
func (r DeclarativeHookRule) IsEnabled() bool {
	return r.Enabled == nil || *r.Enabled
}

// EffectiveLifecycle returns the normalized lifecycle point (default: before_send).
func (r DeclarativeHookRule) EffectiveLifecycle() string {
	lc := strings.TrimSpace(r.Lifecycle)
	if lc == "" {
		return HookLifecycleBeforeSend
	}
	return lc
}

// EffectiveID returns a deterministic identifier for trace/cooldown accounting.
func (r DeclarativeHookRule) EffectiveID(idx int) string {
	if id := strings.TrimSpace(r.ID); id != "" {
		return id
	}
	if name := strings.TrimSpace(r.Name); name != "" {
		return name
	}
	return fmt.Sprintf("rule_%d", idx+1)
}

// HookCondition defines pure-Go read-only matchers evaluated against session state.
type HookCondition struct {
	MinTurn             *int               `json:"minTurn,omitempty"`
	MaxTurn             *int               `json:"maxTurn,omitempty"`
	TurnMod             *int               `json:"turnMod,omitempty"`
	Runtime             string             `json:"runtime,omitempty"` // "" | "direct" | "pi_rpc"
	Vars                []HookVarPredicate `json:"vars,omitempty"`
	UserMessageRegex    string             `json:"userMessageRegex,omitempty"`
	UserMessageContains string             `json:"userMessageContains,omitempty"`
	Once                bool               `json:"once,omitempty"`
	CooldownTurns       int                `json:"cooldownTurns,omitempty"`
}

// HookVarPredicate compares a read-only session variable against an expected value.
type HookVarPredicate struct {
	Key   string `json:"key"`
	Op    string `json:"op"` // eq, neq, gt, gte, lt, lte, contains, exists, not_exists
	Value any    `json:"value,omitempty"`
}

// HookInjectAction injects text into one of the typed dynamic tail slots.
type HookInjectAction struct {
	Slot      string `json:"slot"` // tail_required | tail_optional
	Content   string `json:"content,omitempty"`
	File      string `json:"file,omitempty"`
	TailLines int    `json:"tailLines,omitempty"`
}

// HookSamplingOverride applies bounded sampling overrides consistently across runtimes.
type HookSamplingOverride struct {
	MaxTokens *int     `json:"maxTokens,omitempty"`
	Stop      []string `json:"stop,omitempty"`
}

// HookAfterResponseAction records a read-only diagnostic trace after model output.
type HookAfterResponseAction struct {
	TraceNote string `json:"traceNote,omitempty"`
}

// HasActiveRules reports whether the config contains at least one enabled rule
// or sessionStart injection.
func (c *HooksConfig) HasActiveRules() bool {
	if c == nil {
		return false
	}
	if c.SessionStart != nil && (len(c.SessionStart.InjectFiles) > 0 || len(c.SessionStart.InjectTailLines) > 0) {
		return true
	}
	for _, r := range c.Rules {
		if r.IsEnabled() {
			return true
		}
	}
	return false
}

// EffectiveWorkspacePolicy returns the resolved workspace policy with defaults,
// additive immutable deny patterns, and host hard ceilings applied from the
// shared per-card workspace policy.
func (c *HooksConfig) EffectiveWorkspacePolicy() EffectiveWorkspacePolicy {
	base := workspace.DefaultPolicy()
	exts := make([]string, 0, len(base.AllowExtensions))
	for ext := range base.AllowExtensions {
		exts = append(exts, ext)
	}
	sort.Strings(exts)
	p := EffectiveWorkspacePolicy{
		AllowExtensions: exts,
		DenyPatterns:    append([]string(nil), base.DenyPatterns...),
		MaxReadLines:    min(base.MaxReadLines, workspace.MaxReadLinesCeiling),
		MaxReadBytes:    min(base.MaxReadBytes, workspace.MaxReadBytesCeiling),
	}
	if c == nil || c.Workspace == nil {
		return p
	}
	ws := c.Workspace
	if len(ws.AllowExtensions) > 0 {
		exts := make([]string, 0, len(ws.AllowExtensions))
		for _, ext := range ws.AllowExtensions {
			norm := strings.ToLower(strings.TrimSpace(ext))
			if norm == "" || !workspace.SafeTextExtensions[norm] {
				continue
			}
			if !slices.Contains(exts, norm) {
				exts = append(exts, norm)
			}
		}
		if len(exts) > 0 {
			sort.Strings(exts)
			p.AllowExtensions = exts
		}
	}
	for _, pat := range ws.DenyPatterns {
		norm := normalizeGlobPattern(pat)
		if norm != "" && !slices.Contains(p.DenyPatterns, norm) {
			p.DenyPatterns = append(p.DenyPatterns, norm)
		}
	}
	if ws.MaxReadLines != nil && *ws.MaxReadLines > 0 {
		p.MaxReadLines = min(*ws.MaxReadLines, workspace.MaxReadLinesCeiling)
	}
	if ws.MaxReadBytes != nil && *ws.MaxReadBytes > 0 {
		p.MaxReadBytes = min(*ws.MaxReadBytes, workspace.MaxReadBytesCeiling)
	}
	return p
}

func (p EffectiveWorkspacePolicy) toWorkspacePolicy() workspace.Policy {
	exts := make(map[string]bool, len(p.AllowExtensions))
	for _, ext := range p.AllowExtensions {
		if norm := strings.ToLower(strings.TrimSpace(ext)); norm != "" {
			exts[norm] = true
		}
	}
	return workspace.Policy{
		AllowExtensions: exts,
		DenyPatterns:    append([]string(nil), p.DenyPatterns...),
		MaxReadLines:    min(p.MaxReadLines, workspace.MaxReadLinesCeiling),
		MaxReadBytes:    min(p.MaxReadBytes, workspace.MaxReadBytesCeiling),
	}
}

// ParseHooksJSON strictly decodes and validates a declarative hooks.json payload.
// Unknown fields, unsafe capabilities, path traversal, disallowed extensions,
// or values exceeding host ceilings are rejected fail-closed.
func ParseHooksJSON(raw []byte, source HookSource) (*HooksConfig, error) {
	if len(raw) == 0 {
		return nil, errors.New("hooks.json is empty")
	}
	if len(raw) > MaxHooksJSONBytes {
		return nil, fmt.Errorf("hooks.json exceeds maximum size of %d bytes", MaxHooksJSONBytes)
	}
	var cfg HooksConfig
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("hooks.json schema validation failed: %w", err)
	}
	// Reject trailing tokens after the root JSON object.
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("hooks.json contains trailing data after root object")
	}
	if err := validateHooksConfig(&cfg, source); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// LoadHooksManifest loads and strictly validates a hooks.json manifest confined
// within rootDir using the shared internal/workspace confinement rules.
// Returns (nil, nil) if the manifest file does not exist.
func LoadHooksManifest(rootDir, relPath string, source HookSource) (*HooksConfig, error) {
	if strings.TrimSpace(rootDir) == "" || strings.TrimSpace(relPath) == "" {
		return nil, nil
	}
	if err := validateRelativePathSyntax(relPath); err != nil {
		return nil, fmt.Errorf("hooks manifest path invalid: %w", err)
	}
	resolved, err := workspace.ResolveConfinedPath(rootDir, relPath, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if strings.Contains(err.Error(), "resolves outside") {
			return nil, errors.New("hooks manifest symlink resolves outside root directory")
		}
		return nil, fmt.Errorf("hooks manifest path invalid: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("hooks manifest unreadable: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("hooks manifest must be a regular file")
	}
	if info.Size() > MaxHooksJSONBytes {
		return nil, fmt.Errorf("hooks manifest exceeds %d bytes", MaxHooksJSONBytes)
	}
	f, err := os.Open(resolved)
	if err != nil {
		return nil, fmt.Errorf("hooks manifest read failed: %w", err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, MaxHooksJSONBytes+1))
	if err != nil {
		return nil, fmt.Errorf("hooks manifest read failed: %w", err)
	}
	if len(raw) > MaxHooksJSONBytes {
		return nil, fmt.Errorf("hooks manifest exceeds %d bytes", MaxHooksJSONBytes)
	}
	return ParseHooksJSON(raw, source)
}

func validateHooksConfig(cfg *HooksConfig, source HookSource) error {
	if cfg.Version != HooksSchemaVersion {
		return fmt.Errorf("hooks.json version must be %d, got %d", HooksSchemaVersion, cfg.Version)
	}
	if source == HookSourcePreset {
		if cfg.Workspace != nil {
			return errors.New("preset hooks.json cannot configure workspace filesystem policy")
		}
		if cfg.SessionStart != nil {
			return errors.New("preset hooks.json cannot use sessionStart filesystem injection")
		}
	}
	if cfg.Workspace != nil {
		if err := validateWorkspacePolicy(cfg.Workspace); err != nil {
			return err
		}
	}
	effPolicy := cfg.EffectiveWorkspacePolicy()
	if cfg.SessionStart != nil {
		if len(cfg.SessionStart.InjectFiles) > HardMaxInjectFiles {
			return fmt.Errorf("sessionStart.injectFiles exceeds cap of %d", HardMaxInjectFiles)
		}
		for i, p := range cfg.SessionStart.InjectFiles {
			if err := validateWorkspaceRelPath(p, effPolicy); err != nil {
				return fmt.Errorf("sessionStart.injectFiles[%d]: %w", i, err)
			}
		}
		if len(cfg.SessionStart.InjectTailLines) > HardMaxInjectTailLines {
			return fmt.Errorf("sessionStart.injectTailLines exceeds cap of %d", HardMaxInjectTailLines)
		}
		for i, spec := range cfg.SessionStart.InjectTailLines {
			if err := validateWorkspaceRelPath(spec.Path, effPolicy); err != nil {
				return fmt.Errorf("sessionStart.injectTailLines[%d].path: %w", i, err)
			}
			if spec.Lines <= 0 || spec.Lines > effPolicy.MaxReadLines {
				return fmt.Errorf("sessionStart.injectTailLines[%d].lines must be between 1 and %d", i, effPolicy.MaxReadLines)
			}
		}
	}
	if len(cfg.Rules) > HardMaxRules {
		return fmt.Errorf("rules exceeds cap of %d", HardMaxRules)
	}
	for i, r := range cfg.Rules {
		if err := validateRule(r, i, source, effPolicy); err != nil {
			return err
		}
	}
	return nil
}

func validateWorkspacePolicy(ws *WorkspacePolicy) error {
	if len(ws.AllowExtensions) > 16 {
		return errors.New("workspace.allowExtensions exceeds maximum of 16 entries")
	}
	for i, ext := range ws.AllowExtensions {
		norm := strings.ToLower(strings.TrimSpace(ext))
		if !strings.HasPrefix(norm, ".") || !HostSafePlainTextExtensions[norm] {
			return fmt.Errorf("workspace.allowExtensions[%d] %q is not an allowed safe plain-text extension", i, ext)
		}
	}
	if len(ws.DenyPatterns) > 32 {
		return errors.New("workspace.denyPatterns exceeds maximum of 32 entries")
	}
	for i, pat := range ws.DenyPatterns {
		norm := normalizeGlobPattern(pat)
		if norm == "" {
			return fmt.Errorf("workspace.denyPatterns[%d] cannot be empty", i)
		}
		if len(norm) > 128 {
			return fmt.Errorf("workspace.denyPatterns[%d] exceeds 128 bytes", i)
		}
	}
	if ws.MaxReadLines != nil {
		if *ws.MaxReadLines <= 0 || *ws.MaxReadLines > HardMaxReadLines {
			return fmt.Errorf("workspace.maxReadLines must be between 1 and %d (got %d)", HardMaxReadLines, *ws.MaxReadLines)
		}
	}
	if ws.MaxReadBytes != nil {
		if *ws.MaxReadBytes <= 0 || *ws.MaxReadBytes > HardMaxReadBytes {
			return fmt.Errorf("workspace.maxReadBytes must be between 1 and %d (got %d)", HardMaxReadBytes, *ws.MaxReadBytes)
		}
	}
	return nil
}

func validateRule(r DeclarativeHookRule, idx int, source HookSource, policy EffectiveWorkspacePolicy) error {
	label := fmt.Sprintf("rules[%d]", idx)
	if id := strings.TrimSpace(r.ID); id != "" {
		label = fmt.Sprintf("rules[%d](%s)", idx, id)
	}
	lc := r.EffectiveLifecycle()
	switch lc {
	case HookLifecycleBeforePromptAssemble, HookLifecycleAfterWorldInfo, HookLifecycleBeforeSend, HookLifecycleAfterResponse:
	default:
		return fmt.Errorf("%s: unsupported lifecycle %q", label, r.Lifecycle)
	}
	if r.When != nil {
		if err := validateCondition(r.When, label); err != nil {
			return err
		}
	}
	if r.Inject == nil && r.Sampling == nil && r.AfterResponse == nil {
		return fmt.Errorf("%s: rule must specify at least one action (inject, sampling, or afterResponse)", label)
	}
	if lc == HookLifecycleAfterResponse {
		if r.Inject != nil || r.Sampling != nil {
			return fmt.Errorf("%s: after_response rules cannot perform inject or sampling overrides", label)
		}
	} else if r.AfterResponse != nil {
		return fmt.Errorf("%s: afterResponse action is only allowed on after_response lifecycle", label)
	}
	if r.Inject != nil {
		switch r.Inject.Slot {
		case HookSlotTailRequired, HookSlotTailOptional:
		default:
			return fmt.Errorf("%s: inject.slot must be %q or %q (prefix/system mutation is forbidden), got %q", label, HookSlotTailRequired, HookSlotTailOptional, r.Inject.Slot)
		}
		hasContent := strings.TrimSpace(r.Inject.Content) != ""
		hasFile := strings.TrimSpace(r.Inject.File) != ""
		if !hasContent && !hasFile {
			return fmt.Errorf("%s: inject must specify content or file", label)
		}
		if hasContent && hasFile {
			return fmt.Errorf("%s: inject cannot specify both content and file", label)
		}
		if hasContent && len(r.Inject.Content) > HardMaxTemplateBytes {
			return fmt.Errorf("%s: inject.content exceeds %d bytes", label, HardMaxTemplateBytes)
		}
		if hasFile {
			if source == HookSourcePreset {
				return fmt.Errorf("%s: preset hooks cannot read filesystem via inject.file", label)
			}
			if err := validateWorkspaceRelPath(r.Inject.File, policy); err != nil {
				return fmt.Errorf("%s: inject.file: %w", label, err)
			}
			if r.Inject.TailLines < 0 || r.Inject.TailLines > policy.MaxReadLines {
				return fmt.Errorf("%s: inject.tailLines must be between 0 and %d", label, policy.MaxReadLines)
			}
		} else if r.Inject.TailLines != 0 {
			return fmt.Errorf("%s: inject.tailLines requires inject.file", label)
		}
	}
	if r.Sampling != nil {
		if r.Sampling.MaxTokens != nil {
			if *r.Sampling.MaxTokens <= 0 || *r.Sampling.MaxTokens > HardMaxSamplingTokens {
				return fmt.Errorf("%s: sampling.maxTokens must be between 1 and %d", label, HardMaxSamplingTokens)
			}
		}
		if len(r.Sampling.Stop) > HardMaxStopStrings {
			return fmt.Errorf("%s: sampling.stop exceeds cap of %d", label, HardMaxStopStrings)
		}
		for si, s := range r.Sampling.Stop {
			if strings.TrimSpace(s) == "" {
				return fmt.Errorf("%s: sampling.stop[%d] cannot be empty", label, si)
			}
			if len(s) > HardMaxStopStringBytes {
				return fmt.Errorf("%s: sampling.stop[%d] exceeds %d bytes", label, si, HardMaxStopStringBytes)
			}
		}
	}
	if r.AfterResponse != nil {
		if len(r.AfterResponse.TraceNote) > HardMaxTraceNoteBytes {
			return fmt.Errorf("%s: afterResponse.traceNote exceeds %d bytes", label, HardMaxTraceNoteBytes)
		}
	}
	return nil
}

func validateCondition(c *HookCondition, label string) error {
	if c.MinTurn != nil && *c.MinTurn < 0 {
		return fmt.Errorf("%s: when.minTurn cannot be negative", label)
	}
	if c.MaxTurn != nil && *c.MaxTurn < 0 {
		return fmt.Errorf("%s: when.maxTurn cannot be negative", label)
	}
	if c.MinTurn != nil && c.MaxTurn != nil && *c.MinTurn > *c.MaxTurn {
		return fmt.Errorf("%s: when.minTurn (%d) > when.maxTurn (%d)", label, *c.MinTurn, *c.MaxTurn)
	}
	if c.TurnMod != nil && *c.TurnMod <= 0 {
		return fmt.Errorf("%s: when.turnMod must be positive", label)
	}
	if c.CooldownTurns < 0 {
		return fmt.Errorf("%s: when.cooldownTurns cannot be negative", label)
	}
	switch strings.TrimSpace(c.Runtime) {
	case "", "direct", "pi_rpc":
	default:
		return fmt.Errorf("%s: when.runtime must be \"direct\" or \"pi_rpc\", got %q", label, c.Runtime)
	}
	if len(c.Vars) > HardMaxVarPredicates {
		return fmt.Errorf("%s: when.vars exceeds cap of %d", label, HardMaxVarPredicates)
	}
	for i, vp := range c.Vars {
		if strings.TrimSpace(vp.Key) == "" {
			return fmt.Errorf("%s: when.vars[%d].key cannot be empty", label, i)
		}
		switch vp.Op {
		case "eq", "neq", "gt", "gte", "lt", "lte", "contains", "exists", "not_exists":
		default:
			return fmt.Errorf("%s: when.vars[%d].op %q is unsupported", label, i, vp.Op)
		}
	}
	if c.UserMessageRegex != "" {
		if len(c.UserMessageRegex) > HardMaxRegexLen {
			return fmt.Errorf("%s: when.userMessageRegex exceeds %d bytes", label, HardMaxRegexLen)
		}
		if _, err := regexp.Compile(c.UserMessageRegex); err != nil {
			return fmt.Errorf("%s: when.userMessageRegex invalid RE2 pattern: %w", label, err)
		}
	}
	if len(c.UserMessageContains) > HardMaxRegexLen {
		return fmt.Errorf("%s: when.userMessageContains exceeds %d bytes", label, HardMaxRegexLen)
	}
	return nil
}

func validateRelativePathSyntax(rel string) error {
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" {
		return errors.New("path is empty")
	}
	if strings.ContainsRune(trimmed, 0) {
		return errors.New("path contains NUL byte")
	}
	if strings.Contains(trimmed, "\\") {
		return errors.New("path must use forward slashes")
	}
	if strings.HasPrefix(trimmed, "/") || filepath.IsAbs(trimmed) {
		return errors.New("path must be relative to workspace")
	}
	// Reject Windows drive letter prefixes even on Linux hosts.
	if len(trimmed) >= 2 && trimmed[1] == ':' {
		return errors.New("path must not contain drive prefix")
	}
	clean := path.Clean(trimmed)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return errors.New("path traversal is forbidden")
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return errors.New("path traversal is forbidden")
		}
	}
	return nil
}

func validateWorkspaceRelPath(rel string, policy EffectiveWorkspacePolicy) error {
	if err := validateRelativePathSyntax(rel); err != nil {
		return err
	}
	norm := path.Clean(strings.TrimSpace(rel))
	wp := policy.toWorkspacePolicy()
	if wp.IsDenied(norm) {
		return fmt.Errorf("path %q is blocked by workspace denyPatterns", norm)
	}
	if !wp.IsExtensionAllowed(norm) {
		return fmt.Errorf("path %q extension %q is not in allowExtensions %v", norm, path.Ext(norm), policy.AllowExtensions)
	}
	return nil
}

func effectiveReadLimits(policy EffectiveWorkspacePolicy) (maxLines, maxBytes int) {
	maxLines = policy.MaxReadLines
	if maxLines <= 0 || maxLines > workspace.MaxReadLinesCeiling {
		maxLines = workspace.MaxReadLinesCeiling
	}
	maxBytes = policy.MaxReadBytes
	if maxBytes <= 0 || maxBytes > workspace.MaxReadBytesCeiling {
		maxBytes = workspace.MaxReadBytesCeiling
	}
	return maxLines, maxBytes
}

// ResolveWorkspaceFile resolves relPath strictly inside workspaceRoot using
// the shared internal/workspace confinement rules plus the workspace policy.
func ResolveWorkspaceFile(workspaceRoot, relPath string, policy EffectiveWorkspacePolicy) (string, error) {
	if err := validateWorkspaceRelPath(relPath, policy); err != nil {
		return "", err
	}
	norm := path.Clean(strings.TrimSpace(relPath))
	resolved, err := workspace.ResolveConfinedPath(workspaceRoot, norm, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("workspace file %q not accessible: %w", norm, err)
		}
		if strings.Contains(err.Error(), "resolves outside") {
			return "", fmt.Errorf("workspace file %q symlink resolves outside workspace", norm)
		}
		return "", fmt.Errorf("workspace file %q: %w", norm, err)
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return "", fmt.Errorf("workspace root invalid: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", fmt.Errorf("workspace root symlink check failed")
	}
	realTarget, err := filepath.EvalSymlinks(resolved)
	if err != nil {
		return "", fmt.Errorf("workspace file %q symlink check failed", norm)
	}
	relReal, err := filepath.Rel(realRoot, realTarget)
	if err != nil || relReal == ".." || strings.HasPrefix(relReal, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("workspace file %q symlink resolves outside workspace", norm)
	}
	resolvedSlash := filepath.ToSlash(relReal)
	wp := policy.toWorkspacePolicy()
	if wp.IsDenied(resolvedSlash) {
		return "", fmt.Errorf("workspace file %q resolves to denied path", norm)
	}
	if !wp.IsExtensionAllowed(resolvedSlash) {
		return "", fmt.Errorf("workspace file %q resolves to disallowed extension %q", norm, path.Ext(resolvedSlash))
	}
	return realTarget, nil
}

// ReadWorkspaceFile reads a confined workspace file within policy.MaxReadLines
// and policy.MaxReadBytes. Returns content, whether truncated, and any error.
func ReadWorkspaceFile(workspaceRoot, relPath string, policy EffectiveWorkspacePolicy) (string, bool, error) {
	realPath, err := ResolveWorkspaceFile(workspaceRoot, relPath, policy)
	if err != nil {
		return "", false, err
	}
	f, err := os.Open(realPath)
	if err != nil {
		return "", false, err
	}
	defer f.Close()

	maxLines, maxBytes := effectiveReadLimits(policy)
	raw, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+utf8.UTFMax))
	if err != nil {
		return "", false, err
	}
	truncated := false
	if len(raw) > maxBytes {
		truncated = true
	}
	text := truncateUTF8Prefix(string(raw), maxBytes)
	if strings.ContainsRune(text, 0) || !utf8.ValidString(text) {
		return "", false, errors.New("binary or non-UTF-8 workspace file is not allowed")
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(text, "\n")
	if len(lines) > maxLines {
		lines = lines[:maxLines]
		truncated = true
	}
	return strings.Join(lines, "\n"), truncated, nil
}

// ReadWorkspaceTailLines reads the trailing tailLines of a confined workspace
// file, bounded by policy.MaxReadLines and policy.MaxReadBytes.
func ReadWorkspaceTailLines(workspaceRoot, relPath string, tailLines int, policy EffectiveWorkspacePolicy) (string, bool, error) {
	realPath, err := ResolveWorkspaceFile(workspaceRoot, relPath, policy)
	if err != nil {
		return "", false, err
	}
	maxLines, maxBytes := effectiveReadLimits(policy)
	if tailLines <= 0 {
		return "", false, errors.New("tailLines must be positive")
	}
	if tailLines > maxLines {
		tailLines = maxLines
	}

	info, err := os.Stat(realPath)
	if err != nil {
		return "", false, err
	}
	f, err := os.Open(realPath)
	if err != nil {
		return "", false, err
	}
	defer f.Close()

	truncated := false
	var text string
	if info.Size() > int64(maxBytes) {
		truncated = true
		if _, err := f.Seek(-int64(maxBytes), io.SeekEnd); err != nil {
			return "", false, err
		}
		raw, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)))
		if err != nil {
			return "", false, err
		}
		text = trimUTF8LeadingPartial(string(raw))
	} else {
		raw, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+utf8.UTFMax))
		if err != nil {
			return "", false, err
		}
		if len(raw) > maxBytes {
			raw = raw[:maxBytes]
			truncated = true
		}
		text = trimUTF8LeadingPartial(string(raw))
	}
	if strings.ContainsRune(text, 0) || !utf8.ValidString(text) {
		return "", false, errors.New("binary or non-UTF-8 workspace file is not allowed")
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.TrimSuffix(text, "\n")
	lines := strings.Split(text, "\n")
	if len(lines) > tailLines {
		lines = lines[len(lines)-tailLines:]
	}
	out := strings.Join(lines, "\n")
	if len(out) > maxBytes {
		out = trimUTF8Tail(out, maxBytes)
		truncated = true
	}
	return out, truncated, nil
}

func truncateUTF8Prefix(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := 0
	for cut < len(s) {
		r, size := utf8.DecodeRuneInString(s[cut:])
		if r == utf8.RuneError && size == 1 {
			break
		}
		if cut+size > maxBytes {
			break
		}
		cut += size
	}
	return s[:cut]
}

func trimUTF8LeadingPartial(s string) string {
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && size == 1 {
			s = s[1:]
			continue
		}
		break
	}
	return s
}

func trimUTF8Tail(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	return trimUTF8LeadingPartial(s[len(s)-maxBytes:])
}

func normalizeGlobPattern(pat string) string {
	p := strings.TrimSpace(pat)
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "./")
	return p
}

// MatchesAnyDenyPattern returns true if slashPath matches any pattern in patterns.
func MatchesAnyDenyPattern(slashPath string, patterns []string) bool {
	normPath := strings.TrimPrefix(path.Clean(strings.ReplaceAll(slashPath, "\\", "/")), "./")
	for _, pat := range patterns {
		if matchGlob(normalizeGlobPattern(pat), normPath) {
			return true
		}
	}
	return false
}

// matchGlob matches a slash-separated path against a glob supporting *, ?, and **.
func matchGlob(pattern, target string) bool {
	if pattern == "" {
		return false
	}
	pSegs := strings.Split(strings.ToLower(pattern), "/")
	tSegs := strings.Split(strings.ToLower(target), "/")
	// Dynamic programming over (pi, ti) avoids exponential backtracking.
	dp := make([][]bool, len(pSegs)+1)
	for i := range dp {
		dp[i] = make([]bool, len(tSegs)+1)
	}
	dp[0][0] = true
	for pi := 1; pi <= len(pSegs); pi++ {
		if pSegs[pi-1] == "**" {
			dp[pi][0] = dp[pi-1][0]
		}
	}
	for pi := 1; pi <= len(pSegs); pi++ {
		for ti := 1; ti <= len(tSegs); ti++ {
			if pSegs[pi-1] == "**" {
				// ** matches 0 segments (dp[pi-1][ti]) or >=1 segments (dp[pi][ti-1])
				dp[pi][ti] = dp[pi-1][ti] || dp[pi][ti-1]
			} else if dp[pi-1][ti-1] {
				if ok, err := path.Match(pSegs[pi-1], tSegs[ti-1]); err == nil && ok {
					dp[pi][ti] = true
				}
			}
		}
	}
	return dp[len(pSegs)][len(tSegs)]
}
