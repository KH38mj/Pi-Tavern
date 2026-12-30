package meter

import (
	"encoding/json"
	"testing"
)

func ptr(v int64) *int64 { return &v }

type decodeCase struct {
	name     string
	protocol string
	data     string
	wantOK   bool
	input    *int64
	read     *int64
	write    *int64
	output   *int64
	thinking *int64
}

func runDecodeCases(t *testing.T, cases []decodeCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Decode(tc.protocol, []byte(tc.data))
			if ok != tc.wantOK {
				t.Fatalf("Decode(%q, %s) ok = %v, want %v (usage=%+v)", tc.protocol, tc.data, ok, tc.wantOK, got)
			}
			if !tc.wantOK {
				if got != (Usage{}) {
					t.Fatalf("rejected decode returned non-zero usage: %+v", got)
				}
				return
			}
			assertCount(t, "input", got.Input, tc.input)
			assertCount(t, "read", got.Read, tc.read)
			assertCount(t, "write", got.Write, tc.write)
			assertCount(t, "output", got.Output, tc.output)
			assertCount(t, "thinking", got.Thinking, tc.thinking)
		})
	}
}

func assertCount(t *testing.T, field string, got, want *int64) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Fatalf("%s = %s, want %s", field, formatCount(got), formatCount(want))
	}
	if got != nil && *got != *want {
		t.Fatalf("%s = %d, want %d", field, *got, *want)
	}
}

func formatCount(v *int64) string {
	if v == nil {
		return "nil"
	}
	b, _ := json.Marshal(*v)
	return string(b)
}

func TestDecodeChatCompletionsUsage(t *testing.T) {
	runDecodeCases(t, []decodeCase{
		{
			name:     "stream chunk with details cached tokens",
			protocol: "chat",
			data:     `{"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150,"prompt_tokens_details":{"cached_tokens":80}}}`,
			wantOK:   true,
			input:    ptr(120),
			read:     ptr(80),
			output:   ptr(30),
		},
		{
			name:     "sse data line prefix",
			protocol: "chat",
			data:     `data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2}}`,
			wantOK:   true,
			input:    ptr(10),
			output:   ptr(2),
		},
		{
			name:     "non stream response",
			protocol: "chat",
			data:     `{"id":"cmpl_1","choices":[{"message":{"content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":15,"completion_tokens":4}}`,
			wantOK:   true,
			input:    ptr(15),
			output:   ptr(4),
		},
		{
			name:     "deepseek prompt cache hit tokens",
			protocol: "chat",
			data:     `{"choices":[],"usage":{"prompt_tokens":200,"completion_tokens":50,"total_tokens":250,"prompt_cache_hit_tokens":128,"prompt_cache_miss_tokens":72}}`,
			wantOK:   true,
			input:    ptr(200),
			read:     ptr(128),
			output:   ptr(50),
		},
		{
			name:     "legacy top level cached tokens",
			protocol: "chat",
			data:     `{"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":5,"cached_tokens":6}}`,
			wantOK:   true,
			input:    ptr(20),
			read:     ptr(6),
			output:   ptr(5),
		},
		{
			name:     "details cached tokens prefer over deepseek hit",
			protocol: "chat",
			data:     `{"usage":{"prompt_tokens":30,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":11},"prompt_cache_hit_tokens":22}}`,
			wantOK:   true,
			input:    ptr(30),
			read:     ptr(11),
			output:   ptr(7),
		},
		{
			name:     "zero counters stay known",
			protocol: "chat",
			data:     `{"usage":{"prompt_tokens":0,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":0}}}`,
			wantOK:   true,
			input:    ptr(0),
			read:     ptr(0),
			output:   ptr(0),
		},
		{
			name:     "partial usage leaves unknown nil",
			protocol: "chat",
			data:     `{"usage":{"prompt_tokens":9}}`,
			wantOK:   true,
			input:    ptr(9),
		},
		{
			name:     "missing usage",
			protocol: "chat",
			data:     `{"choices":[{"delta":{"content":"hi"}}]}`,
			wantOK:   false,
		},
		{
			name:     "null usage",
			protocol: "chat",
			data:     `{"choices":[],"usage":null}`,
			wantOK:   false,
		},
		{
			name:     "empty usage object",
			protocol: "chat",
			data:     `{"usage":{"total_tokens":10}}`,
			wantOK:   false,
		},
		{
			name:     "done sentinel",
			protocol: "chat",
			data:     `[DONE]`,
			wantOK:   false,
		},
		{
			name:     "completion details reasoning tokens",
			protocol: "chat",
			data:     `{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":40,"completion_tokens_details":{"reasoning_tokens":25}}}`,
			wantOK:   true,
			input:    ptr(100),
			output:   ptr(40),
			thinking: ptr(25),
		},
		{
			name:     "completion details explicit zero reasoning tokens",
			protocol: "chat",
			data:     `{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":40,"completion_tokens_details":{"reasoning_tokens":0}}}`,
			wantOK:   true,
			input:    ptr(100),
			output:   ptr(40),
			thinking: ptr(0),
		},
		{
			name:     "done sentinel with prefix",
			protocol: "chat",
			data:     `data: [DONE]`,
			wantOK:   false,
		},
	})
}

