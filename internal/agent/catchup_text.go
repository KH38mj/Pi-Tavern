package agent

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

const (
	catchupMaxRawBytes        = 64 << 10
	catchupMaxTitleRunes      = 120
	catchupMaxSummaryRunes    = 4000
	catchupMaxStateRunes      = 1000
	catchupMaxHooksRunes      = 1000
	catchupMaxMemories        = 8
	catchupMaxMemoryCatRunes  = 24
	catchupMaxMemoryBodyRunes = 400
)

var reCatchupMemCategory = regexp.MustCompile(`^[a-zA-Z0-9_\-]+$`)

// catchupPrompt builds the strict XML request for one tier-1 raw-floor archive
// or one tier-2 adjacent enabled chapter merge. Tier 1 sends every turn verbatim
// without truncation; tier 2 sends all semantic chapter fields only.
func catchupPrompt(tier, first int, turns []store.Turn, chapters []store.SessionChapter) (string, string, error) {
	switch tier {
	case 1:
		if first < 1 {
			return "", "", errors.New("追赶归档起始楼号无效")
		}
		if len(turns) == 0 {
			return "", "", errors.New("追赶归档没有可发送的楼层")
		}
		var transcript strings.Builder
		for i, t := range turns {
			if t.Role != "user" && t.Role != "assistant" {
				return "", "", fmt.Errorf("第 #%d 楼角色不支持：%q", first+i, t.Role)
			}
			if strings.TrimSpace(t.Content) == "" {
				return "", "", fmt.Errorf("第 #%d 楼内容为空，拒绝追赶归档", first+i)
			}
			if len(store.ExtractTurnImages(t.StateJSON)) > 0 || containsCatchupImageURL(t.Content) {
				return "", "", fmt.Errorf("第 #%d 楼含图片，首版追赶归档拒绝图片楼", first+i)
			}
			fmt.Fprintf(&transcript, "[#%d %s]\n%s\n\n", first+i, t.Role, t.Content)
		}
		system := "你是专业的角色扮演剧情归档编辑。请将全部给定楼层的原文忠实压缩为一张结构化「章节记忆卡」，保留具体事件、台词锚点、约定与伏笔，绝不进行道德评判或删减关键情节。严格只输出以下 XML 结构，禁止输出任何额外正文、Markdown 代码块或解释：\n" +
			"<chapter_card>\n<title>章节标题（必填）</title>\n<summary>核心剧情摘要（必填）</summary>\n<state>结尾状态或关系定格（可选）</state>\n<hooks>关键约定、秘密或未回收伏笔（可选）</hooks>\n<memories><item category=\"promise\">值得长期记住的事实或约定（可选，最多 8 条）</item></memories>\n</chapter_card>"
		user := fmt.Sprintf("请归档第 #%d ~ #%d 楼的完整原始对话（每楼都含楼号与角色）：\n\n%s", first, first+len(turns)-1, transcript.String())
		return system, user, nil
	case 2:
		if err := validateCatchupChapters(chapters); err != nil {
			return "", "", err
		}
		var b strings.Builder
		for i, c := range chapters {
			if i > 0 {
				b.WriteString("\n")
			}
			fmt.Fprintf(&b, "[章节 #%d · 第 #%d ~ #%d 楼]\n标题：%s\n摘要：%s\n状态：%s\n伏笔：%s\n",
				c.ChapterIndex, c.StartFloor, c.EndFloor, c.Title, c.Summary, c.StateNote, c.Hooks)
		}
		system := "你是专业的剧情提要合并编辑。请把给定的相邻一级章节记忆卡合并为一条二级摘要，只保留跨章节的连续主线、关键约定与未回收伏笔，不引入未给出的内容。严格只输出以下 XML 结构，禁止输出任何额外正文、Markdown 代码块或解释：\n<digest>合并后的完整摘要</digest>"
		user := fmt.Sprintf("请合并以下第 #%d ~ #%d 楼的 %d 张相邻已启用章节记忆卡（只依据语义字段，不引用原文）：\n\n%s",
			chapters[0].StartFloor, chapters[len(chapters)-1].EndFloor, len(chapters), b.String())
		return system, user, nil
	default:
		return "", "", fmt.Errorf("不支持的追赶归档层级：%d", tier)
	}
}

func containsCatchupImageURL(content string) bool {
	return strings.Contains(strings.ToLower(content), "data:image/")
}

