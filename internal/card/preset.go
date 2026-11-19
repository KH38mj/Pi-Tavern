package card

import (
	"encoding/json"
	"errors"
	"strings"
)

// ParsedPreset extracts active non-marker writing/style instructions from a SillyTavern preset JSON.
type ParsedPreset struct {
	Name        string  `json:"name"`
	StylePrompt string  `json:"stylePrompt"`
	Temperature float64 `json:"temperature"`
	PromptCount int     `json:"promptCount"`
}

var presetBuiltinMarkers = map[string]bool{
	"charDescription": true,
	"charPersonality": true,
	"scenario":        true,
	"personaDescription": true,
	"worldInfoBefore": true,
	"worldInfoAfter":  true,
	"dialogueExamples": true,
	"chatHistory":     true,
}

func ParsePresetBytes(raw []byte, fallbackName string) (*ParsedPreset, error) {
	var doc struct {
		Temperature float64 `json:"temperature"`
		Prompts     []struct {
			Identifier string `json:"identifier"`
			Name       string `json:"name"`
			Role       string `json:"role"`
			Content    string `json:"content"`
			Marker     bool   `json:"marker"`
			Enabled    *bool  `json:"enabled"`
		} `json:"prompts"`
		PromptOrder []struct {
			CharacterID any `json:"character_id"`
			Order       []struct {
				Identifier string `json:"identifier"`
				Enabled    bool   `json:"enabled"`
			} `json:"order"`
		} `json:"prompt_order"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if len(doc.Prompts) == 0 {
		return nil, errors.New("不是有效的酒馆预设文件（缺少 prompts 字段）")
	}

	byID := make(map[string]string, len(doc.Prompts))
	enabledByDefault := make(map[string]bool, len(doc.Prompts))
	for _, p := range doc.Prompts {
		if p.Marker || presetBuiltinMarkers[p.Identifier] {
			continue
		}
		txt := strings.TrimSpace(p.Content)
		if txt == "" {
			continue
		}
		byID[p.Identifier] = txt
		en := true
		if p.Enabled != nil {
			en = *p.Enabled
		}
		enabledByDefault[p.Identifier] = en
	}

	var blocks []string
	// Prefer prompt_order for global character_id 100001 (or last order group)
	var chosenOrder []struct {
		Identifier string `json:"identifier"`
		Enabled    bool   `json:"enabled"`
	}
	for _, po := range doc.PromptOrder {
		chosenOrder = po.Order
		if strings.Contains(strings.TrimSpace(stringFromAny(po.CharacterID)), "100001") {
			break
		}
	}

	if len(chosenOrder) > 0 {
		for _, item := range chosenOrder {
			if !item.Enabled {
				continue
			}
			if txt, ok := byID[item.Identifier]; ok {
				blocks = append(blocks, txt)
			}
		}
	} else {
		for _, p := range doc.Prompts {
			if enabledByDefault[p.Identifier] {
				if txt, ok := byID[p.Identifier]; ok {
					blocks = append(blocks, txt)
				}
			}
		}
	}

	temp := doc.Temperature
	if temp <= 0 {
		temp = 0.85
	}
	name := strings.TrimSpace(fallbackName)
	if name == "" {
		name = "导入预设"
	}
	return &ParsedPreset{
		Name:        name,
		StylePrompt: strings.Join(blocks, "\n\n"),
		Temperature: temp,
		PromptCount: len(blocks),
	}, nil
}

func stringFromAny(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strings.TrimRight(strings.TrimRight(jsonNumber(x), "0"), ".")
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

func jsonNumber(f float64) string {
	b, _ := json.Marshal(f)
	return string(b)
}
