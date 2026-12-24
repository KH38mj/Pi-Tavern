package agent

import (
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func ctTurn(role, content string) store.Turn {
	return store.Turn{Role: role, Content: content}
}

func ctChapter(id int64, idx, start, end int, title, summary, state, hooks string) store.SessionChapter {
	return store.SessionChapter{
		ID: id, SessionID: "s1", ChapterIndex: idx,
		StartFloor: start, EndFloor: end, Title: title, Summary: summary,
		StateNote: state, Hooks: hooks, Pinned: true,
	}
}

func TestCatchupPromptTier1SendsFullTurns(t *testing.T) {
	long := strings.Repeat("长剧情片段", 400)
	turns := []store.Turn{
		ctTurn("user", "开场对话"),
		ctTurn("assistant", long),
		ctTurn("user", "最后一句"),
	}
	sys, user, err := catchupPrompt(1, 5, turns, nil)
	if err != nil {
		t.Fatalf("catchupPrompt: %v", err)
	}
	if !strings.Contains(sys, "<chapter_card>") || !strings.Contains(sys, "<summary>") || !strings.Contains(sys, "<item category=") {
		t.Fatalf("tier1 system missing XML schema: %s", sys)
	}
	for _, want := range []string{"开场对话", long, "最后一句", "#5", "#6", "#7", "user", "assistant"} {
		if !strings.Contains(user, want) {
			t.Fatalf("tier1 user missing %q", want)
		}
	}
	if strings.Contains(user, "…") {
		t.Fatalf("tier1 prompt must not truncate content")
	}
}

func TestCatchupPromptTier1RejectsInvalidTurns(t *testing.T) {
	imgState := `{"images":[{"mimeType":"image/png","data":"aW1hZ2U=","name":"a.png"}]}`
	cases := []struct {
		name  string
		first int
		turns []store.Turn
	}{
		{"no turns", 1, nil},
		{"zero first", 0, []store.Turn{ctTurn("user", "a")}},
		{"empty content", 1, []store.Turn{ctTurn("user", "  \n ")}},
		{"system role", 1, []store.Turn{ctTurn("system", "a")}},
		{"tool role", 1, []store.Turn{ctTurn("tool", "a")}},
		{"empty role", 1, []store.Turn{{Content: "a"}}},
		{"state image", 1, []store.Turn{{Role: "user", Content: "看图", StateJSON: imgState}}},
		{"inline data image", 1, []store.Turn{ctTurn("user", "看 data:image/png;base64,aW1hZ2U=")}},
	}
	for _, tc := range cases {
		if _, _, err := catchupPrompt(1, tc.first, tc.turns, nil); err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
	}
	if _, _, err := catchupPrompt(3, 1, []store.Turn{ctTurn("user", "a")}, nil); err == nil {
		t.Fatalf("invalid tier expected error")
	}
}

func TestCatchupPromptTier2SendsSemanticFieldsOnly(t *testing.T) {
	chapters := []store.SessionChapter{
		ctChapter(1, 1, 1, 4, "雨夜相遇", "两人在码头相遇。", "夜晚码头", "归还怀表"),
		ctChapter(2, 2, 5, 8, "钟楼约定", "约定满月再见。", "钟楼顶层", "钥匙未归还"),
	}
	turns := []store.Turn{ctTurn("user", "RAW-TURN-SENTINEL")}
	sys, user, err := catchupPrompt(2, 1, turns, chapters)
	if err != nil {
		t.Fatalf("catchupPrompt tier2: %v", err)
	}
	if !strings.Contains(sys, "<digest>") || !strings.Contains(sys, "</digest>") {
		t.Fatalf("tier2 system missing digest schema: %s", sys)
	}
	for _, want := range []string{"雨夜相遇", "两人在码头相遇。", "夜晚码头", "归还怀表",
		"钟楼约定", "约定满月再见。", "钟楼顶层", "钥匙未归还"} {
		if !strings.Contains(user, want) {
			t.Fatalf("tier2 user missing %q", want)
		}
	}
	if strings.Contains(user, "RAW-TURN-SENTINEL") {
		t.Fatalf("tier2 prompt must not include raw turns")
	}
}

func TestCatchupPromptTier2RejectsInvalidChapters(t *testing.T) {
	ok1 := ctChapter(1, 1, 1, 4, "一", "摘要一。", "", "")
	ok2 := ctChapter(2, 2, 5, 8, "二", "摘要二。", "", "")
	disabled := ctChapter(3, 3, 9, 12, "三", "摘要三。", "", "")
	disabled.Pinned = false
	dup := ok1
	otherSession := ctChapter(9, 5, 9, 12, "三", "摘要三。", "", "")
	otherSession.SessionID = "s2"
	emptySummary := ctChapter(4, 2, 5, 8, "二", "  ", "", "")
	if _, _, err := catchupPrompt(2, 1, nil, nil); err == nil {
		t.Fatalf("no chapters expected error")
	}
	if _, _, err := catchupPrompt(2, 1, nil, []store.SessionChapter{ok1}); err == nil {
		t.Fatalf("single chapter expected error")
	}
	for name, chs := range map[string][]store.SessionChapter{
		"disabled":      {ok1, ok2, disabled},
		"gap":           {ok1, ctChapter(2, 2, 6, 8, "二", "摘要二。", "", "")},
		"duplicate id":  {ok1, dup},
		"other session": {ok1, ok2, otherSession},
		"empty summary": {ok1, emptySummary},
		"overlap":       {ok1, ctChapter(2, 2, 4, 8, "二", "摘要二。", "", "")},
	} {
		if _, _, err := catchupPrompt(2, 1, nil, chs); err == nil {
			t.Fatalf("%s: expected error", name)
		}
	}
}

func TestParseCatchupTextTier1Valid(t *testing.T) {
	raw := `<chapter_card>
<title> 雨夜密约 </title>
<summary>两人在星港雨夜定下暗号。</summary>
<state>星港码头</state>
<hooks>怀表暗格未开</hooks>
<memories><item category="promise">满月前归还怀表</item><item category="fact">银色鸢尾是暗号</item></memories>
</chapter_card>`
	ch, mems, err := parseCatchupText(raw, 1)
	if err != nil {
		t.Fatalf("parseCatchupText: %v", err)
	}
	if ch.Title != "雨夜密约" || ch.Summary != "两人在星港雨夜定下暗号。" || ch.StateNote != "星港码头" || ch.Hooks != "怀表暗格未开" {
		t.Fatalf("unexpected chapter: %+v", ch)
	}
	if len(mems) != 2 || mems[0].Category != "promise" || mems[0].Content != "满月前归还怀表" || mems[1].Category != "fact" {
		t.Fatalf("unexpected memories: %+v", mems)
	}
	minimal := `<chapter_card><title>短章</title><summary>只有必填两项。</summary></chapter_card>`
	ch, mems, err = parseCatchupText(minimal, 1)
	if err != nil || ch.Title != "短章" || ch.Summary != "只有必填两项。" || ch.StateNote != "" || ch.Hooks != "" || mems != nil {
		t.Fatalf("minimal parse: ch=%+v mems=%+v err=%v", ch, mems, err)
	}
}

func TestParseCatchupTextTier1RejectsMalformed(t *testing.T) {
	good := `<chapter_card><title>标题</title><summary>摘要内容。</summary></chapter_card>`
	bad := map[string]string{
		"empty":            "  \n",
		"missing wrapper":  `<title>标题</title><summary>摘要内容。</summary>`,
		"missing title":    `<chapter_card><summary>摘要内容。</summary></chapter_card>`,
		"missing summary":  `<chapter_card><title>标题</title></chapter_card>`,
		"broken":           `<chapter_card><title>标题</title><summary>摘要内容。`,
		"mismatched":       `<chapter_card><title>标题</summary></chapter_card>`,
		"duplicate root":   good + good,
		"duplicate title":  `<chapter_card><title>甲</title><title>乙</title><summary>摘要内容。</summary></chapter_card>`,
		"unknown field":    `<chapter_card><title>标题</title><summary>摘要内容。</summary><extra>x</extra></chapter_card>`,
		"extra before":     `好的：` + good,
		"extra after":      good + `完毕`,
		"text in card":     `<chapter_card>前言<title>标题</title><summary>摘要内容。</summary></chapter_card>`,
		"empty title":      `<chapter_card><title> </title><summary>摘要内容。</summary></chapter_card>`,
		"empty summary":    `<chapter_card><title>标题</title><summary> </summary></chapter_card>`,
		"attr on title":    `<chapter_card><title id="1">标题</title><summary>摘要内容。</summary></chapter_card>`,
		"nested in title":  `<chapter_card><title><b>标题</b></title><summary>摘要内容。</summary></chapter_card>`,
		"raw prose":        `只有一段普通文字。`,
		"comments":         `<!-- x -->` + good,
		"empty memories":   `<chapter_card><title>标题</title><summary>摘要内容。</summary><memories></memories></chapter_card>`,
		"item no category": `<chapter_card><title>标题</title><summary>摘要内容。</summary><memories><item>事实一</item></memories></chapter_card>`,
		"bad category":     `<chapter_card><title>标题</title><summary>摘要内容。</summary><memories><item category="bad cat">事实一</item></memories></chapter_card>`,
		"empty item":       `<chapter_card><title>标题</title><summary>摘要内容。</summary><memories><item category="fact"> </item></memories></chapter_card>`,
		"too many mems":    `<chapter_card><title>标题</title><summary>摘要内容。</summary><memories><item category="fact">一</item><item category="fact">二</item><item category="fact">三</item><item category="fact">四</item><item category="fact">五</item><item category="fact">六</item><item category="fact">七</item><item category="fact">八</item><item category="fact">九</item></memories></chapter_card>`,
		"oversize raw":     `<chapter_card><title>标题</title><summary>` + strings.Repeat("长", 30000) + `</summary></chapter_card>`,
		"oversize field":   `<chapter_card><title>` + strings.Repeat("长", catchupMaxTitleRunes+1) + `</title><summary>摘要内容。</summary></chapter_card>`,
	}
	for name, raw := range bad {
		if _, _, err := parseCatchupText(raw, 1); err == nil {
			t.Fatalf("%s: expected error", name)
		}
	}
}

func TestParseCatchupTextTier2(t *testing.T) {
	ch, mems, err := parseCatchupText("<digest>\n两人从码头走向钟楼，约定满月再见。\n</digest>", 2)
	if err != nil || ch.Summary != "两人从码头走向钟楼，约定满月再见。" || mems != nil || ch.Title != "" || ch.Hooks != "" {
		t.Fatalf("tier2 valid: ch=%+v mems=%+v err=%v", ch, mems, err)
	}
	bad := map[string]string{
		"empty":        " ",
		"missing":      `两人从码头走向钟楼。`,
		"chapter tag":  `<chapter_card><title>标题</title><summary>摘要。</summary></chapter_card>`,
		"dup digest":   `<digest>甲</digest><digest>乙</digest>`,
		"extra after":  `<digest>摘要。</digest>多余`,
		"extra before": `多余<digest>摘要。</digest>`,
		"nested":       `<digest>摘要<b>加粗</b>。</digest>`,
		"attr":         `<digest tier="2">摘要。</digest>`,
		"empty body":   `<digest>  </digest>`,
		"oversize":     `<digest>` + strings.Repeat("长", catchupMaxSummaryRunes+1) + `</digest>`,
		"broken":       `<digest>摘要。`,
	}
	for name, raw := range bad {
		if _, _, err := parseCatchupText(raw, 2); err == nil {
			t.Fatalf("%s: expected error", name)
		}
	}
	if _, _, err := parseCatchupText("<digest>摘要。</digest>", 3); err == nil {
		t.Fatalf("invalid tier expected error")
	}
}
