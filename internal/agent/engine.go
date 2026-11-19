package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/gateway"
	"github.com/pi-tavern/pi-tavern/internal/lorevm"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

// StreamEvent represents an incremental SSE packet emitted to the workbench UI.
type StreamEvent struct {
	Type       string      `json:"type"`                 // "delta" | "tool_trace" | "vars_updated" | "usage" | "done" | "error"
	Delta      string      `json:"delta,omitempty"`      // streamed text chunk
	ToolName   string      `json:"toolName,omitempty"`   // "card_lore" | "update_vars" | "memory_store"
	ToolTitle  string      `json:"toolTitle,omitempty"`  // concise 1-line CC-Desktop pill label
	ToolDetail string      `json:"toolDetail,omitempty"` // expandable body
	VarsJSON   string      `json:"varsJson,omitempty"`   // updated session vars JSON
	Turn       *store.Turn `json:"turn,omitempty"`       // persisted assistant turn on "done"
	PromptToks int         `json:"promptTokens,omitempty"`
	CachedToks int         `json:"cachedTokens,omitempty"`
	CacheRatio float64     `json:"cacheRatio,omitempty"`
	Error      string      `json:"error,omitempty"`
}

// TraceRecord is stored inside Turn.StateJSON so collapsible CC-Desktop tool pills persist across reloads.
type TraceRecord struct {
	ToolName string `json:"toolName"`
	Title    string `json:"title"`
	Detail   string `json:"detail"`
}

type Engine struct {
	store      *store.Store
	httpClient *http.Client
}

func NewEngine(st *store.Store) *Engine {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = func(req *http.Request) (*neturl.URL, error) {
		h := req.URL.Hostname()
		if h == "127.0.0.1" || h == "localhost" || h == "::1" {
			return nil, nil
		}
		return http.ProxyFromEnvironment(req)
	}
	return &Engine{
		store: st,
		httpClient: &http.Client{
			Timeout:   240 * time.Second,
			Transport: tr,
		},
	}
}

type chatMsg struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

type toolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function toolFunction `json:"function"`
}

type toolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

var htmlStripPattern = regexp.MustCompile("(?is)```html[ \\t]*\\r?\\n?[\\s\\S]*?```|<!doctype\\s+html\\b[^>]*>[\\s\\S]*?</html\\s*>")

