package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
	"github.com/pi-tavern/pi-tavern/internal/gateway"
	"github.com/pi-tavern/pi-tavern/internal/meter"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
	"github.com/pi-tavern/pi-tavern/internal/workspace"
)

func toPiImages(atts []store.MediaAttachment) []pirpc.ImageContent {
	if len(atts) == 0 {
		return nil
	}
	out := make([]pirpc.ImageContent, 0, len(atts))
	for _, a := range atts {
		if strings.TrimSpace(a.Data) == "" {
			continue
		}
		mt := strings.TrimSpace(a.MimeType)
		if mt == "" {
			mt = "image/png"
		}
		out = append(out, pirpc.ImageContent{
			Type:     "image",
			Data:     a.Data,
			MimeType: mt,
		})
	}
	return out
}

func (e *Engine) runTurnViaPiRPC(
	ctx context.Context,
	cfg store.AppSettings,
	model string,
	sess *store.Session,
	isScratch bool,
	parsedCard *card.ParsedCard,
	promptTurns []store.Turn,
	coldCutIdx int,
	sysPrompt string,
	dynamicContextBlock string,
	msgs []chatMsg,
	currVarsJSON *string,
	varsDirty *bool,
	traces *[]TraceRecord,
	finalBuilder *strings.Builder,
	lastUserMsg string,
	outputScript string,
	presetToolRuntimes []*presetToolRuntime,
	emit func(StreamEvent),
) (bool, error) {
	if e.piClient == nil {
		return false, fmt.Errorf("本机 Pi RPC 客户端未初始化")
	}
	outboundGuard := turnOutboundGuardFromContext(ctx)
	strictView := strictTurnViewFromContext(ctx)
	evalCtrl := recallExperimentControlsFromContext(ctx)

	sysForPi := sysPrompt
	if len(presetToolRuntimes) > 0 && strictView == nil {
		var pb strings.Builder
		pb.WriteString("\n\n<available_preset_tools>\n预设还提供以下自定义工具。需要时请调用通用工具 preset_tool：name 填下列工具名，arguments 填符合其 parameters 的对象。\n")
		for _, rt := range presetToolRuntimes {
			if rt == nil {
				continue
			}
			paramsJSON, _ := json.Marshal(rt.params)
			fmt.Fprintf(&pb, "- name: %s\n  description: %s\n  parameters: %s\n", rt.name, rt.desc, string(paramsJSON))
		}
		pb.WriteString("</available_preset_tools>")
		sysForPi += pb.String()
	}
	if cfg.EnableZhuyinCodec {
		sysForPi = gateway.EncodeNaturalText(sysForPi)
	}
	tailForPi := strings.TrimSpace(dynamicContextBlock)
	if tailForPi != "" && cfg.EnableZhuyinCodec {
		tailForPi = gateway.EncodeNaturalText(tailForPi)
	}

	// Build historyMessages + active UserMessage (+ UserImages) from `msgs` (skipping msgs[0] system prompt and tailBlock)
	var history []pirpc.HistoryMsg
	userPrompt := ""
	var userImages []pirpc.ImageContent

	// Locate the last user message index in `msgs`
	lastUserIdx := -1
	for i := len(msgs) - 1; i >= 1; i-- {
		if msgs[i].Role == "user" {
			lastUserIdx = i
			break
		}
	}
	if lastUserIdx >= 1 {
		userPrompt = msgs[lastUserIdx].Content
		userImages = toPiImages(msgs[lastUserIdx].Images)
		if strings.TrimSpace(userPrompt) == "" && len(userImages) > 0 {
			userPrompt = "（请查看附带图片）"
		}
	} else {
		userPrompt = "（继续推进当前剧情）"
		if cfg.EnableZhuyinCodec {
			userPrompt = gateway.EncodeNaturalText(userPrompt)
		}
	}

	// Strict view turns never forward untagged conversation history.
	for i := 1; strictView == nil && i < len(msgs); i++ {
		if i == lastUserIdx {
			continue
		}
		m := msgs[i]
		// Skip the dynamicContextBlock system message because bridge_ext appends TailContext directly to UserMessage
		if m.Role == "system" && tailForPi != "" && m.budgetTail {
			continue
		}
		switch m.Role {
		case "user":
			history = append(history, pirpc.NewUserHistoryMsgWithImages(m.Content, toPiImages(m.Images), 0))
		case "assistant":
			if len(m.ToolCalls) > 0 {
				calls := make([]pirpc.HistoryToolCall, 0, len(m.ToolCalls))
				for _, tc := range m.ToolCalls {
					var args any
					if raw := strings.TrimSpace(tc.Function.Arguments); raw != "" {
						if err := json.Unmarshal([]byte(raw), &args); err != nil {
							args = map[string]any{}
						}
					}
					if args == nil {
						args = map[string]any{}
					}
					calls = append(calls, pirpc.HistoryToolCall{ID: tc.ID, Name: tc.Function.Name, Arguments: args})
				}
				history = append(history, pirpc.NewAssistantHistoryToolCallsMsg(calls, 0))
			} else {
				history = append(history, pirpc.NewAssistantHistoryMsg(m.Content, 0))
			}
		case "tool":
			history = append(history, pirpc.NewToolResultHistoryMsg(m.ToolCallID, m.Name, m.Content, false, 0))
		case "system":
			if strings.TrimSpace(m.Content) != "" {
				history = append(history, pirpc.NewUserHistoryMsg("[场景世界书设定]\n"+m.Content, 0))
			}
		}
	}

	var (
		stateMu        sync.Mutex
		varsUpdateMu   sync.Mutex
		externalCalls  = make(map[string]string)
		decoder        *gateway.StreamDecoder
		committedFinal string
	)
	if cfg.EnableZhuyinCodec {
		decoder = gateway.NewStreamDecoder()
	}
	var outProc *presetOutputProcessor
	if strictView == nil && strings.TrimSpace(outputScript) != "" {
		if proc, pErr := newPresetOutputProcessor(ctx, outputScript); pErr != nil {
			tr := TraceRecord{ToolName: "preset_output_script", Title: "预输出脚本编译失败 · 已回退原文", Detail: pErr.Error()}
			stateMu.Lock()
			*traces = append(*traces, tr)
			stateMu.Unlock()
			emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		} else {
			outProc = proc
		}
	}

	var piToolSeq int64
	callIDOr := func(callID, prefix string) resolvedToolCallID {
		trimmed := strings.TrimSpace(callID)
		if trimmed != "" {
			return resolvedToolCallID{
				wireID:         trimmed,
				idempotencyKey: "upstream:" + trimmed,
				explicit:       true,
			}
		}
		seq := atomic.AddInt64(&piToolSeq, 1)
		return resolvedToolCallID{
			wireID:         fmt.Sprintf("%s_%d", prefix, seq),
			idempotencyKey: fmt.Sprintf("synthetic:pi:%d", seq),
			explicit:       false,
		}
	}
	var piToolStep int
	observeHostTool := func(callID, toolName, out string) {
		runID := ""
		if tx := store.TurnTransactionFromContext(ctx); tx != nil {
			runID = tx.RunID
		}
		stateMu.Lock()
		step := piToolStep
		piToolStep++
		stateMu.Unlock()
		observeW9HostToolReturn(ctx, W9HostToolReturnEvidence{
			TurnID:   runID,
			Step:     step,
			CallID:   callID,
			ToolName: toolName,
			Output:   out,
		})
	}
	handleCardLore := func(callID, query string) (string, error) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		stateMu.Lock()
		varsSnap := *currVarsJSON
		stateMu.Unlock()
		rawArgs, _ := json.Marshal(map[string]any{"query": query})
		resolvedCall := callIDOr(callID, "pi_lore")
		out, tr, _ := e.executeTool(ctx, sess.ID, sess.CardID, parsedCard, promptTurns, coldCutIdx, varsSnap, lastUserMsg, cfg.UserName, toolCall{
			idempotencyKey: resolvedCall.idempotencyKey,
			explicitID:     resolvedCall.explicit,
			ID:             resolvedCall.wireID,
			Type:           "function",
			Function:       toolFunction{Name: "card_lore", Arguments: string(rawArgs)},
		})
		observeHostTool(resolvedCall.wireID, "card_lore", out)
		stateMu.Lock()
		*traces = append(*traces, tr)
		stateMu.Unlock()
		emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		if cfg.EnableZhuyinCodec {
			out = gateway.EncodeNaturalText(out)
		}
		if err := w9RecordToolOutput(ctx, "card_lore", len(out)); err != nil {
			return "", err
		}
		return out, nil
	}
	handleUpdateVars := func(callID string, updates map[string]any) (string, error) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		// Snapshot -> executeTool (stage) -> writeback must be atomic per update:
		// parallel Pi tool calls otherwise read the same stale vars snapshot and
		// the last writer silently drops the other call's fields.
		varsUpdateMu.Lock()
		defer varsUpdateMu.Unlock()
		stateMu.Lock()
		varsSnap := *currVarsJSON
		stateMu.Unlock()
		rawArgs, _ := json.Marshal(map[string]any{"patch": updates})
		resolvedCall := callIDOr(callID, "pi_vars")
		out, tr, nextVars := e.executeTool(ctx, sess.ID, sess.CardID, parsedCard, promptTurns, coldCutIdx, varsSnap, lastUserMsg, cfg.UserName, toolCall{
			idempotencyKey: resolvedCall.idempotencyKey,
			explicitID:     resolvedCall.explicit,
			ID:             resolvedCall.wireID,
			Type:           "function",
			Function:       toolFunction{Name: "update_vars", Arguments: string(rawArgs)},
		})
		observeHostTool(resolvedCall.wireID, "update_vars", out)
		if cfg.EnableZhuyinCodec {
			out = gateway.EncodeNaturalText(out)
		}
		if err := w9RecordToolOutput(ctx, "update_vars", len(out)); err != nil {
			stateMu.Lock()
			*traces = append(*traces, tr)
			stateMu.Unlock()
			emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
			return "", err
		}
		stateMu.Lock()
		if nextVars != "" && nextVars != *currVarsJSON {
			*currVarsJSON = nextVars
			*varsDirty = true
		}
		*traces = append(*traces, tr)
		stateMu.Unlock()
		emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		return out, nil
	}
	handleMemoryStore := func(callID, action, query, category, content string, id int64, importance int, confidence float64) (string, error) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		argMap := map[string]any{
			"action": action, "query": query, "category": category, "content": content, "id": id,
		}
		if importance > 0 {
			argMap["importance"] = importance
		}
		if confidence > 0 {
			argMap["confidence"] = confidence
		}
		rawArgs, _ := json.Marshal(argMap)
		stateMu.Lock()
		varsSnap := *currVarsJSON
		stateMu.Unlock()
		resolvedCall := callIDOr(callID, "pi_memory")
		out, tr, _ := e.executeTool(ctx, sess.ID, sess.CardID, parsedCard, promptTurns, coldCutIdx, varsSnap, lastUserMsg, cfg.UserName, toolCall{
			idempotencyKey: resolvedCall.idempotencyKey,
			explicitID:     resolvedCall.explicit,
			ID:             resolvedCall.wireID,
			Type:           "function",
			Function:       toolFunction{Name: "memory_store", Arguments: string(rawArgs)},
		})
		observeHostTool(resolvedCall.wireID, "memory_store", out)
		stateMu.Lock()
		*traces = append(*traces, tr)
		stateMu.Unlock()
		emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		if cfg.EnableZhuyinCodec {
			out = gateway.EncodeNaturalText(out)
		}
		if err := w9RecordToolOutput(ctx, "memory_store", len(out)); err != nil {
			return "", err
		}
		return out, nil
	}
	handlePresetTool := func(callID, name string, args map[string]any) (string, error) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var rt *presetToolRuntime
		for _, candidate := range presetToolRuntimes {
			if candidate != nil && candidate.name == name {
				rt = candidate
				break
			}
		}
		if rt == nil {
			return "", fmt.Errorf("未知的预设工具: %s", name)
		}
		_ = rt
		rawArgs, _ := json.Marshal(args)
		stateMu.Lock()
		varsSnap := *currVarsJSON
		stateMu.Unlock()
		resolvedCall := callIDOr(callID, "pi_preset")
		out, tr, _ := e.executeTool(ctx, sess.ID, sess.CardID, parsedCard, promptTurns, coldCutIdx, varsSnap, lastUserMsg, cfg.UserName, toolCall{
			idempotencyKey: resolvedCall.idempotencyKey,
			explicitID:     resolvedCall.explicit,
			ID:             resolvedCall.wireID,
			Type:           "function",
			Function:       toolFunction{Name: name, Arguments: string(rawArgs)},
		}, presetToolRuntimeMap(presetToolRuntimes))
		observeHostTool(resolvedCall.wireID, name, out)
		stateMu.Lock()
		*traces = append(*traces, tr)
		stateMu.Unlock()
		emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		if strings.HasPrefix(out, "工具调用被拒绝") {
			return "", fmt.Errorf("%s", out)
		}
		if err := w9RecordToolOutput(ctx, name, len(out)); err != nil {
			return "", err
		}
		return out, nil
	}
	handleRecallHistory := func(callID string, startFloor, endFloor int, query string) (string, error) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		rawArgs, _ := json.Marshal(map[string]any{"start_floor": startFloor, "end_floor": endFloor, "query": query})
		stateMu.Lock()
		varsSnap := *currVarsJSON
		stateMu.Unlock()
		resolvedCall := callIDOr(callID, "pi_recall")
		out, tr, _ := e.executeTool(ctx, sess.ID, sess.CardID, parsedCard, promptTurns, coldCutIdx, varsSnap, lastUserMsg, cfg.UserName, toolCall{
			idempotencyKey: resolvedCall.idempotencyKey,
			explicitID:     resolvedCall.explicit,
			ID:             resolvedCall.wireID,
			Type:           "function",
			Function:       toolFunction{Name: "recall_history", Arguments: string(rawArgs)},
		})
		observeHostTool(resolvedCall.wireID, "recall_history", out)
		stateMu.Lock()
		*traces = append(*traces, tr)
		stateMu.Unlock()
		emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		if cfg.EnableZhuyinCodec {
			out = gateway.EncodeNaturalText(out)
		}
		if err := w9RecordToolOutput(ctx, "recall_history", len(out)); err != nil {
			return "", err
		}
		return out, nil
	}
	handleWorkspaceList := func(callID string, req workspace.ListRequest) (string, error) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		rawArgs, _ := json.Marshal(req)
		stateMu.Lock()
		varsSnap := *currVarsJSON
		stateMu.Unlock()
		resolvedCall := callIDOr(callID, "pi_ws_list")
		out, tr, _ := e.executeTool(ctx, sess.ID, sess.CardID, parsedCard, promptTurns, coldCutIdx, varsSnap, lastUserMsg, cfg.UserName, toolCall{
			idempotencyKey: resolvedCall.idempotencyKey,
			explicitID:     resolvedCall.explicit,
			ID:             resolvedCall.wireID,
			Type:           "function",
			Function:       toolFunction{Name: toolWorkspaceList, Arguments: string(rawArgs)},
		})
		observeHostTool(resolvedCall.wireID, toolWorkspaceList, out)
		stateMu.Lock()
		*traces = append(*traces, tr)
		stateMu.Unlock()
		emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		if strings.HasPrefix(out, "工具调用被拒绝") || strings.HasPrefix(out, "工作区工具失败") {
			return "", fmt.Errorf("%s", out)
		}
		if cfg.EnableZhuyinCodec {
			out = gateway.EncodeNaturalText(out)
		}
		if err := w9RecordToolOutput(ctx, toolWorkspaceList, len(out)); err != nil {
			return "", err
		}
		return out, nil
	}
	handleWorkspaceRead := func(callID string, req workspace.ReadRequest) (string, error) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		rawArgs, _ := json.Marshal(req)
		stateMu.Lock()
		varsSnap := *currVarsJSON
		stateMu.Unlock()
		resolvedCall := callIDOr(callID, "pi_ws_read")
		out, tr, _ := e.executeTool(ctx, sess.ID, sess.CardID, parsedCard, promptTurns, coldCutIdx, varsSnap, lastUserMsg, cfg.UserName, toolCall{
			idempotencyKey: resolvedCall.idempotencyKey,
			explicitID:     resolvedCall.explicit,
			ID:             resolvedCall.wireID,
			Type:           "function",
			Function:       toolFunction{Name: toolWorkspaceRead, Arguments: string(rawArgs)},
		})
		observeHostTool(resolvedCall.wireID, toolWorkspaceRead, out)
		stateMu.Lock()
		*traces = append(*traces, tr)
		stateMu.Unlock()
		emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		if strings.HasPrefix(out, "工具调用被拒绝") || strings.HasPrefix(out, "工作区工具失败") {
			return "", fmt.Errorf("%s", out)
		}
		if cfg.EnableZhuyinCodec {
			out = gateway.EncodeNaturalText(out)
		}
		if err := w9RecordToolOutput(ctx, toolWorkspaceRead, len(out)); err != nil {
			return "", err
		}
		return out, nil
	}
	handleWorkspaceSearch := func(callID string, req workspace.SearchRequest) (string, error) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		rawArgs, _ := json.Marshal(req)
		stateMu.Lock()
		varsSnap := *currVarsJSON
		stateMu.Unlock()
		resolvedCall := callIDOr(callID, "pi_ws_search")
		out, tr, _ := e.executeTool(ctx, sess.ID, sess.CardID, parsedCard, promptTurns, coldCutIdx, varsSnap, lastUserMsg, cfg.UserName, toolCall{
			idempotencyKey: resolvedCall.idempotencyKey,
			explicitID:     resolvedCall.explicit,
			ID:             resolvedCall.wireID,
			Type:           "function",
			Function:       toolFunction{Name: toolWorkspaceSearch, Arguments: string(rawArgs)},
		})
		observeHostTool(resolvedCall.wireID, toolWorkspaceSearch, out)
		stateMu.Lock()
		*traces = append(*traces, tr)
		stateMu.Unlock()
		emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		if strings.HasPrefix(out, "工具调用被拒绝") || strings.HasPrefix(out, "工作区工具失败") {
			return "", fmt.Errorf("%s", out)
		}
		if cfg.EnableZhuyinCodec {
			out = gateway.EncodeNaturalText(out)
		}
		if err := w9RecordToolOutput(ctx, toolWorkspaceSearch, len(out)); err != nil {
			return "", err
		}
		return out, nil
	}
	handlers := pirpc.ToolHandlers{
		OnCardLore:       func(query string) (string, error) { return handleCardLore("", query) },
		OnCardLoreCall:   handleCardLore,
		OnUpdateVars:     func(updates map[string]any) (string, error) { return handleUpdateVars("", updates) },
		OnUpdateVarsCall: handleUpdateVars,
		OnMemoryStore: func(action, query, category, content string, id int64) (string, error) {
			return handleMemoryStore("", action, query, category, content, id, 0, 0)
		},
		OnMemoryStoreCall: handleMemoryStore,
		OnPresetTool:      func(name string, args map[string]any) (string, error) { return handlePresetTool("", name, args) },
		OnPresetToolCall:  handlePresetTool,
		OnRecallHistory: func(startFloor, endFloor int, query string) (string, error) {
			return handleRecallHistory("", startFloor, endFloor, query)
		},
		OnRecallHistoryCall:   handleRecallHistory,
		OnWorkspaceListCall:   handleWorkspaceList,
		OnWorkspaceReadCall:   handleWorkspaceRead,
		OnWorkspaceSearchCall: handleWorkspaceSearch,
	}
	cardVersion := ""
	if parsedCard != nil {
		cardVersion = parsedCard.Summary.Version
	}
	var compatEmitted bool
	emitCompatNotes := func(notes []pirpc.ParamCompatNote) {
		if ctx.Err() != nil || len(notes) == 0 {
			return
		}
		tr, ok := formatParamCompatTrace(notes)
		if !ok {
			return
		}
		stateMu.Lock()
		if compatEmitted {
			stateMu.Unlock()
			return
		}
		compatEmitted = true
		*traces = append(*traces, tr)
		stateMu.Unlock()
		emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
	}
	piReq := pirpc.TurnRequest{
		ContextWindow: cfg.ContextWindow, OnEstimate: func(est contextbudget.Estimate) {
			if report, ok := ctx.Value(estimateKey{}).(func(contextbudget.Estimate)); ok {
				report(est)
			}
		},
		Model: model,
		ExpectedAPI: func() string {
			if outboundGuard != nil {
				return outboundGuard.expectedAPI
			}
			return ""
		}(),
		ThinkingLevel: cfg.ThinkingLevel,
		UserMessage:      userPrompt,
		UserImages:       userImages,
		SystemPrompt:     sysForPi,
		HistoryMessages:  history,
		TailContext:      tailForPi,
		HasCardLore:      len(parsedCard.LoreEntries) > 0 && !evalCtrl.disableRetrievalTools(),
		HasMVU:           !isScratch,
		HasRecall:        coldCutIdx > 0 && !evalCtrl.disableRetrievalTools(),
		HasPresetTools:   len(presetToolRuntimes) > 0,
		DisabledTools:    func() []string {
			if evalCtrl.disableRetrievalTools() {
				return toolcontract.RetrievalToolNames()
			}
			return nil
		}(),
		CardID:           sess.CardID,
		CardVersion:      cardVersion,
		SessionID:        sess.ID,
		PromptCacheKey: func() string {
			if w9BudgetGuardFromContext(ctx) != nil {
				return strings.TrimSpace(sess.ID)
			}
			return ""
		}(),
		ProviderParams:   piProviderParamsFromConfig(cfg),
		ResourceApproval: turnResourceApprovalFromContext(ctx),
		Handlers:         handlers,
		Callbacks: pirpc.StreamCallbacks{
			OnMeter: account(ctx).piEvent,
			OnTextDelta: func(rawDelta string) {
				if ctx.Err() != nil {
					return
				}
				chunk := rawDelta
				stateMu.Lock()
				if decoder != nil {
					chunk = decoder.Push(rawDelta)
				}
				if outProc != nil && chunk != "" {
					chunk = outProc.Feed(ctx, chunk, false)
				}
				if chunk != "" {
					finalBuilder.WriteString(chunk)
				}
				stateMu.Unlock()
				if chunk != "" {
					emit(StreamEvent{Type: "delta", Delta: chunk})
				}
			},
			OnBeforeRequest: func() error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if outboundGuard != nil {
					cfgCopy := cfg
					if err := outboundGuard.Verify(ctx, &cfgCopy); err != nil {
						return err
					}
				}
				if strictView != nil {
					return strictView.verify(ctx, e.store, sess.ID)
				}
				return nil
			},
			OnBeforeTool: func(callID, name string, args map[string]any) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if outboundGuard != nil {
					cfgCopy := cfg
					if err := outboundGuard.Verify(ctx, &cfgCopy); err != nil {
						return err
					}
				}
				if w9Guard := w9BudgetGuardFromContext(ctx); w9Guard != nil {
					if err := w9Guard.ToolOutputErr(); err != nil {
						return err
					}
				}
				if evalCtrl.disableRetrievalTools() && toolcontract.IsRetrievalToolName(name) {
					return fmt.Errorf("实验控制已禁用查档工具: %s", name)
				}
				if strictView != nil {
					if err := strictView.verify(ctx, e.store, sess.ID); err != nil {
						return err
					}
					if err := checkTurnApproval(ctx); err != nil {
						if tx := store.TurnTransactionFromContext(ctx); tx != nil {
							_ = e.store.RevokeTurnTransaction(context.Background(), tx.RunID, "runtime resource approval revoked: "+err.Error())
						}
						return err
					}
					rawArgs, _ := json.Marshal(args)
					return toolcontract.ValidateStrictViewToolCall(name, rawArgs, strictView.allowedTools)
				}
				// Host calls already have a transactional gate. skill_read is
				// Go-brokered read-only but must still pass live grant verification.
				if name == "skill_read" {
					if err := checkTurnApproval(ctx); err != nil {
						return err
					}
					return nil
				}
				if isHostToolName(name) || name == "preset_tool" {
					return nil
				}
				tx := store.TurnTransactionFromContext(ctx)
				if tx == nil || tx.SessionID != sess.ID {
					return store.ErrExternalEffectInvalid
				}
				if _, err := e.store.BeginExternalEffect(ctx, sess.ID, tx.RunID, callID, name, args); err != nil {
					return err
				}
				stateMu.Lock()
				externalCalls[callID] = name
				stateMu.Unlock()
				return ctx.Err()
			},
			OnToolEnd: func(callID, name, resultText string, isErr bool) {
				if ctx.Err() != nil || isHostToolName(name) {
					return
				}
				if name != "preset_tool" {
					_ = w9RecordToolOutput(ctx, name, len(resultText))
				}
				stateMu.Lock()
				bound, dispatched := externalCalls[callID]
				delete(externalCalls, callID)
				stateMu.Unlock()
				detail := "工具已返回"
				if isErr {
					detail = "工具执行失败"
				}
				if dispatched {
					tx := store.TurnTransactionFromContext(ctx)
					confirmed := !isErr && name == bound
					if err := e.store.FinishExternalEffect(ctx, sess.ID, tx.RunID, callID, confirmed); err != nil || !confirmed {
						detail = "外部结果未知，禁止自动重放"
					}
				} else if isErr && (strings.Contains(resultText, "approval revoked") || strings.Contains(resultText, "批准已撤销")) {
					detail = "运行时资源批准已撤销"
				}
				tr := TraceRecord{ToolName: "pi_" + name, Title: "Pi 扩展工具", Detail: detail}
				stateMu.Lock()
				*traces = append(*traces, tr)
				stateMu.Unlock()
				emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
			},
			OnExtensionUIRequest: func(req pirpc.ExtensionUIRequest) (pirpc.ExtensionUIResponse, bool) {
				if ctx.Err() != nil {
					return pirpc.ExtensionUIResponse{Cancelled: true}, true
				}
				if !req.IsDialog() {
					emit(StreamEvent{Type: "extension_ui", ExtensionUI: &req})
					return pirpc.ExtensionUIResponse{}, true
				}
				return e.waitExtensionUI(ctx, sess.ID, req, emit)
			},
			OnCommitted: func() {
				if ctx.Err() != nil {
					return
				}
				stateMu.Lock()
				committedFinal = finalBuilder.String()
				stateMu.Unlock()
			},
			OnRollback: func() {
				if ctx.Err() != nil {
					return
				}
				stateMu.Lock()
				kept := committedFinal
				changed := finalBuilder.String() != kept
				finalBuilder.Reset()
				finalBuilder.WriteString(kept)
				stateMu.Unlock()
				if changed {
					emit(StreamEvent{Type: "reset", Delta: kept})
				}
			},
			OnReset: func() {
				if ctx.Err() != nil {
					return
				}
				stateMu.Lock()
				kept := committedFinal
				changed := finalBuilder.String() != kept
				finalBuilder.Reset()
				finalBuilder.WriteString(kept)
				stateMu.Unlock()
				if changed {
					emit(StreamEvent{Type: "reset", Delta: kept})
				}
			},
			OnUsage: func(promptTok, cachedTok, _ int) {
				if ctx.Err() != nil {
					return
				}
				if promptTok > 0 {
					ratio := 0.0
					if cachedTok > 0 && cachedTok <= promptTok {
						ratio = float64(cachedTok) * 100.0 / float64(promptTok)
					}
					emit(StreamEvent{
						Type:       "usage",
						PromptToks: promptTok,
						CachedToks: cachedTok,
						CacheRatio: ratio,
					})
				}
			},
			OnCompatNotes: emitCompatNotes,
		},
	}
	if strictView != nil {
		piReq.StrictView = true
		piReq.ViewID = strictView.viewID
		piReq.StrictAllowedTools = append([]string(nil), strictView.allowedTools...)
		piReq.HasCardLore = false
		piReq.HasMVU = false
		piReq.HasRecall = false
		piReq.HasPresetTools = false
		if len(strictView.allowedTools) == 0 {
			piReq.Handlers = pirpc.ToolHandlers{}
			piReq.ResourceApproval = nil
		} else {
			piReq.Handlers = pirpc.ToolHandlers{
				OnCardLore:     func(query string) (string, error) { return handleCardLore("", query) },
				OnCardLoreCall: handleCardLore,
				OnMemoryStore: func(action, query, category, content string, id int64) (string, error) {
					return handleMemoryStore("", action, query, category, content, id, 0, 0)
				},
				OnMemoryStoreCall: handleMemoryStore,
				OnRecallHistory: func(startFloor, endFloor int, query string) (string, error) {
					return handleRecallHistory("", startFloor, endFloor, query)
				},
				OnRecallHistoryCall: handleRecallHistory,
			}
			piReq.ResourceApproval = turnResourceApprovalFromContext(ctx)
		}
	}
	var w9PreSend func(pirpc.PreSendBudgetInfo) error
	if w9Guard := w9BudgetGuardFromContext(ctx); w9Guard != nil {
		curMax := 0
		if piReq.ProviderParams != nil && piReq.ProviderParams.MaxTokens != nil {
			curMax = *piReq.ProviderParams.MaxTokens
		}
		if enforcedMax := w9EnforcedMaxOutputTokens(ctx, curMax); enforcedMax > 0 && enforcedMax != curMax {
			if piReq.ProviderParams == nil {
				piReq.ProviderParams = &pirpc.ProviderParams{}
			}
			v := enforcedMax
			piReq.ProviderParams.MaxTokens = &v
		}
		w9PreSend = func(info pirpc.PreSendBudgetInfo) error {
			return w9Guard.ReservePiSend(ctx, info)
		}
		origMeter := piReq.Callbacks.OnMeter
		piReq.Callbacks.OnMeter = func(stage string, u meter.Usage) {
			if origMeter != nil {
				origMeter(stage, u)
			}
			w9Guard.ObservePiMeter(stage, u)
		}
		origRollback := piReq.Callbacks.OnRollback
		piReq.Callbacks.OnRollback = func() {
			w9Guard.ObservePiFailure()
			if origRollback != nil {
				origRollback()
			}
		}
	}
	if outboundGuard != nil || w9PreSend != nil {
		piReq.Callbacks.PreSendBudget = func(info pirpc.PreSendBudgetInfo) error {
			if outboundGuard != nil {
				cfgCopy := cfg
				if err := outboundGuard.Verify(ctx, &cfgCopy); err != nil {
					return err
				}
			}
			if w9PreSend != nil {
				return w9PreSend(info)
			}
			return nil
		}
	}
	res, err := e.piClient.RunTurn(ctx, piReq)
	if err == nil && outboundGuard != nil {
		outboundGuard.RecordActualResultMeta(res.TurnAPI, res.ThinkingLevel)
	}

	account(ctx).piFinish(ctx, err)
	if w9Guard := w9BudgetGuardFromContext(ctx); w9Guard != nil {
		w9Guard.FinishPiTurn(ctx, err)
		if err == nil {
			if toolErr := w9Guard.ToolOutputErr(); toolErr != nil {
				return false, toolErr
			}
		}
	}
	if err != nil {
		return false, err
	}
	if outboundGuard != nil {
		cfgCopy := cfg
		if authErr := outboundGuard.Verify(ctx, &cfgCopy); authErr != nil {
			return false, authErr
		}
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if res.Handled {
		return true, nil
	}
	if len(res.CompatNotes) > 0 {
		emitCompatNotes(res.CompatNotes)
	}

	stateMu.Lock()
	if decoder != nil {
		if tail := decoder.Flush(); tail != "" {
			if outProc != nil {
				tail = outProc.Feed(ctx, tail, false)
			}
			if tail != "" {
				finalBuilder.WriteString(tail)
				emit(StreamEvent{Type: "delta", Delta: tail})
			}
		}
	}
	if outProc != nil {
		if tail := outProc.Feed(ctx, "", true); tail != "" {
			finalBuilder.WriteString(tail)
			emit(StreamEvent{Type: "delta", Delta: tail})
		}
		if tail := outProc.Flush(); tail != "" {
			finalBuilder.WriteString(tail)
			emit(StreamEvent{Type: "delta", Delta: tail})
		}
	}
	if finalBuilder.Len() == 0 && strings.TrimSpace(res.FinalText) != "" {
		txt := res.FinalText
		if cfg.EnableZhuyinCodec {
			d2 := gateway.NewStreamDecoder()
			txt = d2.Push(txt) + d2.Flush()
		}
		if outProc != nil {
			txt = outProc.Feed(ctx, txt, true)
		}
		if txt != "" {
			finalBuilder.WriteString(txt)
			emit(StreamEvent{Type: "delta", Delta: txt})
		}
	}
	stateMu.Unlock()

	return false, nil
}