func validateCatchupChapters(chapters []store.SessionChapter) error {
	if len(chapters) < 2 {
		return errors.New("二级提要至少需要两张相邻已启用章节")
	}
	seenID := make(map[int64]bool, len(chapters))
	sessionID := ""
	for i, c := range chapters {
		if !c.Pinned {
			return fmt.Errorf("第 %d 章未启用，不能参与二级提要合并", c.ChapterIndex)
		}
		if c.ID > 0 && seenID[c.ID] {
			return fmt.Errorf("章节 #%d 重复，不能参与二级提要合并", c.ID)
		}
		if c.ID > 0 {
			seenID[c.ID] = true
		}
		if c.SessionID != "" {
			if sessionID == "" {
				sessionID = c.SessionID
			} else if c.SessionID != sessionID {
				return errors.New("章节不属于同一会话，拒绝跨局合并")
			}
		}
		if c.StartFloor < 1 || c.EndFloor < c.StartFloor {
			return fmt.Errorf("第 %d 章楼层范围无效（#%d~#%d）", c.ChapterIndex, c.StartFloor, c.EndFloor)
		}
		if strings.TrimSpace(c.Summary) == "" {
			return fmt.Errorf("第 %d 章摘要为空，拒绝二级提要合并", c.ChapterIndex)
		}
		if i > 0 && c.StartFloor != chapters[i-1].EndFloor+1 {
			return fmt.Errorf("第 %d 章与前一章不相邻，拒绝二级提要合并", c.ChapterIndex)
		}
	}
	return nil
}

type catchupXMLNode struct {
	name     string
	attrs    []xml.Attr
	text     strings.Builder
	children []catchupXMLNode
}

func parseCatchupXML(raw string) (*catchupXMLNode, error) {
	if len(raw) > catchupMaxRawBytes {
		return nil, fmt.Errorf("追赶归档输出超过大小上限（%d 字节）", catchupMaxRawBytes)
	}
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("追赶归档输出为空")
	}
	d := xml.NewDecoder(strings.NewReader(raw))
	d.Strict = true
	var root *catchupXMLNode
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("追赶归档 XML 格式错误: %w", err)
		}
		switch t := tok.(type) {
		case xml.CharData:
			if strings.TrimSpace(string(t)) != "" {
				return nil, errors.New("追赶归档输出含多余正文")
			}
		case xml.StartElement:
			if root != nil {
				return nil, errors.New("追赶归档输出含重复包裹")
			}
			node, err := parseCatchupElement(d, t, 1)
			if err != nil {
				return nil, err
			}
			root = node
		default:
			return nil, errors.New("追赶归档输出含多余标记或正文")
		}
	}
	if root == nil {
		return nil, errors.New("追赶归档输出缺少 XML 包裹")
	}
	return root, nil
}

func parseCatchupElement(d *xml.Decoder, start xml.StartElement, depth int) (*catchupXMLNode, error) {
	if depth > 8 {
		return nil, errors.New("追赶归档 XML 嵌套过深")
	}
	if start.Name.Space != "" {
		return nil, fmt.Errorf("追赶归档 XML 含不支持的命名空间: %s", start.Name.Space)
	}
	node := &catchupXMLNode{name: start.Name.Local, attrs: append([]xml.Attr(nil), start.Attr...)}
	for {
		tok, err := d.Token()
		if err == io.EOF {
			return nil, fmt.Errorf("追赶归档 XML 残缺: <%s> 未闭合", node.name)
		}
		if err != nil {
			return nil, fmt.Errorf("追赶归档 XML 格式错误: %w", err)
		}
		switch t := tok.(type) {
		case xml.CharData:
			s := string(t)
			if len(node.children) > 0 {
				if strings.TrimSpace(s) != "" {
					return nil, fmt.Errorf("追赶归档 XML 字段 <%s> 含多余正文", node.name)
				}
				continue
			}
			node.text.WriteString(s)
		case xml.StartElement:
			if strings.TrimSpace(node.text.String()) != "" {
				return nil, fmt.Errorf("追赶归档 XML 字段 <%s> 混入多余正文", node.name)
			}
			child, err := parseCatchupElement(d, t, depth+1)
			if err != nil {
				return nil, err
			}
			node.children = append(node.children, *child)
		case xml.EndElement:
			if t.Name.Space != "" || t.Name.Local != node.name {
				return nil, errors.New("追赶归档 XML 标签不匹配")
			}
			return node, nil
		default:
			return nil, errors.New("追赶归档 XML 含多余标记")
		}
	}
}

