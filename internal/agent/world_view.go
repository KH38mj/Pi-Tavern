package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

// TurnView binds one turn to an audience. Strict=false keeps legacy full-context
// assembly; Strict=true derives every model-facing surface from one frozen view.
// Tools remain disabled by default under Strict=true unless AllowRetrieval is
// explicitly opted in.
type TurnView struct {
	Present        []string
	Strict         bool
	AllowRetrieval bool
}

type turnViewKey struct{}

// WithTurnView attaches the turn audience to ctx for RunTurn.
func WithTurnView(ctx context.Context, view TurnView) context.Context {
	view.Present = append([]string(nil), view.Present...)
	return context.WithValue(ctx, turnViewKey{}, view)
}

func turnViewFromContext(ctx context.Context) TurnView {
	view, _ := ctx.Value(turnViewKey{}).(TurnView)
	return view
}

// strictTurnView is the trusted host snapshot verified again before any send.
type strictTurnView struct {
	viewID       string
	anchor       store.WorldAnchor
	present      []string
	knowledge    world.Knowledge
	allowedTools []string
	block        string
}

type strictTurnViewKey struct{}

func withStrictTurnView(ctx context.Context, view *strictTurnView) context.Context {
	return context.WithValue(ctx, strictTurnViewKey{}, view)
}

func strictTurnViewFromContext(ctx context.Context) *strictTurnView {
	view, _ := ctx.Value(strictTurnViewKey{}).(*strictTurnView)
	return view
}

// prepareStrictTurnView fails closed before any model input is assembled. A
// missing world anchor or malformed presence never falls back to omniscience.
func prepareStrictTurnView(ctx context.Context, st *store.Store, sessionID string, view TurnView) (*strictTurnView, error) {
	worldView, err := st.WorldView(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("严格视角读取世界锚点失败: %w", err)
	}
	anchor := worldView.WorldAnchor
	if anchor.SessionID != sessionID || anchor.TurnID == 0 || anchor.Head == "" || anchor.CandidateID == "" {
		return nil, errors.New("严格视角缺少有效世界锚点")
	}
	viewID, err := world.ViewID(sessionID, anchor.Head, anchor.CandidateID, anchor.SelectionEpoch, anchor.Version, view.Present)
	if err != nil {
		return nil, fmt.Errorf("严格视角在场者集合无效: %w", err)
	}
	knowledge, err := st.WorldKnowledge(ctx, anchor, worldView.Minute, view.Present)
	if err != nil {
		return nil, fmt.Errorf("严格视角读取知情范围失败: %w", err)
	}
	var allowedTools []string
	if view.AllowRetrieval {
		allowedTools = toolcontract.StrictViewToolNames()
	}
	return &strictTurnView{
		viewID:       viewID,
		anchor:       anchor,
		present:      append([]string(nil), view.Present...),
		knowledge:    knowledge,
		allowedTools: allowedTools,
		block:        formatWorldViewBlock(viewID, worldView, knowledge),
	}, nil
}

func (v *strictTurnView) systemPrompt() string {
	if v != nil && len(v.allowedTools) > 0 {
		return strictViewRetrievalSystemPrompt
	}
	return strictViewSystemPrompt
}

// verify aborts a turn whose world anchor moved after assembly (stale view).
func (v *strictTurnView) verify(ctx context.Context, st *store.Store, sessionID string) error {
	if v == nil {
		return nil
	}
	current, err := st.WorldView(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("严格视角核对世界锚点失败: %w", err)
	}
	if current.WorldAnchor != v.anchor {
		return errors.New("严格视角世界锚点已变化，已中止请求")
	}
	return nil
}

// strictViewSystemPrompt is the default host instruction for a strict turn
// (tools disabled). Card lore, presets, history and regex scripts never enter it.
const strictViewSystemPrompt = "[PI_TAVERN_STRICT_VIEW]\n" +
	"你正在严格视角模式下回应。只有本回合 <world_view> 里的状态、事实与台词具有权威性；请只依据这些信息与当前用户消息作答，不要假设或引用本回合未提供的信息。"

