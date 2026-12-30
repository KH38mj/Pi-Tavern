package meter

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
)

// Usage is the protocol-neutral token usage record. A nil field means the
// upstream did not report that counter; a pointer to 0 means it reported zero.
type Usage struct {
	Input    *int64 `json:"input"`
	Read     *int64 `json:"read"`
	Write    *int64 `json:"write"`
	Output   *int64 `json:"output"`
	Thinking *int64 `json:"thinking,omitempty"`
}

// Decode parses a single SSE data payload or a single JSON response body for
// the given protocol: "chat" (Chat Completions, including DeepSeek), "responses"
// (Responses completed/incomplete events or response objects), "gemini"
// (usageMetadata) or "pi" (a raw Pi assistant usage object). It rejects negative
// or non-integer counters and returns ok=false when no usage was reported.
func Decode(protocol string, data []byte) (Usage, bool) {
	payload, ok := extractPayload(data)
	if !ok {
		return Usage{}, false
	}
	obj, ok := decodeObject(payload)
	if !ok {
		return Usage{}, false
	}
	switch protocol {
	case "chat":
		return decodeChatUsage(obj)
	case "responses":
		return decodeResponsesUsage(obj)
	case "gemini":
		return decodeGeminiUsage(obj)
	case "pi":
		return decodePiUsage(obj)
	default:
		return Usage{}, false
	}
}

// Merge overlays every non-nil counter from next onto u. Unknown (nil) fields in
// next leave the current value untouched, and repeating the same next is
// idempotent.
func (u *Usage) Merge(next Usage) {
	if u == nil {
		return
	}
	u.Input = mergeCount(u.Input, next.Input)
	u.Read = mergeCount(u.Read, next.Read)
	u.Write = mergeCount(u.Write, next.Write)
	u.Output = mergeCount(u.Output, next.Output)
	u.Thinking = mergeCount(u.Thinking, next.Thinking)
}

func mergeCount(current, next *int64) *int64 {
	if next == nil {
		return current
	}
	v := *next
	return &v
}

func extractPayload(data []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.EqualFold(trimmed, []byte("[DONE]")) {
		return nil, false
	}
	if len(trimmed) >= len("data:") && bytes.EqualFold(trimmed[:len("data:")], []byte("data:")) {
		trimmed = bytes.TrimSpace(trimmed[len("data:"):])
	}
	if len(trimmed) == 0 || bytes.EqualFold(trimmed, []byte("[DONE]")) {
		return nil, false
	}
	return trimmed, true
}

type object map[string]json.RawMessage

func decodeObject(raw []byte) (object, bool) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, false
	}
	return object(m), true
}

func isNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// count reads a non-negative integer counter. Missing keys and JSON null are
// unknown (nil, true); fractions, exponents, strings and negative numbers are
// rejected (nil, false).
func (o object) count(key string) (*int64, bool) {
	raw, ok := o[key]
	if !ok {
		return nil, true
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, true
	}
	if len(trimmed) == 0 {
		return nil, false
	}
	if trimmed[0] != '-' && (trimmed[0] < '0' || trimmed[0] > '9') {
		return nil, false
	}
	for _, c := range trimmed {
		if c == '.' || c == 'e' || c == 'E' {
			return nil, false
		}
	}
	n, err := strconv.ParseInt(string(trimmed), 10, 64)
	if err != nil || n < 0 {
		return nil, false
	}
	return &n, true
}

func firstCount(values ...*int64) *int64 {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}

func hasAny(u Usage) bool {
	return u.Input != nil || u.Read != nil || u.Write != nil || u.Output != nil || u.Thinking != nil
}

func childObject(o object, key string) (object, bool) {
	raw, ok := o[key]
	if !ok || isNull(raw) {
		return nil, true
	}
	return decodeObject(raw)
}

