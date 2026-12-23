package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/macros"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

var (
	reChapterTitle   = regexp.MustCompile(`(?is)<title>\s*(.*?)\s*</title>`)
	reChapterSummary = regexp.MustCompile(`(?is)<summary>\s*(.*?)\s*</summary>`)
	reChapterState   = regexp.MustCompile(`(?is)<state>\s*(.*?)\s*</state>`)
	reChapterHooks   = regexp.MustCompile(`(?is)<hooks>\s*(.*?)\s*</hooks>`)
	reChapterMemItem = regexp.MustCompile(`(?is)<item\s+category=["']?([a-zA-Z0-9_\-]+)["']?\s*>(.*?)</item>`)
)

// CardHasMVU detects whether a card or session already maintains structured MVU / stat_data state,
// so Magic Context avoids duplicating inventory/stat tables.
func CardHasMVU(pc *card.ParsedCard, varsMap map[string]any) bool {
	if len(varsMap) > 0 {
		if sd, ok := varsMap["stat_data"].(map[string]any); ok && len(sd) > 0 {
			return true
		}
		for k := range varsMap {
			if k != "stat_data" {
				return true
			}
		}
	}
	if pc == nil {
		return false
	}
	for _, s := range pc.TavernScripts {
		low := strings.ToLower(s.Name + " " + s.Content)
		if strings.Contains(low, "mvu") || strings.Contains(low, "stat_data") || strings.Contains(low, "updatevariable") {
			return true
		}
	}
	for _, e := range pc.LoreEntries {
		low := strings.ToLower(e.Comment + " " + e.Content)
		if strings.Contains(low, "[initvar]") || strings.Contains(low, "<updatevariable") || strings.Contains(low, "stat_data") {
			return true
		}
	}
	return false
}

// FormatFrozenChaptersPrefix renders pinned archived chapters into a deterministic, append-only
// top-prefix block so upstream KV Prefix Cache stays >95% intact across 20-turn windows.
func FormatFrozenChaptersPrefix(chapters []store.SessionChapter, hasMVU bool) string {
	var pinned []store.SessionChapter
	for _, c := range chapters {
		if c.Pinned && strings.TrimSpace(c.Summary) != "" {
			pinned = append(pinned, c)
		}
	}
	if len(pinned) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<archived_story_chapters>\n")
	b.WriteString("以下为本局较早楼层已冰封归档的剧情章节纪要（原始早先对话已折叠归档，若需核对某楼逐字原话可调用 `recall_history` 工具）：\n")
	for _, c := range pinned {
		fmt.Fprintf(&b, "\n### 第 %d 章：%s（原第 #%d ~ #%d 楼）\n", c.ChapterIndex, c.Title, c.StartFloor, c.EndFloor)
		b.WriteString("- 剧情脉络：" + strings.TrimSpace(c.Summary) + "\n")
		if st := strings.TrimSpace(c.StateNote); st != "" && !hasMVU {
			b.WriteString("- 状态定格：" + st + "\n")
		} else if st != "" && hasMVU {
			b.WriteString("- 关系与情境定格：" + st + "\n")
		}
		if hk := strings.TrimSpace(c.Hooks); hk != "" {
			b.WriteString("- 关键约定与伏笔：" + hk + "\n")
		}
	}
	b.WriteString("</archived_story_chapters>")
	return b.String()
}

// BuildColdFlashbackTail runs sub-millisecond local BM25 retrieval over archived cold turns
// and formats matching verbatim dialogue slices for tail injection (preserving prefix cache).
func BuildColdFlashbackTail(allTurns []store.Turn, coldCutIdx int, query string) (string, []store.FlashbackHit) {
	if coldCutIdx <= 0 || strings.TrimSpace(query) == "" {
		return "", nil
	}
	hits := store.SearchColdTurns(allTurns, coldCutIdx, query, 2)
	if len(hits) == 0 {
		return "", nil
	}
	var b strings.Builder
	b.WriteString("<verbatim_memory_flashback>\n")
	b.WriteString("【远古原文闪回（系统根据当前话题从已归档旧楼层自动召回的原话切片）】：\n")
	for _, h := range hits {
		roleLabel := "角色"
		if h.Role == "user" {
			roleLabel = "玩家"
		}
		fmt.Fprintf(&b, "[第 #%d 楼 · %s] %s\n", h.Floor, roleLabel, h.Content)
	}
	b.WriteString("</verbatim_memory_flashback>")
	return b.String(), hits
}

