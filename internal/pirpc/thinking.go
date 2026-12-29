package pirpc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/thinking"
)

// inspectActiveModel queries Pi's `get_state` RPC command to retrieve the
// active turn's actual model identity, protocol API, and capabilities.
func (w *rpcWorker) inspectActiveModel(ctx context.Context) (TurnModelMeta, string, error) {
	res, err := w.sendCmd(ctx, map[string]any{"type": "get_state"})
	if err != nil {
		return TurnModelMeta{}, "", err
	}
	var state struct {
		ThinkingLevel string `json:"thinkingLevel"`
		Model         struct {
			ID            string         `json:"id"`
			Provider      string         `json:"provider"`
			API           string         `json:"api"`
			Reasoning     bool           `json:"reasoning"`
			MaxTokens     int            `json:"maxTokens"`
			ContextWindow int            `json:"contextWindow"`
			Input         []string       `json:"input"`
			Compat        map[string]any `json:"compat"`
		} `json:"model"`
	}
	if !res.Success || json.Unmarshal(res.Data, &state) != nil {
		return TurnModelMeta{}, "", errors.New("未能读取 Pi 当前模型状态")
	}
	meta := TurnModelMeta{
		Provider:      strings.TrimSpace(state.Model.Provider),
		ModelID:       strings.TrimSpace(state.Model.ID),
		API:           NormalizeAPI(state.Model.API),
		Reasoning:     state.Model.Reasoning,
		MaxTokens:     state.Model.MaxTokens,
		ContextWindow: state.Model.ContextWindow,
		Input:         append([]string(nil), state.Model.Input...),
		Compat:        cloneCompatMap(state.Model.Compat),
	}
	return meta, state.ThinkingLevel, nil
}

// Pi acknowledges set_thinking_level even when it silently clamps to "off"
// for a custom model. Only the bundled bridge can supply wire fields directly.
func (w *rpcWorker) configureThinking(ctx context.Context, level string, isolated bool, params *ProviderParams) (*ProviderParams, TurnModelMeta, error) {
	level = strings.ToLower(strings.TrimSpace(level))
	if level == "" {
		return params, TurnModelMeta{}, nil
	}
	if !thinking.Valid(level) {
		return nil, TurnModelMeta{}, errors.New("未知的思考强度")
	}
	res, err := w.sendCmd(ctx, map[string]any{"type": "set_thinking_level", "level": level})
	if err != nil {
		return nil, TurnModelMeta{}, err
	}
	if !res.Success {
		return nil, TurnModelMeta{}, errors.New("Pi 未能设置思考强度，请改选默认")
	}
	meta, thinkingLevel, err := w.inspectActiveModel(ctx)
	if err != nil || meta.ModelID == "" {
		return nil, TurnModelMeta{}, errors.New("未能确认 Pi 当前模型的思考强度")
	}
	if isolated {
		var copyParams ProviderParams
		if params != nil {
			copyParams = *params
		}
		switch meta.API {
		case APIOpenAICompletions, APIOpenAIResponses, APIOpenAICodexResponses:
			copyParams.ReasoningEffort = thinking.Effort(meta.ModelID, level)
			return &copyParams, meta, nil
		case APIGoogleGenerativeAI:
			copyParams.ThinkingConfig, err = thinking.Gemini(meta.ModelID, level)
			return &copyParams, meta, err
		}
	}
	if thinkingLevel != level {
		return nil, meta, errors.New("Pi 当前模型无法使用所选思考强度，请改选默认或其他档位")
	}
	return params, meta, nil
}