func TestDecodeResponsesUsage(t *testing.T) {
	runDecodeCases(t, []decodeCase{
		{
			name:     "completed event",
			protocol: "responses",
			data:     `{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":100,"output_tokens":25,"total_tokens":125,"input_tokens_details":{"cached_tokens":60}}}}`,
			wantOK:   true,
			input:    ptr(100),
			read:     ptr(60),
			output:   ptr(25),
		},
		{
			name:     "incomplete event keeps billed usage",
			protocol: "responses",
			data:     `{"type":"response.incomplete","response":{"id":"resp_2","usage":{"input_tokens":40,"output_tokens":8,"input_tokens_details":{"cached_tokens":16}}}}`,
			wantOK:   true,
			input:    ptr(40),
			read:     ptr(16),
			output:   ptr(8),
		},
		{
			name:     "non stream response object",
			protocol: "responses",
			data:     `{"id":"resp_3","object":"response","usage":{"input_tokens":12,"output_tokens":3}}`,
			wantOK:   true,
			input:    ptr(12),
			output:   ptr(3),
		},
		{
			name:     "zero counters stay known",
			protocol: "responses",
			data:     `{"type":"response.completed","response":{"usage":{"input_tokens":0,"output_tokens":0,"input_tokens_details":{"cached_tokens":0}}}}`,
			wantOK:   true,
			input:    ptr(0),
			read:     ptr(0),
			output:   ptr(0),
		},
		{
			name:     "event without usage",
			protocol: "responses",
			data:     `{"type":"response.output_text.delta","delta":"hi"}`,
			wantOK:   false,
		},
		{
			name:     "output details reasoning tokens",
			protocol: "responses",
			data:     `{"type":"response.completed","response":{"id":"resp_4","usage":{"input_tokens":100,"output_tokens":50,"output_tokens_details":{"reasoning_tokens":30}}}}`,
			wantOK:   true,
			input:    ptr(100),
			output:   ptr(50),
			thinking: ptr(30),
		},
		{
			name:     "output details explicit zero reasoning tokens",
			protocol: "responses",
			data:     `{"type":"response.completed","response":{"id":"resp_5","usage":{"input_tokens":100,"output_tokens":50,"output_tokens_details":{"reasoning_tokens":0}}}}`,
			wantOK:   true,
			input:    ptr(100),
			output:   ptr(50),
			thinking: ptr(0),
		},
		{
			name:     "completed with null usage",
			protocol: "responses",
			data:     `{"type":"response.completed","response":{"usage":null}}`,
			wantOK:   false,
		},
	})
}

