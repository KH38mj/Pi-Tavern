package pirpc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/thinking"
)

// Pi acknowledges set_thinking_level even when it silently clamps to "off"
// for a custom model. Only the bundled bridge can supply wire fields directly.
func (w *rpcWorker) configureThinking(ctx context.Context, level string, isolated bool, params *ProviderParams) (*ProviderParams, error) {
	level = strings.ToLower(strings.TrimSpace(level))
	if level == "" {
		return params, nil
	}
	if !thinking.Valid(level) {
		return nil, errors.New("未知的思考强度")
	}
	res, err := w.sendCmd(ctx, map[string]any{"type": "set_thinking_level", "level": level})
	if err != nil {
		return nil, err
	}
	if !res.Success {
		return nil, errors.New("Pi 未能设置思考强度，请改选默认")
	}
	res, err = w.sendCmd(ctx, map[string]any{"type": "get_state"})
	if err != nil {
		return nil, err
	}
	var state struct {
		ThinkingLevel string `json:"thinkingLevel"`
		Model         struct {
			ID  string `json:"id"`
			API string `json:"api"`
		} `json:"model"`
	}
	if !res.Success || json.Unmarshal(res.Data, &state) != nil || state.Model.ID == "" {
		return nil, errors.New("未能确认 Pi 当前模型的思考强度")
	}
	if isolated {
		var copyParams ProviderParams
		if params != nil {
			copyParams = *params
		}
		switch state.Model.API {
		case "openai-completions", "openai-responses", "openai-codex-responses":
			copyParams.ReasoningEffort = thinking.Effort(state.Model.ID, level)
			return &copyParams, nil
		case "google-generative-ai":
			copyParams.ThinkingConfig, err = thinking.Gemini(state.Model.ID, level)
			return &copyParams, err
		}
	}
	if state.ThinkingLevel != level {
		return nil, errors.New("Pi 当前模型无法使用所选思考强度，请改选默认或其他档位")
	}
	return params, nil
}