func piProviderParamsFromConfig(cfg store.AppSettings) *pirpc.ProviderParams {
	temp := cfg.Temperature
	params := &pirpc.ProviderParams{Temperature: &temp}
	if cfg.Sampling == nil {
		return params
	}
	s := cfg.Sampling
	if s.TopP != nil {
		v := *s.TopP
		params.TopP = &v
	}
	if s.TopK != nil && *s.TopK > 0 {
		v := *s.TopK
		params.TopK = &v
	}
	if s.FrequencyPenalty != nil {
		v := *s.FrequencyPenalty
		params.FrequencyPenalty = &v
	}
	if s.PresencePenalty != nil {
		v := *s.PresencePenalty
		params.PresencePenalty = &v
	}
	if s.MaxTokens != nil {
		v := *s.MaxTokens
		params.MaxTokens = &v
	}
	if s.Seed != nil {
		v := *s.Seed
		params.Seed = &v
	}
	if len(s.Stop) > 0 {
		params.Stop = append([]string(nil), s.Stop...)
	}
	return params
}

var (
	allowedCompatAPIs = map[string]struct{}{
		pirpc.APIOpenAICompletions:    {},
		pirpc.APIOpenAIResponses:      {},
		pirpc.APIOpenAICodexResponses: {},
		pirpc.APIAnthropicMessages:    {},
		pirpc.APIGoogleGenerativeAI:   {},
		pirpc.APIMistralConversations: {},
		"unknown":                     {},
	}
	allowedCompatParams = map[string]struct{}{
		"temperature":       {},
		"top_p":             {},
		"top_k":             {},
		"frequency_penalty": {},
		"presence_penalty":  {},
		"max_tokens":        {},
		"stop":              {},
		"seed":              {},
		"reasoningEffort":   {},
		"thinkingConfig":    {},
		"providerParams":    {},
	}
	allowedCompatTargets = map[string]struct{}{
		"max_tokens":            {},
		"max_completion_tokens": {},
		"max_output_tokens":     {},
		"maxOutputTokens":       {},
		"maxTokens":             {},
		"stop_sequences":        {},
		"stopSequences":         {},
		"random_seed":           {},
		"randomSeed":            {},
	}
)