func executeRecallHistoryTool(allTurns []store.Turn, coldCutIdx int, startFloor, endFloor int, query string) (string, TraceRecord) {
	total := len(allTurns)
	if total == 0 {
		return "当前会话尚无历史楼层。", TraceRecord{ToolName: "recall_history", Title: "翻阅远古楼层（空）"}
	}
	if strings.TrimSpace(query) != "" && startFloor <= 0 && endFloor <= 0 {
		upper := coldCutIdx
		if upper <= 0 {
			upper = total
		}
		hits := store.SearchColdTurns(allTurns, upper, query, 3)
		if len(hits) == 0 {
			return "未在已归档楼层中检索到与「" + query + "」直接匹配的原话，可改用 start_floor/end_floor 按楼层号查阅。", TraceRecord{
				ToolName: "recall_history",
				Title:    fmt.Sprintf("检索远古原话 · %s（0 条）", query),
				Detail:   query,
			}
		}
		var sb strings.Builder
		for _, h := range hits {
			fmt.Fprintf(&sb, "[第 #%d 楼 · %s]\n%s\n\n", h.Floor, h.Role, h.Content)
		}
		out := strings.TrimSpace(sb.String())
		return out, TraceRecord{
			ToolName: "recall_history",
			Title:    fmt.Sprintf("检索远古原话 · %s（命中 %d 楼）", query, len(hits)),
			Detail:   out,
		}
	}

	if startFloor <= 0 {
		startFloor = 1
	}
	if endFloor < startFloor {
		endFloor = startFloor + 5
	}
	if endFloor-startFloor > 12 {
		endFloor = startFloor + 12
	}
	if startFloor > total {
		startFloor = max(1, total-4)
	}
	if endFloor > total {
		endFloor = total
	}

	var sb strings.Builder
	for f := startFloor; f <= endFloor; f++ {
		t := allTurns[f-1]
		txt := strings.TrimSpace(cleanHTMLForRollup(t.Content))
		runes := []rune(txt)
		if len(runes) > 700 {
			txt = string(runes[:700]) + "…"
		}
		fmt.Fprintf(&sb, "[第 #%d 楼 · %s]\n%s\n\n", f, t.Role, txt)
	}
	out := strings.TrimSpace(sb.String())
	return out, TraceRecord{
		ToolName: "recall_history",
		Title:    fmt.Sprintf("翻阅远古原档 · 第 #%d~#%d 楼", startFloor, endFloor),
		Detail:   out,
	}
}