func decodeChatUsage(obj object) (Usage, bool) {
	usageRaw, ok := obj["usage"]
	if !ok || isNull(usageRaw) {
		return Usage{}, false
	}
	usageObj, ok := decodeObject(usageRaw)
	if !ok {
		return Usage{}, false
	}
	details, ok := childObject(usageObj, "prompt_tokens_details")
	if !ok {
		return Usage{}, false
	}
	compDetails, ok := childObject(usageObj, "completion_tokens_details")
	if !ok {
		return Usage{}, false
	}

	var u Usage
	var valid bool
	if u.Input, valid = usageObj.count("prompt_tokens"); !valid {
		return Usage{}, false
	}
	if u.Output, valid = usageObj.count("completion_tokens"); !valid {
		return Usage{}, false
	}
	if u.Thinking, valid = compDetails.count("reasoning_tokens"); !valid {
		return Usage{}, false
	}
	// Read cache: OpenAI detailed counter, DeepSeek hit counter, legacy top-level.
	detailCached, valid := details.count("cached_tokens")
	if !valid {
		return Usage{}, false
	}
	deepseekHit, valid := usageObj.count("prompt_cache_hit_tokens")
	if !valid {
		return Usage{}, false
	}
	legacyCached, valid := usageObj.count("cached_tokens")
	if !valid {
		return Usage{}, false
	}
	u.Read = firstCount(detailCached, deepseekHit, legacyCached)

	detailWrite, valid := details.count("cache_write_tokens")
	if !valid {
		return Usage{}, false
	}
	u.Write = detailWrite

	if !hasAny(u) {
		return Usage{}, false
	}
	return u, true
}

func decodeResponsesUsage(obj object) (Usage, bool) {
	var usageRaw json.RawMessage
	if respRaw, ok := obj["response"]; ok && !isNull(respRaw) {
		respObj, ok := decodeObject(respRaw)
		if !ok {
			return Usage{}, false
		}
		if raw, exists := respObj["usage"]; exists && !isNull(raw) {
			usageRaw = raw
		}
	}
	if len(usageRaw) == 0 {
		if raw, ok := obj["usage"]; ok && !isNull(raw) {
			usageRaw = raw
		}
	}
	if len(usageRaw) == 0 {
		return Usage{}, false
	}
	usageObj, ok := decodeObject(usageRaw)
	if !ok {
		return Usage{}, false
	}
	details, ok := childObject(usageObj, "input_tokens_details")
	if !ok {
		return Usage{}, false
	}
	outDetails, ok := childObject(usageObj, "output_tokens_details")
	if !ok {
		return Usage{}, false
	}

	var u Usage
	var valid bool
	if u.Input, valid = usageObj.count("input_tokens"); !valid {
		return Usage{}, false
	}
	if u.Output, valid = usageObj.count("output_tokens"); !valid {
		return Usage{}, false
	}
	if u.Thinking, valid = outDetails.count("reasoning_tokens"); !valid {
		return Usage{}, false
	}
	if u.Read, valid = details.count("cached_tokens"); !valid {
		return Usage{}, false
	}
	if u.Write, valid = details.count("cache_write_tokens"); !valid {
		return Usage{}, false
	}
	if !hasAny(u) {
		return Usage{}, false
	}
	return u, true
}

func decodeGeminiUsage(obj object) (Usage, bool) {
	metaRaw, ok := obj["usageMetadata"]
	if !ok || isNull(metaRaw) {
		return Usage{}, false
	}
	meta, ok := decodeObject(metaRaw)
	if !ok {
		return Usage{}, false
	}
	var u Usage
	var valid bool
	if u.Input, valid = meta.count("promptTokenCount"); !valid {
		return Usage{}, false
	}
	if u.Read, valid = meta.count("cachedContentTokenCount"); !valid {
		return Usage{}, false
	}
	if u.Output, valid = meta.count("candidatesTokenCount"); !valid {
		return Usage{}, false
	}
	if u.Thinking, valid = meta.count("thoughtsTokenCount"); !valid {
		return Usage{}, false
	}
	if !hasAny(u) {
		return Usage{}, false
	}
	return u, true
}

func decodePiUsage(obj object) (Usage, bool) {
	input, valid := obj.count("input")
	if !valid {
		return Usage{}, false
	}
	read, valid := obj.count("cacheRead")
	if !valid {
		return Usage{}, false
	}
	write, valid := obj.count("cacheWrite")
	if !valid {
		return Usage{}, false
	}
	output, valid := obj.count("output")
	if !valid {
		return Usage{}, false
	}

	u := Usage{Read: read, Write: write, Output: output}
	if input != nil {
		total, ok := sumNonNegative(*input, read, write)
		if !ok {
			return Usage{}, false
		}
		u.Input = &total
	}
	if !hasAny(u) {
		return Usage{}, false
	}
	return u, true
}

func sumNonNegative(base int64, extras ...*int64) (int64, bool) {
	total := base
	for _, extra := range extras {
		if extra == nil {
			continue
		}
		if *extra > math.MaxInt64-total {
			return 0, false
		}
		total += *extra
	}
	return total, true
}