func sanitizeCompatOmitReason(reason string) string {
	r := strings.TrimSpace(reason)
	switch {
	case strings.Contains(r, "thinking.budget_tokens"):
		return "不超过思考预算"
	case strings.Contains(r, "thinking"):
		return "与原生思考冲突"
	case strings.Contains(r, "未知或未确认协议"):
		return "协议未确认"
	case strings.Contains(r, "模型声明不支持"):
		return "模型不支持"
	case strings.Contains(r, "缺少 config"):
		return "缺少配置段"
	default:
		return "协议不支持"
	}
}

// formatParamCompatTrace builds a closed-vocabulary, strictly sanitized
// non-prose TraceRecord from pirpc.ParamCompatNote entries for the current turn.
func formatParamCompatTrace(notes []pirpc.ParamCompatNote) (TraceRecord, bool) {
	if len(notes) == 0 {
		return TraceRecord{}, false
	}
	api := ""
	seen := make(map[string]struct{}, len(notes))
	items := make([]string, 0, len(notes))
	var mappedCount, omittedCount, clampedCount int
	for _, n := range notes {
		if len(items) >= 16 {
			break
		}
		param := strings.TrimSpace(n.Param)
		if _, ok := allowedCompatParams[param]; !ok {
			continue
		}
		noteAPI := pirpc.NormalizeAPI(n.API)
		if _, ok := allowedCompatAPIs[noteAPI]; !ok {
			noteAPI = "unknown"
		}
		if api == "" {
			api = noteAPI
		}
		target := strings.TrimSpace(n.Target)
		if _, ok := allowedCompatTargets[target]; !ok {
			target = ""
		}
		var item string
		switch strings.TrimSpace(n.Action) {
		case "mapped":
			if target != "" {
				item = param + " -> " + target + "（已映射）"
			} else {
				item = param + "（已映射）"
			}
			if _, dup := seen[item]; dup {
				continue
			}
			seen[item] = struct{}{}
			mappedCount++
		case "clamped":
			if target != "" {
				item = param + " -> " + target + "（已截断：超过模型上限）"
			} else {
				item = param + "（已截断：超过模型上限）"
			}
			if _, dup := seen[item]; dup {
				continue
			}
			seen[item] = struct{}{}
			clampedCount++
		case "omitted":
			item = param + "（已忽略：" + sanitizeCompatOmitReason(n.Reason) + "）"
			if _, dup := seen[item]; dup {
				continue
			}
			seen[item] = struct{}{}
			omittedCount++
		default:
			continue
		}
		items = append(items, item)
	}
	if len(items) == 0 {
		return TraceRecord{}, false
	}
	if api == "" {
		api = "unknown"
	}
	var summaryParts []string
	if mappedCount > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("映射 %d 项", mappedCount))
	}
	if omittedCount > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("忽略 %d 项", omittedCount))
	}
	if clampedCount > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("截断 %d 项", clampedCount))
	}
	tr := TraceRecord{
		ToolName: "protocol_param_compat",
		Title:    "协议参数兼容处理 · " + strings.Join(summaryParts, "，"),
		Detail:   api + "：" + strings.Join(items, "；"),
	}
	return tr.Public(), true
}
