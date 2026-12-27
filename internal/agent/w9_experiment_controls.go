package agent

import (
	"context"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
)

// RecallExperimentGroup identifies the four W9 experiment arms.
type RecallExperimentGroup string

const (
	// RecallGroupA enables traditional keyword worldbook only and disables
	// flashback, long-term memory prefetch, title navigation, and retrieval tools.
	RecallGroupA RecallExperimentGroup = "A"
	// RecallGroupB preserves the full current default behavior.
	RecallGroupB RecallExperimentGroup = "B"
	// RecallGroupC disables optional auto-injection (optional keywords, flashback,
	// memory prefetch, deferred title listing) while keeping neutral navigation
	// and approved retrieval tools.
	RecallGroupC RecallExperimentGroup = "C"
	// RecallGroupD is identical to C except adding one visible short cue.
	RecallGroupD RecallExperimentGroup = "D"
)

// DefaultW9SyntheticShortCue is the fixed neutral synthetic phrase used by W9-3
// to validate the Group D hook before W9-4 wires scene-derived cue generation.
// It contains no answers, entity names, or secrets, and must never be counted
// as navigation completion.
const DefaultW9SyntheticShortCue = "当前场景可能与早先档案或旧约有关，必要时可按需查阅已授权资料。"

// RecallCueInput carries read-only visible turn context for W9-4 cue providers
// wired into RecallExperimentControls.ShortCueProvider.
type RecallCueInput struct {
	SessionID   string
	CardID      string
	LastUserMsg string
	StrictView  bool
	Present     []string
}

// RecallExperimentControls defines per-turn switches for W9-3/W9-4/W9-5 isolated
// experiments across Direct and bundled Pi RPC paths.
//
// The zero value is behaviorally equivalent to Group B (current default).
// Controls are always passed per-turn via context (never process-global state)
// and are completely disabled in normal (!w9eval) non-test binaries.
type RecallExperimentControls struct {
	Group string `json:"group,omitempty"`

	// 1. Disable optional keyword-triggered worldbook injection (constant lore,
	// character core, required rules, and view filtering remain intact).
	DisableOptionalKeywords bool `json:"disableOptionalKeywords,omitempty"`
	// 2. Disable historical cold-floor flashback injection.
	DisableFlashback bool `json:"disableFlashback,omitempty"`
	// 3. Disable automatic long-term memory prefetch into the dynamic tail.
	DisableMemoryPrefetch bool `json:"disableMemoryPrefetch,omitempty"`
	// 4. Disable retrieval tool declaration and execution.
	DisableRetrievalTools bool `json:"disableRetrievalTools,omitempty"`
	// 5. Disable deferred title listing in <agent_tools_guide> (neutral navigation only).
	DisableTitleNavigation bool `json:"disableTitleNavigation,omitempty"`
	// 6. Optional visible short cue injected into the per-turn dynamic tail (Group D hook).
	ShortCue string `json:"shortCue,omitempty"`

	// W9-4 extension hooks (unexported from JSON so external HTTP headers cannot
	// inject arbitrary code; wired in-process by W9-4).
	UseTurnNavigation          bool                                                   `json:"-"`
	NeutralNavigationOverride  string                                                 `json:"-"`
	NeutralToolDescriptionFunc func(name string, strict bool, fallback string) string `json:"-"`
	ShortCueProvider           func(ctx context.Context, in RecallCueInput) string    `json:"-"`
}

// W9HostToolReturnEvidence captures an independent host-side tool execution
// return value directly at the host execution return site (before continuation
// packet assembly / outForModel). Only active in test or `-tags w9eval` builds.
type W9HostToolReturnEvidence struct {
	TurnID   string
	Step     int
	CallID   string
	ToolName string
	Output   string
}

type (
	recallExperimentControlsKey struct{}
	w9HostToolObserverKey       struct{}
)

// WithW9HostToolObserver attaches a test/eval-only callback invoked directly at
// host tool execution return sites. Strict no-op in production (!w9eval) builds.
func WithW9HostToolObserver(ctx context.Context, fn func(W9HostToolReturnEvidence)) context.Context {
	if !w9EvalControlsAllowed() || fn == nil {
		return ctx
	}
	return context.WithValue(ctx, w9HostToolObserverKey{}, fn)
}

func observeW9HostToolReturn(ctx context.Context, ev W9HostToolReturnEvidence) {
	if !w9EvalControlsAllowed() || ctx == nil {
		return
	}
	fn, _ := ctx.Value(w9HostToolObserverKey{}).(func(W9HostToolReturnEvidence))
	if fn != nil {
		fn(ev)
	}
}