// parseCatchupText strictly parses a tier-1 chapter_card or tier-2 digest.
// Any missing, duplicated, unknown, oversized or trailing content is rejected;
// it never falls back to treating raw prose as a summary.
func parseCatchupText(raw string, tier int) (store.SessionChapter, []store.ChapterRollupMemory, error) {
	var chapter store.SessionChapter
	if tier != 1 && tier != 2 {
		return chapter, nil, fmt.Errorf("不支持的追赶归档层级：%d", tier)
	}
	root, err := parseCatchupXML(raw)
	if err != nil {
		return chapter, nil, err
	}
	if tier == 2 {
		if root.name != "digest" {
			return chapter, nil, fmt.Errorf("二级提要只能是 <digest>，得到 <%s>", root.name)
		}
		summary, err := catchupLeafText(root, catchupMaxSummaryRunes)
		if err != nil {
			return chapter, nil, err
		}
		chapter.Summary = summary
		return chapter, nil, nil
	}
	if root.name != "chapter_card" {
		return chapter, nil, fmt.Errorf("一级归档只能是 <chapter_card>，得到 <%s>", root.name)
	}
	if len(root.attrs) > 0 {
		return chapter, nil, errors.New("<chapter_card> 不接受属性")
	}
	seen := make(map[string]bool, len(root.children))
	var memories []store.ChapterRollupMemory
	for i := range root.children {
		n := &root.children[i]
		if seen[n.name] {
			return chapter, nil, fmt.Errorf("一级归档字段 <%s> 重复", n.name)
		}
		seen[n.name] = true
		switch n.name {
		case "title", "summary", "state", "hooks":
			limit := catchupMaxSummaryRunes
			if n.name == "title" {
				limit = catchupMaxTitleRunes
			} else if n.name == "state" {
				limit = catchupMaxStateRunes
			} else if n.name == "hooks" {
				limit = catchupMaxHooksRunes
			}
			text, err := catchupLeafText(n, limit)
			if err != nil {
				return chapter, nil, err
			}
			switch n.name {
			case "title":
				chapter.Title = text
			case "summary":
				chapter.Summary = text
			case "state":
				chapter.StateNote = text
			case "hooks":
				chapter.Hooks = text
			}
		case "memories":
			parsed, err := parseCatchupMemories(n)
			if err != nil {
				return chapter, nil, err
			}
			memories = parsed
		default:
			return chapter, nil, fmt.Errorf("一级归档含未知字段 <%s>", n.name)
		}
	}
	if !seen["title"] || !seen["summary"] {
		return chapter, nil, errors.New("一级归档缺少 <title> 或 <summary>")
	}
	return chapter, memories, nil
}

func catchupLeafText(n *catchupXMLNode, maxRunes int) (string, error) {
	if len(n.attrs) > 0 {
		return "", fmt.Errorf("字段 <%s> 不接受属性", n.name)
	}
	if len(n.children) > 0 {
		return "", fmt.Errorf("字段 <%s> 不能包含子标签", n.name)
	}
	text := strings.TrimSpace(n.text.String())
	if text == "" {
		return "", fmt.Errorf("字段 <%s> 为空", n.name)
	}
	if utf8.RuneCountInString(text) > maxRunes {
		return "", fmt.Errorf("字段 <%s> 超过长度上限 %d", n.name, maxRunes)
	}
	return text, nil
}

func parseCatchupMemories(n *catchupXMLNode) ([]store.ChapterRollupMemory, error) {
	if len(n.attrs) > 0 {
		return nil, errors.New("<memories> 不接受属性")
	}
	if strings.TrimSpace(n.text.String()) != "" {
		return nil, errors.New("<memories> 含多余正文")
	}
	if len(n.children) == 0 {
		return nil, errors.New("<memories> 为空")
	}
	if len(n.children) > catchupMaxMemories {
		return nil, fmt.Errorf("<memories> 超过 %d 条上限", catchupMaxMemories)
	}
	out := make([]store.ChapterRollupMemory, 0, len(n.children))
	for i := range n.children {
		item := &n.children[i]
		if item.name != "item" {
			return nil, fmt.Errorf("<memories> 只能包含 <item>，得到 <%s>", item.name)
		}
		if len(item.attrs) != 1 || item.attrs[0].Name.Space != "" || item.attrs[0].Name.Local != "category" {
			return nil, errors.New("<item> 必须有且仅有 category 属性")
		}
		cat := strings.ToLower(strings.TrimSpace(item.attrs[0].Value))
		if cat == "" || utf8.RuneCountInString(cat) > catchupMaxMemoryCatRunes || !reCatchupMemCategory.MatchString(cat) {
			return nil, fmt.Errorf("<item> category 非法：%q", item.attrs[0].Value)
		}
		if len(item.children) > 0 {
			return nil, errors.New("<item> 不能包含子标签")
		}
		content := strings.TrimSpace(item.text.String())
		if content == "" {
			return nil, errors.New("<item> 内容为空")
		}
		if utf8.RuneCountInString(content) > catchupMaxMemoryBodyRunes {
			return nil, fmt.Errorf("<item> 内容超过长度上限 %d", catchupMaxMemoryBodyRunes)
		}
		out = append(out, store.ChapterRollupMemory{Category: cat, Content: content})
	}
	return out, nil
}