// RunTurn executes a full Agent turn (up to 4 tool hops + streaming prose) and saves/swipes the final assistant Turn.
func (e *Engine) RunTurn(ctx context.Context, sessionID string, modelOverride string, regenerate bool, emit func(StreamEvent)) error {
	sess, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("加载会话失败: %w", err)
	}
	cardPath, err := e.store.GetCardPath(ctx, sess.CardID)
	if err != nil {
		return fmt.Errorf("未找到角色卡路径: %w", err)
	}
	parsedCard, err := card.ParseFile(cardPath)
	if err != nil {
		return fmt.Errorf("解析角色卡失败: %w", err)
	}
	parsedCard.Summary.ID = sess.CardID

	cfg, err := e.store.GetSettings(ctx, true)
	if err != nil {
		return fmt.Errorf("读取设置失败: %w", err)
	}
	model := strings.TrimSpace(modelOverride)
	if model == "" || model == "default" {
		model = strings.TrimSpace(cfg.DefaultModel)
	}
	if model == "" {
		model = "gemini-4-carbon"
	}
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return errors.New("尚未配置模型接口地址，请点击左下角「设置」选择预设或填入接口")
	}

	turns, err := e.store.ListTurns(ctx, sessionID)
	if err != nil {
		return err
	}
	promptTurns := turns
	if regenerate && len(promptTurns) > 1 && promptTurns[len(promptTurns)-1].Role == "assistant" {
		promptTurns = promptTurns[:len(promptTurns)-1]
	}
	lastUserMsg := ""
	for i := len(promptTurns) - 1; i >= 0; i-- {
		if promptTurns[i].Role == "user" {
			lastUserMsg = promptTurns[i].Content
			break
		}
	}

	sysPrompt := buildStableSystemPrompt(parsedCard, cfg, sess.VarsJSON, lastUserMsg)
	if cfg.EnableZhuyinCodec {
		sysPrompt = gateway.EncodeNaturalText(sysPrompt)
	}

	msgs := make([]chatMsg, 0, len(promptTurns)+4)
	msgs = append(msgs, chatMsg{Role: "system", Content: sysPrompt})
	for _, t := range promptTurns {
		cleaned := cleanTurnForPrompt(t.Content, parsedCard.RegexScripts, cfg.UserName, parsedCard.Summary.Name)
		if strings.TrimSpace(cleaned) == "" {
			continue
		}
		if cfg.EnableZhuyinCodec {
			cleaned = gateway.EncodeNaturalText(cleaned)
		}
		role := t.Role
		if role != "user" && role != "assistant" {
			role = "user"
		}
		msgs = append(msgs, chatMsg{Role: role, Content: cleaned})
	}

	var (
		traces       []TraceRecord
		finalBuilder strings.Builder
		currVarsJSON = sess.VarsJSON
		useTools     = true
	)

	for step := 0; step < 4; step++ {
		var decoder *gateway.StreamDecoder
		if cfg.EnableZhuyinCodec {
			decoder = gateway.NewStreamDecoder()
		}

		onTextDelta := func(rawDelta string) {
			chunk := rawDelta
			if decoder != nil {
				chunk = decoder.Push(rawDelta)
			}
			if chunk != "" {
				finalBuilder.WriteString(chunk)
				emit(StreamEvent{Type: "delta", Delta: chunk})
			}
		}

		var (
			calls     []toolCall
			promptTok int
			cachedTok int
			callErr   error
		)

		if strings.EqualFold(cfg.ProviderType, "gemini") {
			calls, promptTok, cachedTok, callErr = e.streamGeminiOnce(ctx, cfg, model, msgs, useTools, onTextDelta)
		} else {
			calls, promptTok, cachedTok, callErr = e.streamOpenAIOnce(ctx, cfg, model, msgs, useTools, onTextDelta)
			// If an OpenAI Responses-only model (e.g. gpt-6.2-astra) requires /v1/responses for function tools, switch to /responses automatically!
			if callErr != nil && useTools && finalBuilder.Len() == 0 && strings.Contains(strings.ToLower(callErr.Error()), "/v1/responses") {
				calls, promptTok, cachedTok, callErr = e.streamOpenAIResponsesOnce(ctx, cfg, model, msgs, true, onTextDelta)
			}
			// Graceful fallback if an upstream OpenAI-compatible channel does not support tools at all
			if callErr != nil && useTools && step == 0 && finalBuilder.Len() == 0 && isToolUnsupportedErr(callErr) {
				useTools = false
				calls, promptTok, cachedTok, callErr = e.streamOpenAIOnce(ctx, cfg, model, msgs, false, onTextDelta)
			}
		}

		if decoder != nil {
			if tail := decoder.Flush(); tail != "" {
				finalBuilder.WriteString(tail)
				emit(StreamEvent{Type: "delta", Delta: tail})
			}
		}

		if callErr != nil {
			return callErr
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

		if len(calls) == 0 {
			break
		}

		// Append assistant tool_calls turn and execute each tool natively in Go
		msgs = append(msgs, chatMsg{
			Role:      "assistant",
			Content:   finalBuilder.String(),
			ToolCalls: calls,
		})
		for _, tc := range calls {
			resText, trace, nextVars := e.executeTool(ctx, sess.ID, sess.CardID, parsedCard, currVarsJSON, lastUserMsg, cfg.UserName, tc)
			if nextVars != "" && nextVars != currVarsJSON {
				currVarsJSON = nextVars
				emit(StreamEvent{Type: "vars_updated", VarsJSON: currVarsJSON})
			}
			traces = append(traces, trace)
			emit(StreamEvent{
				Type:       "tool_trace",
				ToolName:   trace.ToolName,
				ToolTitle:  trace.Title,
				ToolDetail: trace.Detail,
			})
			outForModel := resText
			if cfg.EnableZhuyinCodec {
				outForModel = gateway.EncodeNaturalText(outForModel)
			}
			msgs = append(msgs, chatMsg{
				Role:       "tool",
				ToolCallID: tc.ID,
				Name:       tc.Function.Name,
				Content:    outForModel,
			})
		}
	}

	finalText := strings.TrimSpace(finalBuilder.String())
	if finalText == "" && len(traces) > 0 {
		finalText = "（已完成世界书与状态更新）"
	}
	if finalText == "" {
		return errors.New("上游返回了空响应（未生成正文）")
	}

	// Auto-settle legacy MVU <UpdateVariable> blocks if emitted by card instructions
	if strings.Contains(strings.ToLower(finalText), "<updatevariable") {
		var currMap map[string]any
		_ = json.Unmarshal([]byte(currVarsJSON), &currMap)
		if nextMap, changed := lorevm.ApplyUpdateVariableBlocks(finalText, currMap); changed {
			if nextBytes, err := json.Marshal(nextMap); err == nil {
				currVarsJSON = string(nextBytes)
				_ = e.store.UpdateSessionVars(ctx, sessionID, currVarsJSON)
				emit(StreamEvent{Type: "vars_updated", VarsJSON: currVarsJSON})
				pretty, _ := json.MarshalIndent(nextMap, "", "  ")
				tr := TraceRecord{
					ToolName: "mvu_settle",
					Title:    "MVU 脚本变量自动结算",
					Detail:   string(pretty),
				}
				traces = append(traces, tr)
				emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
			}
		}
	}

	var tracesRaw json.RawMessage
	if len(traces) > 0 {
		tracesRaw, _ = json.Marshal(traces)
	}

	var saved *store.Turn
	if regenerate {
		saved, err = e.store.AppendTurnSwipe(ctx, sessionID, finalText, tracesRaw)
	} else {
		stateStr := ""
		if len(tracesRaw) > 0 {
			if b, err := json.Marshal(store.TurnState{Traces: tracesRaw}); err == nil {
				stateStr = string(b)
			}
		}
		saved, err = e.store.AppendTurn(ctx, sessionID, "assistant", finalText, stateStr)
	}
	if err != nil {
		return err
	}
	emit(StreamEvent{Type: "done", Turn: saved})
	return nil
}

