// Package thinking translates an explicit user preference to provider wire fields.
// An empty level always leaves provider defaults untouched.
package thinking

import (
	"errors"
	"strings"
)

func Valid(level string) bool {
	switch level {
	case "", "off", "minimal", "low", "medium", "high", "xhigh", "max":
		return true
	}
	return false
}

// OpenAI-compatible endpoints may advertise aliases or namespaced IDs. Don't
// infer support from a list of model generations; let the endpoint validate it.
func Effort(model, level string) string {
	if level == "off" {
		return "none"
	}
	if level == "minimal" && strings.Contains(strings.ToLower(model), "gemini-") {
		return "low"
	}
	return level
}

func Gemini(model, level string) (map[string]any, error) {
	if level == "" {
		return nil, nil
	}
	m := strings.ToLower(model)
	if strings.Contains(m, "gemini-2.5") {
		budgets := map[string]int{"off": 0, "minimal": 128, "low": 512, "medium": 1024, "high": 8192}
		if n, ok := budgets[level]; ok && !(level == "off" && strings.Contains(m, "2.5-pro")) {
			return map[string]any{"thinkingBudget": n}, nil
		}
	} else {
		switch level {
		case "minimal", "low", "medium", "high":
			if level == "minimal" && !strings.Contains(m, "flash") && !strings.Contains(m, "neon") && !strings.Contains(m, "carbon") && !strings.Contains(m, "argon") {
				level = "low"
			}
			return map[string]any{"thinkingLevel": strings.ToUpper(level), "includeThoughts": false}, nil
		}
	}
	return nil, errors.New("当前 Gemini 模型不支持此思考强度，请改选默认、低或高")
}
