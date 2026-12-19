package agent

import (
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

func f64(v float64) *float64 { return &v }
func iptr(v int) *int        { return &v }
func i64(v int64) *int64     { return &v }

func TestPresetSamplingMappingIsProviderAware(t *testing.T) {
	sampling := &card.PresetSampling{
		TopP:              f64(0.9),
		TopK:              iptr(40),
		MinP:              f64(0.05),
		MaxTokens:         iptr(2048),
		FrequencyPenalty:  f64(0.3),
		PresencePenalty:   f64(0.2),
		RepetitionPenalty: f64(1.1),
		Stop:              []string{"</END>"},
		Seed:              i64(77),
	}

	chat := map[string]any{}
	applyPresetSamplingOpenAI(chat, sampling, false)
	if chat["top_p"] != 0.9 || chat["max_tokens"] != 2048 || chat["seed"] != int64(77) {
		t.Fatalf("standard OpenAI sampling not mapped: %+v", chat)
	}
	for _, forbidden := range []string{"top_k", "min_p", "repetition_penalty", "max_output_tokens"} {
		if _, ok := chat[forbidden]; ok {
			t.Fatalf("non-portable OpenAI chat field leaked: %s", forbidden)
		}
	}
	stop, ok := chat["stop"].([]string)
	if !ok || len(stop) != 1 || stop[0] != "</END>" {
		t.Fatalf("stop sequences not mapped: %#v", chat["stop"])
	}

	responses := map[string]any{}
	applyPresetSamplingOpenAI(responses, sampling, true)
	if responses["max_output_tokens"] != 2048 {
		t.Fatalf("Responses API should use max_output_tokens: %+v", responses)
	}
	if _, ok := responses["max_tokens"]; ok {
		t.Fatalf("Responses API must not use max_tokens")
	}

	gemini := map[string]any{"temperature": 0.8}
	applyPresetSamplingGemini(gemini, sampling)
	if gemini["topP"] != 0.9 || gemini["topK"] != 40 || gemini["maxOutputTokens"] != 2048 || gemini["seed"] != int64(77) {
		t.Fatalf("Gemini sampling not mapped: %+v", gemini)
	}
	if _, ok := gemini["minP"]; ok {
		t.Fatalf("unsupported Gemini minP must not be sent")
	}
	if _, ok := gemini["repetitionPenalty"]; ok {
		t.Fatalf("unsupported Gemini repetitionPenalty must not be sent")
	}
}

func TestPresetSamplingNilIsNoOp(t *testing.T) {
	chat := map[string]any{"temperature": 0.7}
	applyPresetSamplingOpenAI(chat, nil, false)
	applyPresetSamplingGemini(chat, nil)
	if len(chat) != 1 || chat["temperature"] != 0.7 {
		t.Fatalf("nil sampling mutated payload: %+v", chat)
	}
}

func TestPresetSamplingRandomSeedSentinelIsOmitted(t *testing.T) {
	// Real SillyTavern presets almost universally store seed=-1 to mean "random".
	sampling := &card.PresetSampling{TopP: f64(0.95), Seed: i64(-1)}
	chat := map[string]any{}
	applyPresetSamplingOpenAI(chat, sampling, false)
	if _, ok := chat["seed"]; ok {
		t.Fatalf("seed=-1 random sentinel must not be sent to OpenAI-compatible endpoints: %+v", chat)
	}
	gemini := map[string]any{}
	applyPresetSamplingGemini(gemini, sampling)
	if _, ok := gemini["seed"]; ok {
		t.Fatalf("seed=-1 random sentinel must not be sent to Gemini: %+v", gemini)
	}
}