// FetchModels queries /models (OpenAI) or /v1beta/models (Gemini) so users never have to hand-type model IDs.
func (e *Engine) FetchModels(ctx context.Context, cfg store.AppSettings) ([]string, error) {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, errors.New("接口地址为空")
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if strings.EqualFold(cfg.ProviderType, "gemini") {
		url := base
		if !strings.Contains(url, "/v1beta") {
			url += "/v1beta"
		}
		url += "/models"
		if cfg.APIKey != "" {
			url += "?key=" + cfg.APIKey
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		if cfg.APIKey != "" {
			req.Header.Set("x-goog-api-key", cfg.APIKey)
			req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
		}
		resp, err := e.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
		}
		var body struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return nil, err
		}
		out := make([]string, 0, len(body.Models))
		for _, m := range body.Models {
			id := strings.TrimPrefix(m.Name, "models/")
			if id != "" {
				out = append(out, id)
			}
		}
		sort.Strings(out)
		return out, nil
	}

	url := base + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(body.Data))
	for _, m := range body.Data {
		if m.ID != "" {
			out = append(out, m.ID)
		}
	}
	sort.Strings(out)
	return out, nil
}

func buildStableSystemPrompt(pc *card.ParsedCard, cfg store.AppSettings, varsJSON string, lastUserMsg string) string {
	charName := pc.Summary.Name
	userName := strings.TrimSpace(cfg.UserName)
	if userName == "" {
		userName = "Player"
	}
	rep := func(s string) string {
		s = strings.ReplaceAll(s, "{{char}}", charName)
		s = strings.ReplaceAll(s, "<char>", charName)
		s = strings.ReplaceAll(s, "{{user}}", userName)
		s = strings.ReplaceAll(s, "<user>", userName)
		return strings.TrimSpace(s)
	}

	var varsMap map[string]any
	_ = json.Unmarshal([]byte(varsJSON), &varsMap)
	evalCtx := lorevm.EvalContext{
		Vars:            varsMap,
		LastUserMessage: lastUserMsg,
		UserName:        userName,
		CharName:        charName,
	}

	var b strings.Builder
	b.WriteString("[PI_TAVERN_CARD_MODE]\n")
	if sp := rep(pc.SystemPrompt); sp != "" {
		b.WriteString(sp)
		b.WriteString("\n\n")
	} else {
		fmt.Fprintf(&b, "你正在扮演角色「%s」，与玩家「%s」进行沉浸式互动叙事。请严格保持角色性格、口吻与世界观设定，切勿跳出角色解释规则。\n\n", charName, userName)
	}
	if style := rep(cfg.StylePrompt); style != "" {
		fmt.Fprintf(&b, "<writing_style_preset>\n%s\n</writing_style_preset>\n\n", style)
	}

	if d := rep(pc.Description); d != "" {
		fmt.Fprintf(&b, "<character_description name=%q>\n%s\n</character_description>\n\n", charName, d)
	}
	if p := rep(pc.Personality); p != "" {
		fmt.Fprintf(&b, "<personality>\n%s\n</personality>\n\n", p)
	}
	if sc := rep(pc.Scenario); sc != "" {
		fmt.Fprintf(&b, "<scenario>\n%s\n</scenario>\n\n", sc)
	}
	if up := strings.TrimSpace(cfg.UserPersona); up != "" {
		fmt.Fprintf(&b, "<player_persona name=%q>\n%s\n</player_persona>\n\n", userName, rep(up))
	}

	// Constant (blue-light) lore pinned in stable top prefix for 98% KV cache hit rate!
	// Oversized EJS/script entries above budget are indexed as titles so `card_lore` can fetch them on demand without 400k-token explosion.
	maxChars := cfg.ConstantLoreMaxChars
	if maxChars <= 0 {
		maxChars = 24000
	}
	used := 0
	var pinned []string
	var deferredTitles []string
	for _, entry := range pc.LoreEntries {
		if !entry.Enabled || !entry.Constant {
			continue
		}
		rawEntry := rep(entry.Content)
		var clean string
		if lorevm.HasEJS(rawEntry) {
			if rendered, err := lorevm.EvalEJS(rawEntry, evalCtx); err == nil {
				clean = strings.TrimSpace(rendered)
			} else {
				clean = stripEJSPrivateNoise(rawEntry)
			}
		} else {
			clean = rawEntry
		}
		if clean == "" {
			continue
		}
		if used+len([]rune(clean)) <= maxChars {
			title := entry.Comment
			if title == "" {
				title = "设定"
			}
			pinned = append(pinned, fmt.Sprintf("### %s\n%s", title, clean))
			used += len([]rune(clean))
		} else if entry.Comment != "" {
			deferredTitles = append(deferredTitles, entry.Comment)
		}
	}
	if len(pinned) > 0 {
		b.WriteString("<worldbook_constant>\n")
		b.WriteString(strings.Join(pinned, "\n\n"))
		b.WriteString("\n</worldbook_constant>\n\n")
	}
	if len(deferredTitles) > 0 || len(pc.LoreEntries) > len(pinned) {
		fmt.Fprintf(&b, "<agent_tools_guide>\n当前角色卡包含 %d 条世界书词条", len(pc.LoreEntries))
		if len(deferredTitles) > 0 {
			fmt.Fprintf(&b, "（大型设定如：%s 已转入按需检索库）", strings.Join(deferredTitles[:min(10, len(deferredTitles))], "、"))
		}
		b.WriteString("。遇到地名、人物、势力、规则或历史回忆时，请先调用 `card_lore` 检索设定；当剧情导致角色好感、物品、金钱、状态数值变化时，调用 `update_vars` 结构化更新变量；重要事件用 `memory_store` 记录。\n</agent_tools_guide>\n\n")
	}

	if phi := rep(pc.PostHistoryInstr); phi != "" {
		fmt.Fprintf(&b, "<author_note>\n%s\n</author_note>\n", phi)
	}
	_ = varsJSON // Session dynamic vars are read/updated via update_vars without mutating top prefix!
	return strings.TrimSpace(b.String())
}