func cleanHTMLForRollup(s string) string {
	s = statusPlaceholderPattern.ReplaceAllString(s, "")
	// Strip embedded <!doctype html>...</html> or <style>...</style> blocks so summary stays pure story prose
	s = regexp.MustCompile(`(?is)<!doctype html>.*?</html>`).ReplaceAllString(s, "")
	s = regexp.MustCompile(`(?is)<style\b[^>]*>.*?</style>`).ReplaceAllString(s, "")
	s = regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script>`).ReplaceAllString(s, "")
	s = regexp.MustCompile(`(?is)<updatevariable\b[^>]*>.*?</updatevariable>`).ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// RollupSessionChapter condenses the next unarchived slice of turns into a frozen SessionChapter.
// When forceManual is false, it triggers only when unarchived turns >= HotWindowTurns + RollupChunkTurns.
// When forceManual is true, it archives up to RollupChunkTurns from the oldest unarchived floors (keeping at least 2 live turns).
func (e *Engine) RollupSessionChapter(ctx context.Context, sessionID string, forceManual bool) (*store.SessionChapter, error) {
	return e.rollupSessionChapterLimited(ctx, sessionID, forceManual, 0)
}

func (e *Engine) rollupSessionChapterLimited(ctx context.Context, sessionID string, forceManual bool, maxTurns int) (*store.SessionChapter, error) {
	sess, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	cfg, err := e.store.GetSettings(ctx, true)
	if err != nil {
		return nil, err
	}
	if !forceManual && !cfg.MagicContextEnabled {
		return nil, nil
	}

	turns, err := e.store.ListTurns(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if maxTurns > 0 && len(turns) > maxTurns {
		turns = turns[:maxTurns]
	}
	chapters, err := e.store.ListSessionChapters(ctx, sessionID)
	if err != nil {
		return nil, err
	}

	prevEndFloor := 0
	for _, c := range chapters {
		if c.EndFloor > prevEndFloor {
			prevEndFloor = c.EndFloor
		}
	}
	unarchived := len(turns) - prevEndFloor
	hotWin := max(6, cfg.HotWindowTurns)
	chunkSize := max(4, cfg.RollupChunkTurns)

	var sliceCount int
	if !forceManual {
		if unarchived < hotWin+chunkSize {
			return nil, nil
		}
		sliceCount = chunkSize
	} else {
		if unarchived < 3 {
			return nil, errors.New("未归档的新楼层不足 3 楼，暂时无需提炼新章节")
		}
		// Keep at least the newest 2 floors live in the hot window on manual rollup
		avail := unarchived - 2
		if avail < 1 {
			avail = unarchived
		}
		sliceCount = min(chunkSize, avail)
	}

	startIdx := prevEndFloor
	endIdx := startIdx + sliceCount // exclusive 0-based index
	if endIdx > len(turns) {
		endIdx = len(turns)
	}
	targetTurns := turns[startIdx:endIdx]
	startFloor := startIdx + 1
	endFloor := endIdx
	// Freeze the generation-time source slice and old chapter list without
	// holding store locks across the model call; CommitChapterRollup verifies
	// them atomically before publishing the chapter and tail memories.
	rollupSnapshot := store.CaptureChapterRollupSnapshot(targetTurns, startFloor, chapters)
	nextChapterIdx := 1
	for _, c := range chapters {
		if c.ChapterIndex >= nextChapterIdx {
			nextChapterIdx = c.ChapterIndex + 1
		}
	}

	var parsedCard *card.ParsedCard
	if sess.CardID != store.ScratchCardID {
		if cp, err := e.store.GetCardPath(ctx, sess.CardID); err == nil {
			if pc, err := card.ParseFile(cp); err == nil {
				parsedCard = pc
			}
		}
	}
	varsMap := make(map[string]any)
	_ = jsonUnmarshalSafe(sess.VarsJSON, &varsMap)
	hasMVU := CardHasMVU(parsedCard, varsMap)

	userName := strings.TrimSpace(cfg.UserName)
	if userName == "" {
		userName = "Player"
	}
	charName := sess.CardName
	if parsedCard != nil && strings.TrimSpace(parsedCard.Summary.Name) != "" {
		charName = parsedCard.Summary.Name
	}
	if charName == "" {
		charName = "角色"
	}
	macroEnv := &macros.Env{UserName: userName, CharName: charName, Vars: varsMap}

	var transcript strings.Builder
	for idx, t := range targetTurns {
		fl := startFloor + idx
		roleName := charName
		if t.Role == "user" {
			roleName = userName
		}
		var rx []card.RegexRule
		if parsedCard != nil {
			rx = parsedCard.RegexScripts
		}
		cleaned := cleanHTMLForRollup(cleanTurnForPrompt(t.Content, t.Role, 99, rx, macroEnv))
		if cleaned == "" {
			continue
		}
		runes := []rune(cleaned)
		if len(runes) > 900 {
			cleaned = string(runes[:900]) + "…"
		}
		fmt.Fprintf(&transcript, "[#%d %s]: %s\n\n", fl, roleName, cleaned)
	}
	if strings.TrimSpace(transcript.String()) == "" {
		return nil, errors.New("目标楼层内容为空，无法提炼章节")
	}

	stateInstruction := "3. <state>：用 1~2 句简明记录本段结束时的时空位置、在场人物服饰/身体状态、关系进展与关键持有物。"
	if hasMVU {
		stateInstruction = "3. <state>：由于本卡已有独立 MVU 状态栏维护数值与背包，此处切勿罗列属性数值或物品清单，仅用 1 句话定格本段结束时的核心情感/关系氛围与身体亲密进展。"
	}

	sys := "你是专业的小说与角色扮演剧情归档编辑。请将给定的历史对话片段忠实浓缩为一张结构化「章节记忆卡」，保留具体事件、台词锚点、亲密或冲突细节与伏笔，绝不进行道德评判或删减关键情节。严格只输出以下 XML 标签结构：\n" +
		"<chapter_card>\n<title>8~16字富有画面感的章节标题</title>\n<summary>120~260字核心剧情脉络（按发生顺序客观提炼关键行动、转折与情感互动）</summary>\n<state>状态或关系定格</state>\n<hooks>关键约定、秘密或未回收伏笔（无则填“暂无”）</hooks>\n<memories><item category=\"promise\">值得跨楼长期记住的一句话事实或约定（1~4 条，无则省略 memories 标签）</item></memories>\n</chapter_card>"
	userPrompt := fmt.Sprintf(
		"请归档以下第 #%d ~ #%d 楼的剧情记录（主角：%s / 角色：%s）：\n要求：\n1. <title>：简练有辨识度；\n2. <summary>：准确保留谁做了什么、达成了什么结果、具体关键台词或信物；\n%s\n4. <hooks>：记录承诺、秘密或后续待触发的线索。\n\n--- 原始对话片段 ---\n%s",
		startFloor, endFloor, userName, charName, stateInstruction, transcript.String(),
	)

	sumModel := strings.TrimSpace(cfg.SummaryModel)
	if sumModel == "" {
		sumModel = cfg.DefaultModel
	}
	rawOut, err := e.GenerateRaw(ctx, GenerateRawRequest{
		SessionID:    sessionID,
		Model:        sumModel,
		SystemPrompt: sys,
		Prompt:       userPrompt,
	})
	if err != nil {
		return nil, err
	}

	title, summary, stateNote, hooks := parseChapterCardXML(rawOut, nextChapterIdx, startFloor, endFloor)
	if hooks == "暂无" || hooks == "无" {
		hooks = ""
	}
	ch := store.SessionChapter{
		ChapterIndex: nextChapterIdx,
		Title:        title,
		Summary:      summary,
		StateNote:    stateNote,
		Hooks:        hooks,
		Pinned:       true,
	}
	return e.store.CommitChapterRollup(ctx, store.ChapterRollupCommit{
		SessionID: sessionID,
		Snapshot:  rollupSnapshot,
		Chapter:   ch,
		Memories:  parseChapterMemories(rawOut),
	})
}

// parseChapterMemories extracts long-term memory items the archiver distilled
// from an archived chapter slice. Missing/malformed tags gracefully yield nil.
func parseChapterMemories(raw string) []store.ChapterRollupMemory {
	var out []store.ChapterRollupMemory
	for _, m := range reChapterMemItem.FindAllStringSubmatch(raw, -1) {
		if len(m) < 3 {
			continue
		}
		cat := strings.ToLower(strings.TrimSpace(m[1]))
		content := strings.TrimSpace(m[2])
		if len(content) < 4 {
			continue
		}
		if cat == "" {
			cat = "event"
		}
		if len([]rune(cat)) > 24 {
			cat = cat[:24]
		}
		if len([]rune(content)) > 400 {
			content = string([]rune(content)[:400])
		}
		out = append(out, store.ChapterRollupMemory{Category: cat, Content: content})
		if len(out) >= 8 {
			break
		}
	}
	return out
}

func parseChapterCardXML(raw string, chapIdx, startFloor, endFloor int) (title, summary, stateNote, hooks string) {
	extract := func(re *regexp.Regexp) string {
		if m := re.FindStringSubmatch(raw); len(m) >= 2 {
			return strings.TrimSpace(m[1])
		}
		return ""
	}
	title = extract(reChapterTitle)
	summary = extract(reChapterSummary)
	stateNote = extract(reChapterState)
	hooks = extract(reChapterHooks)

	if summary == "" {
		// Graceful fallback if model omitted XML tags and wrote plain prose
		cleaned := regexp.MustCompile(`(?is)</?chapter_card>`).ReplaceAllString(raw, "")
		summary = strings.TrimSpace(cleaned)
	}
	if title == "" {
		title = fmt.Sprintf("第 %d 章（#%d~#%d 楼）", chapIdx, startFloor, endFloor)
	}
	return title, summary, stateNote, hooks
}

func jsonUnmarshalSafe(raw string, dst any) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	return json.Unmarshal([]byte(raw), dst)
}