func TestDecodeGeminiUsage(t *testing.T) {
	runDecodeCases(t, []decodeCase{
		{
			name:     "stream usage metadata",
			protocol: "gemini",
			data:     `{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":77,"cachedContentTokenCount":33,"candidatesTokenCount":14,"totalTokenCount":91}}`,
			wantOK:   true,
			input:    ptr(77),
			read:     ptr(33),
			output:   ptr(14),
		},
		{
			name:     "non stream response",
			protocol: "gemini",
			data:     `{"candidates":[],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":3,"totalTokenCount":15}}`,
			wantOK:   true,
			input:    ptr(12),
			output:   ptr(3),
		},
		{
			name:     "zero counters stay known",
			protocol: "gemini",
			data:     `{"usageMetadata":{"promptTokenCount":0,"cachedContentTokenCount":0,"candidatesTokenCount":0}}`,
			wantOK:   true,
			input:    ptr(0),
			read:     ptr(0),
			output:   ptr(0),
		},
		{
			name:     "stream usage metadata with thoughts token count kept separate",
			protocol: "gemini",
			data:     `{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":77,"cachedContentTokenCount":33,"candidatesTokenCount":14,"thoughtsTokenCount":26,"totalTokenCount":117}}`,
			wantOK:   true,
			input:    ptr(77),
			read:     ptr(33),
			output:   ptr(14),
			thinking: ptr(26),
		},
		{
			name:     "stream usage metadata with explicit zero thoughts token count",
			protocol: "gemini",
			data:     `{"usageMetadata":{"promptTokenCount":77,"candidatesTokenCount":14,"thoughtsTokenCount":0}}`,
			wantOK:   true,
			input:    ptr(77),
			output:   ptr(14),
			thinking: ptr(0),
		},
		{
			name:     "thoughts token count only",
			protocol: "gemini",
			data:     `{"usageMetadata":{"promptTokenCount":20,"thoughtsTokenCount":9}}`,
			wantOK:   true,
			input:    ptr(20),
			thinking: ptr(9),
		},
		{
			name:     "missing usage metadata",
			protocol: "gemini",
			data:     `{"candidates":[{"content":{"parts":[{"text":"hi"}]}}]}`,
			wantOK:   false,
		},
		{
			name:     "null usage metadata",
			protocol: "gemini",
			data:     `{"usageMetadata":null}`,
			wantOK:   false,
		},
	})
}

func TestDecodePiUsage(t *testing.T) {
	runDecodeCases(t, []decodeCase{
		{
			name:     "raw assistant usage sums input caches",
			protocol: "pi",
			data:     `{"input":100,"output":25,"cacheRead":40,"cacheWrite":10,"totalTokens":175,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}}`,
			wantOK:   true,
			input:    ptr(150),
			read:     ptr(40),
			write:    ptr(10),
			output:   ptr(25),
		},
		{
			name:     "zero fields stay known",
			protocol: "pi",
			data:     `{"input":0,"output":0,"cacheRead":0,"cacheWrite":0}`,
			wantOK:   true,
			input:    ptr(0),
			read:     ptr(0),
			write:    ptr(0),
			output:   ptr(0),
		},
		{
			name:     "missing caches count as zero when input present",
			protocol: "pi",
			data:     `{"input":8,"output":2}`,
			wantOK:   true,
			input:    ptr(8),
			output:   ptr(2),
		},
		{
			name:     "input unknown stays nil",
			protocol: "pi",
			data:     `{"cacheRead":5,"output":2}`,
			wantOK:   true,
			read:     ptr(5),
			output:   ptr(2),
		},
		{
			name:     "empty usage object",
			protocol: "pi",
			data:     `{}`,
			wantOK:   false,
		},
	})
}