var ejsBlockPattern = regexp.MustCompile(`(?s)<%[_=-]?.*?[-_]?%>`)

func stripEJSPrivateNoise(s string) string {
	if strings.HasPrefix(strings.TrimSpace(s), "@@private") && !strings.Contains(s, "<entry_") {
		// Pure helper library entry with zero prose
		cleaned := strings.TrimSpace(ejsBlockPattern.ReplaceAllString(strings.TrimPrefix(strings.TrimSpace(s), "@@private"), ""))
		if len([]rune(cleaned)) < 20 {
			return ""
		}
		return cleaned
	}
	s = strings.TrimPrefix(strings.TrimSpace(s), "@@private")
	cleaned := strings.TrimSpace(ejsBlockPattern.ReplaceAllString(s, ""))
	return cleaned
}

func cleanTurnForPrompt(raw string, rules []card.RegexRule, userName, charName string) string {
	text := raw
	for _, r := range rules {
		if r.Disabled || !r.PromptOnly || r.FindRegex == "" {
			continue
		}
		if re, ok := compileTavernRegex(r.FindRegex); ok {
			text = re.ReplaceAllString(text, r.ReplaceString)
		}
	}
	text = htmlStripPattern.ReplaceAllString(text, "")
	text = strings.ReplaceAll(text, "{{user}}", userName)
	text = strings.ReplaceAll(text, "{{char}}", charName)
	return strings.TrimSpace(text)
}

func compileTavernRegex(expr string) (*regexp.Regexp, bool) {
	raw := strings.TrimSpace(expr)
	flags := ""
	pattern := raw
	if strings.HasPrefix(raw, "/") {
		last := strings.LastIndex(raw, "/")
		if last <= 0 {
			return nil, false
		}
		pattern = raw[1:last]
		rawFlags := raw[last+1:]
		if strings.Contains(rawFlags, "i") {
			flags += "i"
		}
		if strings.Contains(rawFlags, "m") {
			flags += "m"
		}
		if strings.Contains(rawFlags, "s") {
			flags += "s"
		}
	}
	if flags != "" {
		pattern = "(?" + flags + ")" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, false
	}
	return re, true
}

