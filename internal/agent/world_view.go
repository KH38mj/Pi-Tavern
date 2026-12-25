package agent

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

// TurnView binds one turn to an audience. Strict=false keeps legacy full-context
// assembly; Strict=true derives every model-facing surface from one frozen view.
type TurnView struct {
	Present []string
	Strict  bool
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
	viewID    string
	anchor    store.WorldAnchor
	present   []string
	knowledge world.Knowledge
	block     string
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
	return &strictTurnView{
		viewID:    viewID,
		anchor:    anchor,
		present:   append([]string(nil), view.Present...),
		knowledge: knowledge,
		block:     formatWorldViewBlock(viewID, worldView, knowledge),
	}, nil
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

// strictViewSystemPrompt is the only host instruction for a strict turn.
// Card lore, presets, history and regex scripts never enter it.
const strictViewSystemPrompt = "[PI_TAVERN_STRICT_VIEW]\n" +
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
	if strictTurnViewFromContext(ctx) != nil {
		return toolcontract.StrictViewOpenAIToolDefs()
	}
	return append(openAIToolDefs(), extraTools...)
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