func TestDecodeRejectsInvalidCounters(t *testing.T) {
	cases := []struct {
		name     string
		protocol string
		data     string
	}{
		{"chat negative prompt", "chat", `{"usage":{"prompt_tokens":-1,"completion_tokens":2}}`},
		{"chat negative completion", "chat", `{"usage":{"prompt_tokens":1,"completion_tokens":-2}}`},
		{"chat fractional prompt", "chat", `{"usage":{"prompt_tokens":1.5,"completion_tokens":2}}`},
		{"chat exponent prompt", "chat", `{"usage":{"prompt_tokens":1e2,"completion_tokens":2}}`},
		{"chat string prompt", "chat", `{"usage":{"prompt_tokens":"10","completion_tokens":2}}`},
		{"chat bool prompt", "chat", `{"usage":{"prompt_tokens":true,"completion_tokens":2}}`},
		{"chat negative detail cached", "chat", `{"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":-3}}}`},
		{"chat fractional deepseek hit", "chat", `{"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_cache_hit_tokens":2.5}}`},
		{"chat non object details", "chat", `{"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":[]}}`},
		{"chat non object usage", "chat", `{"usage":5}`},
		{"chat overflow", "chat", `{"usage":{"prompt_tokens":9223372036854775808}}`},
		{"responses negative input", "responses", `{"response":{"usage":{"input_tokens":-5,"output_tokens":2}}}`},
		{"responses fractional output", "responses", `{"response":{"usage":{"input_tokens":5,"output_tokens":2.1}}}`},
		{"responses string cached", "responses", `{"response":{"usage":{"input_tokens":5,"output_tokens":2,"input_tokens_details":{"cached_tokens":"1"}}}}`},
		{"responses negative cached", "responses", `{"response":{"usage":{"input_tokens":5,"output_tokens":2,"input_tokens_details":{"cached_tokens":-1}}}}`},
		{"gemini negative prompt", "gemini", `{"usageMetadata":{"promptTokenCount":-1,"candidatesTokenCount":2}}`},
		{"gemini fractional candidates", "gemini", `{"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":2.5}}`},
		{"gemini negative cached", "gemini", `{"usageMetadata":{"promptTokenCount":1,"cachedContentTokenCount":-2}}`},
		{"chat negative detail reasoning", "chat", `{"usage":{"prompt_tokens":10,"completion_tokens":20,"completion_tokens_details":{"reasoning_tokens":-1}}}`},
		{"chat fractional detail reasoning", "chat", `{"usage":{"prompt_tokens":10,"completion_tokens":20,"completion_tokens_details":{"reasoning_tokens":1.5}}}`},
		{"responses negative detail reasoning", "responses", `{"response":{"usage":{"input_tokens":5,"output_tokens":20,"output_tokens_details":{"reasoning_tokens":-1}}}}`},
		{"responses fractional detail reasoning", "responses", `{"response":{"usage":{"input_tokens":5,"output_tokens":20,"output_tokens_details":{"reasoning_tokens":1.5}}}}`},
		{"gemini negative thoughts", "gemini", `{"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":2,"thoughtsTokenCount":-3}}`},
		{"gemini fractional thoughts", "gemini", `{"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":2,"thoughtsTokenCount":1.5}}`},
		{"pi negative input", "pi", `{"input":-1,"output":2,"cacheRead":0,"cacheWrite":0}`},
		{"pi fractional cache read", "pi", `{"input":1,"output":2,"cacheRead":0.5,"cacheWrite":0}`},
		{"pi string cache write", "pi", `{"input":1,"output":2,"cacheRead":0,"cacheWrite":"0"}`},
		{"pi negative output", "pi", `{"input":1,"output":-2}`},
		{"pi sum overflow", "pi", `{"input":9223372036854775807,"cacheRead":1,"output":0}`},
		{"unknown protocol", "anthropic", `{"usage":{"input_tokens":1,"output_tokens":2}}`},
		{"malformed json", "chat", `{"usage":`},
		{"non object json", "chat", `[1,2]`},
		{"empty payload", "chat", ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Decode(tc.protocol, []byte(tc.data))
			if ok {
				t.Fatalf("Decode(%q, %s) unexpectedly succeeded: %+v", tc.protocol, tc.data, got)
			}
			if got != (Usage{}) {
				t.Fatalf("rejected decode returned non-zero usage: %+v", got)
			}
		})
	}
}