// ControlsForGroup returns the canonical per-turn RecallExperimentControls for
// groups A, B, C, and D. Unknown group names return (zero, false).
func ControlsForGroup(group RecallExperimentGroup) (RecallExperimentControls, bool) {
	switch RecallExperimentGroup(strings.ToUpper(strings.TrimSpace(string(group)))) {
	case RecallGroupA:
		return RecallExperimentControls{
			Group:                   string(RecallGroupA),
			DisableOptionalKeywords: false,
			DisableFlashback:        true,
			DisableMemoryPrefetch:   true,
			DisableRetrievalTools:   true,
			DisableTitleNavigation:  true,
		}, true
	case RecallGroupB:
		return RecallExperimentControls{
			Group: string(RecallGroupB),
		}, true
	case RecallGroupC:
		return RecallExperimentControls{
			Group:                   string(RecallGroupC),
			DisableOptionalKeywords: true,
			DisableFlashback:        true,
			DisableMemoryPrefetch:   true,
			DisableRetrievalTools:   false,
			DisableTitleNavigation:  true,
		}, true
	case RecallGroupD:
		return RecallExperimentControls{
			Group:                   string(RecallGroupD),
			DisableOptionalKeywords: true,
			DisableFlashback:        true,
			DisableMemoryPrefetch:   true,
			DisableRetrievalTools:   false,
			DisableTitleNavigation:  true,
			ShortCue:                DefaultW9SyntheticShortCue,
		}, true
	default:
		return RecallExperimentControls{}, false
	}
}

// WithRecallExperimentControls binds per-turn W9 experiment controls onto ctx.
// In normal (!w9eval) non-test binaries this is a strict no-op.
func WithRecallExperimentControls(ctx context.Context, ctrl RecallExperimentControls) context.Context {
	if !w9EvalControlsAllowed() {
		return ctx
	}
	copied := ctrl
	return context.WithValue(ctx, recallExperimentControlsKey{}, &copied)
}

func recallExperimentControlsFromContext(ctx context.Context) *RecallExperimentControls {
	if !w9EvalControlsAllowed() || ctx == nil {
		return nil
	}
	ctrl, _ := ctx.Value(recallExperimentControlsKey{}).(*RecallExperimentControls)
	if ctrl == nil {
		return nil
	}
	copied := *ctrl
	return &copied
}

func (c *RecallExperimentControls) disableOptionalKeywords() bool {
	return c != nil && c.DisableOptionalKeywords
}

func (c *RecallExperimentControls) disableFlashback() bool {
	return c != nil && c.DisableFlashback
}

func (c *RecallExperimentControls) disableMemoryPrefetch() bool {
	return c != nil && c.DisableMemoryPrefetch
}

func (c *RecallExperimentControls) disableRetrievalTools() bool {
	return c != nil && c.DisableRetrievalTools
}

func (c *RecallExperimentControls) disableTitleNavigation() bool {
	return c != nil && c.DisableTitleNavigation
}

func (c *RecallExperimentControls) resolveShortCue(ctx context.Context, in RecallCueInput) string {
	if c == nil {
		return ""
	}
	if c.ShortCueProvider != nil {
		return strings.TrimSpace(c.ShortCueProvider(ctx, in))
	}
	return strings.TrimSpace(c.ShortCue)
}

func filterConstantLoreEntries(entries []card.LoreEntrySummary) []card.LoreEntrySummary {
	if len(entries) == 0 {
		return nil
	}
	out := make([]card.LoreEntrySummary, 0, len(entries))
	for _, entry := range entries {
		if entry.Constant {
			out = append(out, entry)
		}
	}
	return out
}

func filterAllowedToolsForExperiment(allowed []string, ctrl *RecallExperimentControls) []string {
	if !ctrl.disableRetrievalTools() {
		return allowed
	}
	out := make([]string, 0, len(allowed))
	for _, name := range allowed {
		if toolcontract.IsRetrievalToolName(name) {
			continue
		}
		out = append(out, name)
	}
	return out
}

func filterOpenAIToolDefsForExperiment(defs []map[string]any, ctrl *RecallExperimentControls) []map[string]any {
	if !ctrl.disableRetrievalTools() {
		return defs
	}
	out := make([]map[string]any, 0, len(defs))
	for _, td := range defs {
		fn, _ := td["function"].(map[string]any)
		name, _ := fn["name"].(string)
		if toolcontract.IsRetrievalToolName(name) {
			continue
		}
		out = append(out, td)
	}
	return out
}
