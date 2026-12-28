package gateway

import "testing"

func strPtr(s string) *string { return &s }

func TestChatReasoningAccumulatorStreamingAndNonStreaming(t *testing.T) {
	t.Run("streaming_reasoning_content_verbatim", func(t *testing.T) {
		acc := NewChatReasoningAccumulator("deepseek-reasoner")
		acc.ObserveDelta(strPtr("  step 1\n"), nil)
		acc.ObserveDelta(strPtr("step 2  "), nil)
		snap := acc.Snapshot()
		if snap == nil || snap.IsEmpty() {
			t.Fatal("expected non-empty snapshot")
		}
		if snap.ReasoningContent != "  step 1\nstep 2  " {
			t.Fatalf("reasoning_content mutated: got %q", snap.ReasoningContent)
		}
		if snap.ReasoningText != "" {
			t.Fatalf("unexpected reasoning_text: %q", snap.ReasoningText)
		}
		msg := map[string]any{"role": "assistant"}
		snap.ApplyToChatMessage(msg, "deepseek-reasoner")
		if msg["reasoning_content"] != "  step 1\nstep 2  " {
			t.Fatalf("applied reasoning_content mismatch: %#v", msg["reasoning_content"])
		}
		if _, exists := msg["reasoning_text"]; exists {
			t.Fatalf("must not fabricate reasoning_text: %#v", msg)
		}
	})

	t.Run("streaming_reasoning_text_verbatim", func(t *testing.T) {
		acc := NewChatReasoningAccumulator("kimi-k2")
		acc.ObserveDelta(nil, strPtr("\nalpha "))
		acc.ObserveDelta(nil, strPtr("beta\n"))
		snap := acc.Snapshot()
		if snap == nil {
			t.Fatal("expected non-empty snapshot")
		}
		msg := map[string]any{"role": "assistant"}
		snap.ApplyToChatMessage(msg, "kimi-k2")
		if msg["reasoning_text"] != "\nalpha beta\n" {
			t.Fatalf("applied reasoning_text mismatch: %#v", msg["reasoning_text"])
		}
		if _, exists := msg["reasoning_content"]; exists {
			t.Fatalf("must not fabricate reasoning_content: %#v", msg)
		}
	})

	t.Run("both_fields_kept_separate", func(t *testing.T) {
		acc := NewChatReasoningAccumulator("dual-model")
		acc.ObserveDelta(strPtr("RC_PART"), strPtr("RT_PART"))
		snap := acc.Snapshot()
		msg := map[string]any{"role": "assistant"}
		snap.ApplyToChatMessage(msg, "dual-model")
		if msg["reasoning_content"] != "RC_PART" || msg["reasoning_text"] != "RT_PART" {
			t.Fatalf("expected separate fields, got %#v", msg)
		}
	})

	t.Run("missing_or_empty_fields_no_fabrication", func(t *testing.T) {
		acc := NewChatReasoningAccumulator("plain-chat")
		acc.ObserveDelta(nil, nil)
		acc.ObserveDelta(strPtr(""), strPtr(""))
		if snap := acc.Snapshot(); snap != nil {
			t.Fatalf("expected nil snapshot when absent/empty, got %+v", snap)
		}
	})

	t.Run("model_isolation_blocks_cross_model_leak", func(t *testing.T) {
		acc := NewChatReasoningAccumulator("model-a")
		acc.ObserveDelta(strPtr("secret-a"), strPtr("secret-text-a"))
		snap := acc.Snapshot()
		msg := map[string]any{"role": "assistant"}
		snap.ApplyToChatMessage(msg, "model-b")
		if _, hasRC := msg["reasoning_content"]; hasRC {
			t.Fatalf("reasoning_content leaked to another model: %#v", msg)
		}
		if _, hasRT := msg["reasoning_text"]; hasRT {
			t.Fatalf("reasoning_text leaked to another model: %#v", msg)
		}
	})
}