func TestUsageJSONKeepsUnknownSeparateFromZero(t *testing.T) {
	unknown, err := json.Marshal(Usage{})
	if err != nil {
		t.Fatalf("marshal unknown: %v", err)
	}
	if string(unknown) != `{"input":null,"read":null,"write":null,"output":null}` {
		t.Fatalf("unknown usage JSON = %s", unknown)
	}

	zero := int64(0)
	known, err := json.Marshal(Usage{Input: &zero, Read: &zero, Write: &zero, Output: &zero})
	if err != nil {
		t.Fatalf("marshal zero: %v", err)
	}
	if string(known) != `{"input":0,"read":0,"write":0,"output":0}` {
		t.Fatalf("zero usage JSON = %s", known)
	}

	var roundTrip Usage
	if err := json.Unmarshal([]byte(`{"input":0,"read":null,"write":4,"output":0}`), &roundTrip); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if roundTrip.Input == nil || *roundTrip.Input != 0 {
		t.Fatalf("input = %s, want 0", formatCount(roundTrip.Input))
	}
	if roundTrip.Read != nil {
		t.Fatalf("read = %s, want nil", formatCount(roundTrip.Read))
	}
	if roundTrip.Write == nil || *roundTrip.Write != 4 {
		t.Fatalf("write = %s, want 4", formatCount(roundTrip.Write))
	}
	if roundTrip.Output == nil || *roundTrip.Output != 0 {
		t.Fatalf("output = %s, want 0", formatCount(roundTrip.Output))
	}
}

func TestUsageMergeLatestNonNullWinsAndIsIdempotent(t *testing.T) {
	u := Usage{Input: ptr(10), Output: ptr(5)}
	next := Usage{Input: ptr(20), Read: ptr(3)}
	u.Merge(next)
	assertCount(t, "input", u.Input, ptr(20))
	assertCount(t, "read", u.Read, ptr(3))
	assertCount(t, "write", u.Write, nil)
	assertCount(t, "output", u.Output, ptr(5))

	// Repeating the same event is idempotent.
	u.Merge(next)
	assertCount(t, "input", u.Input, ptr(20))
	assertCount(t, "read", u.Read, ptr(3))
	assertCount(t, "write", u.Write, nil)
	assertCount(t, "output", u.Output, ptr(5))

	// Later zero overrides earlier non-zero; unknown nil never erases.
	u.Merge(Usage{Output: ptr(0)})
	assertCount(t, "output", u.Output, ptr(0))
	u.Merge(Usage{})
	assertCount(t, "input", u.Input, ptr(20))
	assertCount(t, "read", u.Read, ptr(3))
	assertCount(t, "output", u.Output, ptr(0))

	// Merged values do not alias the caller's pointers.
	*next.Read = 99
	assertCount(t, "read", u.Read, ptr(3))
}

func TestUsageMergeDecodedStreamAndDuplicateEvents(t *testing.T) {
	u := Usage{}
	var okCount int
	for _, data := range []string{
		`{"choices":[],"usage":{"prompt_tokens":50,"completion_tokens":1}}`,
		`{"choices":[],"usage":{"prompt_tokens":50,"completion_tokens":1}}`,
		`{"usage":{"prompt_tokens":50,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":25}}}`,
		`{"usage":{"prompt_tokens":50,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":25}}}`,
	} {
		next, ok := Decode("chat", []byte(data))
		if !ok {
			t.Fatalf("Decode failed for %s", data)
		}
		u.Merge(next)
		okCount++
	}
	if okCount != 4 {
		t.Fatalf("decoded %d events, want 4", okCount)
	}
	assertCount(t, "input", u.Input, ptr(50))
	assertCount(t, "read", u.Read, ptr(25))
	assertCount(t, "write", u.Write, nil)
	assertCount(t, "output", u.Output, ptr(9))
}