func (e *Engine) executeTool(ctx context.Context, sessionID, cardID string, pc *card.ParsedCard, currVarsJSON, lastUserMsg, userName string, tc toolCall) (string, TraceRecord, string) {
	name := tc.Function.Name
	switch name {
	case "card_lore":
		var args struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		q := strings.ToLower(strings.TrimSpace(args.Query))
		terms := strings.FieldsFunc(q, func(r rune) bool {
			return r == ' ' || r == ',' || r == '，' || r == '、' || r == '/'
		})
		if len(terms) == 0 && q != "" {
			terms = []string{q}
		}

		type scored struct {
			e     card.LoreEntrySummary
			score int
		}
		var hits []scored
		for _, entry := range pc.LoreEntries {
			if !entry.Enabled {
				continue
			}
			sc := 0
			titleLow := strings.ToLower(entry.Comment)
			contentLow := strings.ToLower(entry.Content)
			for _, t := range terms {
				if t == "" {
					continue
				}
				if strings.Contains(titleLow, t) {
					sc += 5
				}
				for _, k := range entry.Keys {
					if strings.Contains(strings.ToLower(k), t) || strings.Contains(t, strings.ToLower(k)) {
						sc += 6
					}
				}
				if strings.Contains(contentLow, t) {
					sc += 2
				}
			}
			if sc > 0 {
				hits = append(hits, scored{e: entry, score: sc})
			}
		}
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
		if len(hits) > 5 {
			hits = hits[:5]
		}
		if len(hits) == 0 {
			return "未命中相关世界书词条。", TraceRecord{
				ToolName: "card_lore",
				Title:    fmt.Sprintf("查阅世界书 · %s（0 命中）", args.Query),
				Detail:   "未检索到匹配词条",
			}, ""
		}
		var varsMap map[string]any
		_ = json.Unmarshal([]byte(currVarsJSON), &varsMap)
		evalCtx := lorevm.EvalContext{
			Vars:            varsMap,
			LastUserMessage: lastUserMsg,
			UserName:        userName,
			CharName:        pc.Summary.Name,
		}
		var sb strings.Builder
		var names []string
		for _, h := range hits {
			title := h.e.Comment
			if title == "" {
				title = fmt.Sprintf("#%v", h.e.UID)
			}
			names = append(names, title)
			var body string
			if lorevm.HasEJS(h.e.Content) {
				if rendered, err := lorevm.EvalEJS(h.e.Content, evalCtx); err == nil {
					body = rendered
				} else {
					body = stripEJSPrivateNoise(h.e.Content)
				}
			} else {
				body = h.e.Content
			}
			if body == "" {
				body = h.e.Preview
			}
			runes := []rune(body)
			if len(runes) > 2800 {
				body = string(runes[:2800]) + "…"
			}
			fmt.Fprintf(&sb, "【%s】\n%s\n\n", title, body)
		}
		res := strings.TrimSpace(sb.String())
		return res, TraceRecord{
			ToolName: "card_lore",
			Title:    fmt.Sprintf("查阅世界书 · %s（命中 %d 条：%s）", args.Query, len(hits), strings.Join(names, "、")),
			Detail:   res,
		}, ""

	case "update_vars":
		var args struct {
			Patch map[string]any `json:"patch"`
		}
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		var base map[string]any
		if err := json.Unmarshal([]byte(currVarsJSON), &base); err != nil || base == nil {
			base = make(map[string]any)
		}
		deepMerge(base, args.Patch)
		nextBytes, _ := json.Marshal(base)
		nextStr := string(nextBytes)
		_ = e.store.UpdateSessionVars(ctx, sessionID, nextStr)
		patchPretty, _ := json.MarshalIndent(args.Patch, "", "  ")
		keys := make([]string, 0, len(args.Patch))
		for k := range args.Patch {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return "当前最新会话变量: " + nextStr, TraceRecord{
			ToolName: "update_vars",
			Title:    fmt.Sprintf("更新状态变量 · %s", strings.Join(keys, ", ")),
			Detail:   string(patchPretty),
		}, nextStr

	case "memory_store":
		var args struct {
			Action   string `json:"action"`
			Query    string `json:"query"`
			Category string `json:"category"`
			Content  string `json:"content"`
		}
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		if strings.EqualFold(args.Action, "save") && strings.TrimSpace(args.Content) != "" {
			item, err := e.store.AddMemory(ctx, cardID, args.Category, strings.TrimSpace(args.Content))
			if err != nil {
				return "保存记忆失败: " + err.Error(), TraceRecord{ToolName: "memory_store", Title: "保存记忆失败", Detail: err.Error()}, ""
			}
			return fmt.Sprintf("已记录长期记忆 #%d", item.ID), TraceRecord{
				ToolName: "memory_store",
				Title:    fmt.Sprintf("写入长期记忆 #%d", item.ID),
				Detail:   item.Content,
			}, ""
		}
		items, _ := e.store.SearchMemories(ctx, cardID, args.Query, 8)
		if len(items) == 0 {
			return "暂无匹配的长期记忆。", TraceRecord{
				ToolName: "memory_store",
				Title:    "检索长期记忆（0 条）",
				Detail:   args.Query,
			}, ""
		}
		var sb strings.Builder
		for _, m := range items {
			fmt.Fprintf(&sb, "- [#%d %s] %s\n", m.ID, m.Category, m.Content)
		}
		out := strings.TrimSpace(sb.String())
		return out, TraceRecord{
			ToolName: "memory_store",
			Title:    fmt.Sprintf("检索长期记忆 · 命中 %d 条", len(items)),
			Detail:   out,
		}, ""
	}

	return "未知工具: " + name, TraceRecord{ToolName: name, Title: "调用工具 · " + name, Detail: tc.Function.Arguments}, ""
}

func deepMerge(dst, src map[string]any) {
	for k, v := range src {
		if v == nil {
			delete(dst, k)
			continue
		}
		if subSrc, ok := v.(map[string]any); ok {
			if subDst, ok2 := dst[k].(map[string]any); ok2 {
				deepMerge(subDst, subSrc)
				continue
			}
		}
		dst[k] = v
	}
}

func openAIToolDefs() []map[string]any {
	return []map[string]any{
		{
			"type": "function",
			"function": map[string]any{
				"name":        "card_lore",
				"description": "按关键词检索当前角色卡的世界书（设定、地点、人物、技能、势力、规则）。",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{"type": "string", "description": "检索关键词，多个词可用空格分隔"},
					},
					"required": []string{"query"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "update_vars",
				"description": "结构化增量更新当前会话的状态栏变量（如好感度、金钱、生命值、位置、物品清单），无需在正文手写变量代码。",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"patch": map[string]any{"type": "object", "description": "要合并更新的键值对象（设为 null 表示删除该键）"},
					},
					"required": []string{"patch"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "memory_store",
				"description": "检索或保存跨回合的重要剧情记忆与事实约定。",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"action":   map[string]any{"type": "string", "enum": []string{"search", "save"}},
						"query":    map[string]any{"type": "string", "description": "search 时的查询词"},
						"category": map[string]any{"type": "string", "description": "save 时的分类，如 promise / event / fact"},
						"content":  map[string]any{"type": "string", "description": "save 时要记住的一句话事实"},
					},
					"required": []string{"action"},
				},
			},
		},
	}
}

