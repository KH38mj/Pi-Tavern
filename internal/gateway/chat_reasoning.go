package gateway

import "strings"

// ChatReasoning holds provider-specific Chat Completions reasoning fields
// captured from a single assistant tool-call step so they can be round-tripped
// verbatim on the immediately following intra-turn continuation request.
//
// Invariants:
//   - Never append ReasoningContent or ReasoningText to visible assistant prose.
//   - Never persist to tavern history, traces, or logs.
//   - Never reuse across turns or leak to another model or protocol.
type ChatReasoning struct {
	Model            string
	ReasoningContent string
	ReasoningText    string
}

// IsEmpty reports whether both reasoning fields are absent/empty.
func (r *ChatReasoning) IsEmpty() bool {
	return r == nil || (r.ReasoningContent == "" && r.ReasoningText == "")
}

// ApplyToChatMessage attaches captured reasoning_content and/or reasoning_text
// fields verbatim onto an outbound Chat Completions assistant message map.
// Absent fields are never fabricated, and fields tagged with a different model
// are not emitted.
func (r *ChatReasoning) ApplyToChatMessage(item map[string]any, targetModel string) {
	if r == nil || item == nil {
		return
	}
	if r.Model != "" && targetModel != "" && r.Model != targetModel {
		return
	}
	if r.ReasoningContent != "" {
		item["reasoning_content"] = r.ReasoningContent
	}
	if r.ReasoningText != "" {
		item["reasoning_text"] = r.ReasoningText
	}
}

// ChatReasoningAccumulator collects streaming SSE deltas or non-streaming
// message fields for reasoning_content and reasoning_text separately and verbatim.
type ChatReasoningAccumulator struct {
	model            string
	reasoningContent strings.Builder
	reasoningText    strings.Builder
}

// NewChatReasoningAccumulator creates a per-step accumulator scoped to model.
func NewChatReasoningAccumulator(model string) *ChatReasoningAccumulator {
	return &ChatReasoningAccumulator{model: model}
}

// ObserveDelta records optional reasoning_content and reasoning_text chunks
// verbatim without trimming, normalizing, or mutating whitespace.
func (a *ChatReasoningAccumulator) ObserveDelta(reasoningContent, reasoningText *string) {
	if a == nil {
		return
	}
	if reasoningContent != nil && *reasoningContent != "" {
		a.reasoningContent.WriteString(*reasoningContent)
	}
	if reasoningText != nil && *reasoningText != "" {
		a.reasoningText.WriteString(*reasoningText)
	}
}

// Snapshot returns a ChatReasoning carrying only the fields that were actually
// observed, or nil if neither field was present.
func (a *ChatReasoningAccumulator) Snapshot() *ChatReasoning {
	if a == nil {
		return nil
	}
	rc := a.reasoningContent.String()
	rt := a.reasoningText.String()
	if rc == "" && rt == "" {
		return nil
	}
	return &ChatReasoning{
		Model:            a.model,
		ReasoningContent: rc,
		ReasoningText:    rt,
	}
}
