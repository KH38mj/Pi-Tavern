package thinking

import "testing"

func TestGeminiBudgetAndUnsupportedLevels(t *testing.T) {
	for _, tt := range []struct {
		model, level string
		budget       int
		reject       bool
	}{
		{"gemini-2.5-flash", "off", 0, false},
		{"gemini-2.5-flash", "low", 512, false},
		{"gemini-2.5-pro", "off", 0, true},
		{"gemini-3-pro", "off", 0, true},
		{"gemini-3-flash", "max", 0, true},
		{"gemini-4", "xhigh", 0, true},
	} {
		config, err := Gemini(tt.model, tt.level)
		if (err != nil) != tt.reject || (err == nil && config["thinkingBudget"] != tt.budget) {
			t.Errorf("%v: %v %v", tt, config, err)
		}
	}
}