// strictViewRetrievalSystemPrompt is used only when a strict turn explicitly
// opts into host-enforced read-only retrieval tools.
const strictViewRetrievalSystemPrompt = "[PI_TAVERN_STRICT_VIEW]\n" +
	"你正在严格视角模式下回应。只有本回合 <world_view> 与宿主机白名单允许的只读检索工具（card_lore、recall_history、只读 memory_store）返回的内容具有权威性；请只依据这些信息与当前用户消息作答，不要假设或引用本回合未提供的信息。"

// formatWorldViewBlock renders only public state plus facts and speech visible
// to every present participant. Sealed letter bodies never enter Job projection;
// public world changes stay explicit so a view without private knowledge still
// sees settled delivery state.
func formatWorldViewBlock(viewID string, view store.WorldView, knowledge world.Knowledge) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<world_view policy="%s" view_id="%s">`, world.ViewPolicyVersion, wvEscape(viewID))
	fmt.Fprintf(&b, `<clock minute="%d"/>`, view.Minute)
	ids := make([]string, 0, len(view.Jobs))
	for id := range view.Jobs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	b.WriteString("<jobs>")
	for _, id := range ids {
		job := view.Jobs[id]
		fmt.Fprintf(&b, `<job id="%s" status="%s" due_at="%d"/>`, wvEscape(id), wvEscape(job.Status), job.DueAt)
	}
	b.WriteString("</jobs><events>")
	for _, change := range view.Recent {
		if strings.TrimSpace(change.Rule) == "" {
			continue
		}
		fmt.Fprintf(&b, `<event rule="%s" subject="%s" minute="%d"/>`, wvEscape(change.Rule), wvEscape(change.Subject), change.Minute)
	}
	b.WriteString("</events><facts>")
	for _, fact := range knowledge.Facts {
		fmt.Fprintf(&b, `<fact subject="%s" predicate="%s" value="%s"/>`, wvEscape(fact.Subject), wvEscape(fact.Predicate), wvEscape(fact.Value))
	}
	b.WriteString("</facts><speech>")
	for _, line := range knowledge.Speech {
		fmt.Fprintf(&b, `<line speaker="%s" minute="%d">%s</line>`, wvEscape(line.Speaker), line.Minute, wvEscape(line.Text))
	}
	b.WriteString("</speech></world_view>")
	return b.String()
}

func wvEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func activeOpenAIToolDefs(ctx context.Context, extraTools []map[string]any) []map[string]any {
	evalCtrl := recallExperimentControlsFromContext(ctx)
	if sv := strictTurnViewFromContext(ctx); sv != nil {
		if len(sv.allowedTools) == 0 || evalCtrl.disableRetrievalTools() {
			return nil
		}
		return applyNeutralToolDescriptionsForExperiment(toolcontract.StrictViewOpenAIToolDefs(), true, evalCtrl)
	}
	defs := append(openAIToolDefs(), extraTools...)
	defs = filterOpenAIToolDefsForExperiment(defs, evalCtrl)
	return applyNeutralToolDescriptionsForExperiment(defs, false, evalCtrl)
}

func applyNeutralToolDescriptionsForExperiment(defs []map[string]any, strict bool, ctrl *RecallExperimentControls) []map[string]any {
	if ctrl == nil || ctrl.NeutralToolDescriptionFunc == nil || ctrl.disableRetrievalTools() || len(defs) == 0 {
		return defs
	}
	out := make([]map[string]any, 0, len(defs))
	for _, td := range defs {
		fn, ok := td["function"].(map[string]any)
		if !ok {
			out = append(out, td)
			continue
		}
		name, _ := fn["name"].(string)
		fallback, _ := fn["description"].(string)
		nextDesc := ctrl.NeutralToolDescriptionFunc(name, strict, fallback)
		if nextDesc == fallback {
			out = append(out, td)
			continue
		}
		clonedTD := make(map[string]any, len(td))
		for k, v := range td {
			clonedTD[k] = v
		}
		clonedFn := make(map[string]any, len(fn))
		for k, v := range fn {
			clonedFn[k] = v
		}
		clonedFn["description"] = nextDesc
		clonedTD["function"] = clonedFn
		out = append(out, clonedTD)
	}
	return out
}

var reLegacyIdentityMacro = regexp.MustCompile(`(?i)<(?:user|bot|char|group|charifnotgroup)>`)

// hasUnprojectedTemplateSyntax reports whether text contains dynamic EJS or
// macro syntax whose referenced inputs (userName, charName, vars, history,
// nested getwi entries) cannot be proven authorized for a strict view.
func hasUnprojectedTemplateSyntax(s string) bool {
	return strings.Contains(s, "<%") || strings.Contains(s, "{{") || reLegacyIdentityMacro.MatchString(s)
}

// executeStrictRetrievalTool is the independent, fail-closed execution path for
// opt-in strict-view read-only retrieval. It never receives unprojected userName,
// charName, session vars, raw turns, or nested EJS/macro evaluation context.
func (e *Engine) executeStrictRetrievalTool(
	ctx context.Context,
	sessionID, cardID string,
	pc *card.ParsedCard,
	view *strictTurnView,
	tc toolCall,
) (string, TraceRecord) {
	name := tc.Function.Name
	if view == nil {
		reason := "严格视角上下文缺失"
		return "工具调用被拒绝: " + reason, TraceRecord{ToolName: name, Title: "工具调用被拒绝 · " + name, Detail: reason}
	}
	switch name {
	case toolcontract.ToolRecallHistory:
		var args struct {
			StartFloor int    `json:"start_floor"`
			EndFloor   int    `json:"end_floor"`
			Query      string `json:"query"`
		}
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		return executeStrictRecallHistoryTool(view, args.StartFloor, args.EndFloor, args.Query)

	case toolcontract.ToolCardLore:
		var args struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		if pc == nil {
			return "未命中相关世界书词条。", TraceRecord{
				ToolName: "card_lore",
				Title:    fmt.Sprintf("严格视角查阅世界书 · %s（0 命中）", args.Query),
				Detail:   "当前会话无角色卡世界书",
			}
		}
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
			// Fail closed on missing or unauthorized provenance.
			if entry.Audience == nil || !entry.Audience.VisibleTo(view.present) {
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
				Title:    fmt.Sprintf("严格视角查阅世界书 · %s（0 命中）", args.Query),
				Detail:   "未检索到匹配词条",
			}
		}
		var sb strings.Builder
		var names []string
		rejectedDynamic := 0
		for _, h := range hits {
			// Fail closed: visible entry metadata does not authorize dynamic
			// EJS/macro templates (userName, charName, vars, history, getwi).
			// Never evaluate lorevm or fall back to entry.Preview.
			if hasUnprojectedTemplateSyntax(h.e.Comment) || hasUnprojectedTemplateSyntax(h.e.Content) {
				rejectedDynamic++
				continue
			}
			body := strings.TrimSpace(h.e.Content)
			if body == "" {
				continue
			}
			title := h.e.Comment
			if title == "" {
				title = fmt.Sprintf("#%v", h.e.UID)
			}
			names = append(names, title)
			runes := []rune(body)
			if len(runes) > 2800 {
				body = string(runes[:2800]) + "…"
			}
			fmt.Fprintf(&sb, "【%s】\n%s\n\n", title, body)
		}
		if len(names) == 0 {
			if rejectedDynamic > 0 {
				reason := "严格视角拒绝渲染含未投影模板或宏的世界书词条。"
				return reason, TraceRecord{
					ToolName: "card_lore",
					Title:    fmt.Sprintf("严格视角查阅世界书 · %s（已拒绝 %d 条动态模板）", args.Query, rejectedDynamic),
					Detail:   reason,
				}
			}
			return "未命中相关世界书词条。", TraceRecord{
				ToolName: "card_lore",
				Title:    fmt.Sprintf("严格视角查阅世界书 · %s（0 命中）", args.Query),
				Detail:   "未检索到匹配词条",
			}
		}
		res := strings.TrimSpace(sb.String())
		return res, TraceRecord{
			ToolName: "card_lore",
			Title:    fmt.Sprintf("严格视角查阅世界书 · %s（命中 %d 条：%s）", args.Query, len(names), strings.Join(names, "、")),
			Detail:   res,
		}

	case toolcontract.ToolMemoryStore:
		var args struct {
			Action string `json:"action"`
			Query  string `json:"query"`
		}
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		if !strings.EqualFold(strings.TrimSpace(args.Action), "search") {
			reason := "严格视角仅允许 memory_store 的只读 search 操作"
			return "工具调用被拒绝: " + reason, TraceRecord{ToolName: "memory_store", Title: "工具调用被拒绝 · memory_store", Detail: reason}
		}
		rawItems, searchErr := e.store.SearchMemoriesVisible(ctx, cardID, sessionID, args.Query, 32)
		if searchErr != nil {
			return "检索长期记忆失败: " + searchErr.Error(), TraceRecord{ToolName: "memory_store", Title: "检索长期记忆失败", Detail: searchErr.Error()}
		}
		items := make([]store.MemoryItem, 0, 8)
		for _, m := range rawItems {
			// Fail closed on missing or unauthorized provenance.
			if m.Audience == nil || !m.Audience.VisibleTo(view.present) {
				continue
			}
			if hasUnprojectedTemplateSyntax(m.Category) || hasUnprojectedTemplateSyntax(m.Content) {
				continue
			}
			items = append(items, m)
			if len(items) >= 8 {
				break
			}
		}
		if len(items) == 0 {
			return "暂无匹配的长期记忆。", TraceRecord{
				ToolName: "memory_store",
				Title:    "严格视角检索长期记忆（0 条）",
				Detail:   args.Query,
			}
		}
		var sb strings.Builder
		for _, m := range items {
			fmt.Fprintf(&sb, "- [#%d %s] %s\n", m.ID, m.Category, m.Content)
		}
		res := strings.TrimSpace(sb.String())
		return res, TraceRecord{
			ToolName: "memory_store",
			Title:    fmt.Sprintf("严格视角检索长期记忆（命中 %d 条）", len(items)),
			Detail:   res,
		}

	default:
		reason := fmt.Sprintf("严格视角仅允许白名单只读检索工具，已拒绝 %s", name)
		return "工具调用被拒绝: " + reason, TraceRecord{ToolName: name, Title: "工具调用被拒绝 · " + name, Detail: reason}
	}
}

// executeStrictRecallHistoryTool searches only speech lines proven visible to
// the frozen strict-view audience on the active candidate path. Raw untagged
// turns are never inspected.
func executeStrictRecallHistoryTool(view *strictTurnView, startFloor, endFloor int, query string) (string, TraceRecord) {
	if view == nil || len(view.knowledge.Speech) == 0 {
		return "当前视角下暂无可检索的历史对话记录。", TraceRecord{
			ToolName: "recall_history",
			Title:    "严格视角回溯历史（0 条可见）",
			Detail:   "当前视角无可见对话记录",
		}
	}
	q := strings.ToLower(strings.TrimSpace(query))
	terms := strings.FieldsFunc(q, func(r rune) bool {
		return r == ' ' || r == ',' || r == '，' || r == '、' || r == '/'
	})
	if len(terms) == 0 && q != "" {
		terms = []string{q}
	}
	var sb strings.Builder
	matched := 0
	for i, line := range view.knowledge.Speech {
		floor := i + 1
		if startFloor > 0 && floor < startFloor {
			continue
		}
		if endFloor > 0 && floor > endFloor {
			continue
		}
		if len(terms) > 0 {
			hay := strings.ToLower(line.Speaker + " " + line.Text)
			hit := false
			for _, t := range terms {
				if t != "" && strings.Contains(hay, t) {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		matched++
		fmt.Fprintf(&sb, "[#%d minute=%d] %s: %s\n", floor, line.Minute, line.Speaker, line.Text)
		if matched >= 20 {
			break
		}
	}
	if matched == 0 {
		return "当前视角下未检索到匹配的历史对话记录。", TraceRecord{
			ToolName: "recall_history",
			Title:    fmt.Sprintf("严格视角回溯历史 · %s（0 命中）", strings.TrimSpace(query)),
			Detail:   "当前视角无匹配记录",
		}
	}
	res := strings.TrimSpace(sb.String())
	return res, TraceRecord{
		ToolName: "recall_history",
		Title:    fmt.Sprintf("严格视角回溯历史（命中 %d 条）", matched),
		Detail:   res,
	}
}