func (e *Engine) streamOpenAIOnce(
	ctx context.Context,
	cfg store.AppSettings,
	model string,
	msgs []chatMsg,
	useTools bool,
	onDelta func(string),
) ([]toolCall, int, int, error) {
	url := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/") + "/chat/completions"
	payload := map[string]any{
		"model":          model,
		"messages":       msgs,
		"stream":         true,
		"temperature":    cfg.Temperature,
		"stream_options": map[string]any{"include_usage": true},
	}
	if useTools {
		payload["tools"] = openAIToolDefs()
	}

	rawBody, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(rawBody))
	if err != nil {
		return nil, 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, 0, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		errBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, 0, 0, fmt.Errorf("上游 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBytes)))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.Contains(ct, "event-stream") {
		// Non-SSE JSON fallback
		var single struct {
			Choices []struct {
				Message struct {
					Content   string     `json:"content"`
					ToolCalls []toolCall `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
			Usage struct {
				PromptTokens        int `json:"prompt_tokens"`
				PromptTokensDetails struct {
					CachedTokens int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&single); err != nil {
			return nil, 0, 0, err
		}
		if len(single.Choices) > 0 {
			if single.Choices[0].Message.Content != "" {
				onDelta(single.Choices[0].Message.Content)
			}
			return single.Choices[0].Message.ToolCalls, single.Usage.PromptTokens, single.Usage.PromptTokensDetails.CachedTokens, nil
		}
		return nil, 0, 0, nil
	}

	type partialCall struct {
		id   string
		name string
		args strings.Builder
	}
	callMap := make(map[int]*partialCall)
	var promptTok, cachedTok int

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		dataStr := strings.TrimSpace(line[5:])
		if dataStr == "" || dataStr == "[DONE]" {
			if dataStr == "[DONE]" {
				break
			}
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens        int `json:"prompt_tokens"`
				CachedTokens        int `json:"cached_tokens"`
				PromptTokensDetails struct {
					CachedTokens int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(dataStr), &chunk) != nil {
			continue
		}
		if chunk.Usage != nil && chunk.Usage.PromptTokens > 0 {
			promptTok = chunk.Usage.PromptTokens
			cachedTok = chunk.Usage.PromptTokensDetails.CachedTokens
			if cachedTok == 0 {
				cachedTok = chunk.Usage.CachedTokens
			}
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		d := chunk.Choices[0].Delta
		if d.Content != "" {
			onDelta(d.Content)
		}
		for _, tc := range d.ToolCalls {
			pc, ok := callMap[tc.Index]
			if !ok {
				pc = &partialCall{}
				callMap[tc.Index] = pc
			}
			if tc.ID != "" {
				pc.id = tc.ID
			}
			if tc.Function.Name != "" {
				pc.name += tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				pc.args.WriteString(tc.Function.Arguments)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, promptTok, cachedTok, err
	}

	indices := make([]int, 0, len(callMap))
	for idx := range callMap {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	outCalls := make([]toolCall, 0, len(indices))
	for i, idx := range indices {
		c := callMap[idx]
		if c.name == "" {
			continue
		}
		id := c.id
		if id == "" {
			id = fmt.Sprintf("call_%d", i+1)
		}
		outCalls = append(outCalls, toolCall{
			ID:   id,
			Type: "function",
			Function: toolFunction{
				Name:      c.name,
				Arguments: c.args.String(),
			},
		})
	}
	return outCalls, promptTok, cachedTok, nil
}

func (e *Engine) streamGeminiOnce(
	ctx context.Context,
	cfg store.AppSettings,
	model string,
	msgs []chatMsg,
	useTools bool,
	onDelta func(string),
) ([]toolCall, int, int, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if !strings.Contains(base, "/v1beta") {
		base += "/v1beta"
	}
	url := fmt.Sprintf("%s/models/%s:streamGenerateContent?alt=sse", base, neturl.PathEscape(model))

	var sysText string
	contents := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case "system":
			sysText = m.Content
		case "user":
			contents = append(contents, map[string]any{
				"role":  "user",
				"parts": []map[string]any{{"text": m.Content}},
			})
		case "assistant":
			parts := make([]map[string]any, 0, 1+len(m.ToolCalls))
			if m.Content != "" {
				parts = append(parts, map[string]any{"text": m.Content})
			}
			for _, tc := range m.ToolCalls {
				var argObj map[string]any
				_ = json.Unmarshal([]byte(tc.Function.Arguments), &argObj)
				if argObj == nil {
					argObj = map[string]any{}
				}
				parts = append(parts, map[string]any{
					"functionCall": map[string]any{
						"name": tc.Function.Name,
						"args": argObj,
					},
				})
			}
			if len(parts) > 0 {
				contents = append(contents, map[string]any{"role": "model", "parts": parts})
			}
		case "tool":
			contents = append(contents, map[string]any{
				"role": "user",
				"parts": []map[string]any{{
					"functionResponse": map[string]any{
						"name":     m.Name,
						"response": map[string]any{"result": m.Content},
					},
				}},
			})
		}
	}

	payload := map[string]any{
		"contents": contents,
		"generationConfig": map[string]any{
			"temperature": cfg.Temperature,
		},
	}
	if sysText != "" {
		payload["systemInstruction"] = map[string]any{
			"parts": []map[string]any{{"text": sysText}},
		}
	}
	if useTools {
		decls := make([]map[string]any, 0, 3)
		for _, td := range openAIToolDefs() {
			fn := td["function"].(map[string]any)
			decls = append(decls, fn)
		}
		payload["tools"] = []map[string]any{{"functionDeclarations": decls}}
	}

	rawBody, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(rawBody))
	if err != nil {
		return nil, 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.APIKey != "" {
		req.Header.Set("x-goog-api-key", cfg.APIKey)
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, 0, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		errBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, 0, 0, fmt.Errorf("Gemini HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBytes)))
	}

	var (
		outCalls             []toolCall
		promptTok, cachedTok int
	)
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		dataStr := strings.TrimSpace(line[5:])
		if dataStr == "" || dataStr == "[DONE]" {
			continue
		}
		var pkt struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text         string `json:"text"`
						Thought      bool   `json:"thought"`
						FunctionCall *struct {
							Name string          `json:"name"`
							Args json.RawMessage `json:"args"`
						} `json:"functionCall"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
			UsageMetadata *struct {
				PromptTokenCount        int `json:"promptTokenCount"`
				CachedContentTokenCount int `json:"cachedContentTokenCount"`
			} `json:"usageMetadata"`
		}
		if json.Unmarshal([]byte(dataStr), &pkt) != nil {
			continue
		}
		if pkt.UsageMetadata != nil && pkt.UsageMetadata.PromptTokenCount > 0 {
			promptTok = pkt.UsageMetadata.PromptTokenCount
			cachedTok = pkt.UsageMetadata.CachedContentTokenCount
		}
		if len(pkt.Candidates) == 0 {
			continue
		}
		for _, p := range pkt.Candidates[0].Content.Parts {
			if p.Thought {
				continue
			}
			if p.Text != "" {
				onDelta(p.Text)
			}
			if p.FunctionCall != nil && p.FunctionCall.Name != "" {
				outCalls = append(outCalls, toolCall{
					ID:   fmt.Sprintf("gem_call_%d", len(outCalls)+1),
					Type: "function",
					Function: toolFunction{
						Name:      p.FunctionCall.Name,
						Arguments: string(p.FunctionCall.Args),
					},
				})
			}
		}
	}
	return outCalls, promptTok, cachedTok, scanner.Err()
}

func (e *Engine) streamOpenAIResponsesOnce(
	ctx context.Context,
	cfg store.AppSettings,
	model string,
	msgs []chatMsg,
	useTools bool,
	onDelta func(string),
) ([]toolCall, int, int, error) {
	url := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/") + "/responses"
	var instructions string
	input := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case "system":
			instructions = m.Content
		case "user":
			input = append(input, map[string]any{"role": "user", "content": m.Content})
		case "assistant":
			if m.Content != "" {
				input = append(input, map[string]any{"role": "assistant", "content": m.Content})
			}
			for _, tc := range m.ToolCalls {
				input = append(input, map[string]any{
					"type":      "function_call",
					"call_id":   tc.ID,
					"name":      tc.Function.Name,
					"arguments": tc.Function.Arguments,
				})
			}
		case "tool":
			input = append(input, map[string]any{
				"type":    "function_call_output",
				"call_id": m.ToolCallID,
				"output":  m.Content,
			})
		}
	}

	payload := map[string]any{
		"model":  model,
		"input":  input,
		"stream": true,
	}
	if instructions != "" {
		payload["instructions"] = instructions
	}
	if useTools {
		rTools := make([]map[string]any, 0, 3)
		for _, td := range openAIToolDefs() {
			fn := td["function"].(map[string]any)
			rTools = append(rTools, map[string]any{
				"type":        "function",
				"name":        fn["name"],
				"description": fn["description"],
				"parameters":  fn["parameters"],
			})
		}
		payload["tools"] = rTools
	}

	rawBody, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(rawBody))
	if err != nil {
		return nil, 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, 0, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		errBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, 0, 0, fmt.Errorf("Responses HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBytes)))
	}

	var (
		outCalls             []toolCall
		promptTok, cachedTok int
	)
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		dataStr := strings.TrimSpace(line[5:])
		if dataStr == "" || dataStr == "[DONE]" {
			continue
		}
		var ev struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
			Item  *struct {
				Type      string `json:"type"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"item"`
			Response *struct {
				Usage *struct {
					InputTokens        int `json:"input_tokens"`
					InputTokensDetails struct {
						CachedTokens int `json:"cached_tokens"`
					} `json:"input_tokens_details"`
				} `json:"usage"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(dataStr), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "response.output_text.delta":
			if ev.Delta != "" {
				onDelta(ev.Delta)
			}
		case "response.output_item.done":
			if ev.Item != nil && ev.Item.Type == "function_call" && ev.Item.Name != "" {
				cid := ev.Item.CallID
				if cid == "" {
					cid = fmt.Sprintf("resp_call_%d", len(outCalls)+1)
				}
				outCalls = append(outCalls, toolCall{
					ID:   cid,
					Type: "function",
					Function: toolFunction{
						Name:      ev.Item.Name,
						Arguments: ev.Item.Arguments,
					},
				})
			}
		case "response.completed":
			if ev.Response != nil && ev.Response.Usage != nil {
				promptTok = ev.Response.Usage.InputTokens
				cachedTok = ev.Response.Usage.InputTokensDetails.CachedTokens
			}
		}
	}
	return outCalls, promptTok, cachedTok, scanner.Err()
}

func isToolUnsupportedErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "http 400") && (strings.Contains(msg, "tool") || strings.Contains(msg, "function"))
}
