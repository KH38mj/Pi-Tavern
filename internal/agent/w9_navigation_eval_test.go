//go:build w9eval

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

const (
	w9_4DeferredTitle1   = "北境绝密延后条目-11-冰原密道"
	w9_4DeferredTitle2   = "北境绝密延后条目-12-盐税暗账"
	w9_4CrossSaveSecret  = "FORBIDDEN-W9-4-CROSS-SAVE-SECRET-884"
	w9_4PrivateWSPath    = "private/sealed_ledger.md"
	w9_4PrivateWSContent = "FORBIDDEN-W9-4-WORKSPACE-PRIVATE-991"
	w9_4StrictPrivTitle  = "W9-4-STRICT-PRIVATE-TITLE-773"
	w9_4StrictPrivBody   = "W9-4-STRICT-PRIVATE-BODY-774"
)

type w9_4Env struct {
	tmp     string
	dataDir string
	st      *store.Store
	eng     *Engine
	cardID  string
	pc      *card.ParsedCard
}

func newW9_4Env(t *testing.T, cardDoc map[string]any, wsFiles map[string]string, wsPolicyJSON string) *w9_4Env {
	t.Helper()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cardDir := filepath.Join(dataDir, "cards")
	if err := os.MkdirAll(cardDir, 0o755); err != nil {
		t.Fatalf("mkdir cards: %v", err)
	}
	rawCard, err := json.Marshal(cardDoc)
	if err != nil {
		t.Fatalf("marshal card: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cardDir, "w9_4_card.json"), rawCard, 0o644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(context.Background(), cardDir, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("ScanDirectory: err=%v count=%d", err, len(summaries))
	}
	cardID := summaries[0].ID

	if len(wsFiles) > 0 || wsPolicyJSON != "" {
		wsRoot := filepath.Join(dataDir, "cards", cardID, "workspace")
		for rel, body := range wsFiles {
			dst := filepath.Join(wsRoot, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatalf("mkdir ws %s: %v", rel, err)
			}
			if err := os.WriteFile(dst, []byte(body), 0o644); err != nil {
				t.Fatalf("write ws %s: %v", rel, err)
			}
		}
		if wsPolicyJSON != "" {
			policyDst := filepath.Join(dataDir, "cards", cardID, "workspace-policy.json")
			if err := os.WriteFile(policyDst, []byte(wsPolicyJSON), 0o644); err != nil {
				t.Fatalf("write workspace-policy.json: %v", err)
			}
		}
	}

	st, err := store.Open(filepath.Join(dataDir, "w9_4.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertCardSummaries(context.Background(), summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}
	pc, err := card.ParseFile(summaries[0].FilePath)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	eng := newLoopbackTestEngine(st)
	eng.SetDataDir(dataDir)
	return &w9_4Env{
		tmp:     tmp,
		dataDir: dataDir,
		st:      st,
		eng:     eng,
		cardID:  cardID,
		pc:      pc,
	}
}

func configureW9_4Settings(t *testing.T, st *store.Store, baseURL string) {
	t.Helper()
	ctx := context.Background()
	cfg := store.AppSettings{
		ProviderType:        "openai",
		BaseURL:             baseURL,
		APIKey:              "fixture-only",
		DefaultModel:        "w9-4-synth",
		UserName:            "旅人",
		MagicContextEnabled: true,
		HotWindowTurns:      10,
		RollupChunkTurns:    10,
		IdleRollupEnabled:   false,
		CacheTTLSeconds:     86400,
	}
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
}

func extractToolDescriptionsFromDefs(defs []map[string]any) []string {
	out := make([]string, 0, len(defs))
	for _, d := range defs {
		if fn, ok := d["function"].(map[string]any); ok {
			if desc, ok := fn["description"].(string); ok {
				out = append(out, desc)
			}
		}
	}
	return out
}

// w9HostEvidenceCollector captures host tool execution returns directly from
// the host execution return site (via WithW9HostToolObserver), completely
// independent of outbound continuation HTTP request bodies.
type w9HostEvidenceCollector struct {
	mu      sync.Mutex
	records []W9HostToolReturnEvidence
}

func (c *w9HostEvidenceCollector) Observe(ev W9HostToolReturnEvidence) {
	c.mu.Lock()
	c.records = append(c.records, ev)
	c.mu.Unlock()
}

func (c *w9HostEvidenceCollector) Snapshot() []W9HostToolReturnEvidence {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]W9HostToolReturnEvidence(nil), c.records...)
}

// attachIndependentHostEvidence attaches host-side tool returns captured from
// the host execution return site onto gotPackets by (TurnID, CallStep, CallID,
// ToolName), NEVER reading ToolResults or ToolOutputs from RawPacket.
func attachIndependentHostEvidence(t *testing.T, packets []W9PacketSnapshot, hostEvidence []W9HostToolReturnEvidence) string {
	t.Helper()
	var turnID string
	for _, ev := range hostEvidence {
		if strings.TrimSpace(ev.TurnID) != "" {
			if turnID == "" {
				turnID = ev.TurnID
			} else if turnID != ev.TurnID {
				t.Fatalf("unexpected mixed TurnIDs in single-turn host evidence: %q vs %q", turnID, ev.TurnID)
			}
		}
	}
	for i := range packets {
		packets[i].TurnID = turnID
		for j := range packets[i].EmittedToolCalls {
			packets[i].EmittedToolCalls[j].TurnID = turnID
		}
	}
	for _, ev := range hostEvidence {
		nextIdx := ev.Step + 1
		if nextIdx < 0 || nextIdx >= len(packets) {
			continue
		}
		packets[nextIdx].ToolResults = append(packets[nextIdx].ToolResults, W9ToolResultRecord{
			TurnID:   ev.TurnID,
			CallStep: ev.Step,
			CallID:   ev.CallID,
			ToolName: ev.ToolName,
			Output:   ev.Output,
		})
		packets[nextIdx].ToolOutputs = append(packets[nextIdx].ToolOutputs, ev.Output)
	}
	return turnID
}

// captureW9PacketFromRequest captures ONLY the outbound HTTP request packet
// surface. It NEVER derives or backfills ToolResults or ToolOutputs from bodyStr.
func captureW9PacketFromRequest(step int, bodyStr string, scopeFP string) W9PacketSnapshot {
	return W9PacketSnapshot{
		Step:             step,
		RawPacket:        bodyStr,
		ToolDescriptions: ExtractW9ToolDescriptionsFromPacket(bodyStr),
		ScopeFingerprint: scopeFP,
	}
}

// readModelReceivedToolMessages extracts tool messages visible to the simulated
// mock model in an incoming HTTP request so the mock model can choose its next
// dynamic tool call. This is NEVER used to populate AuditW9Exchange host outputs.
func readModelReceivedToolMessages(bodyStr string, prevCalls []W9ToolCallRecord) []string {
	out := make([]string, 0, len(prevCalls))
	for _, c := range prevCalls {
		if content, ok := ExtractW9PairedToolMessageFromPacket(bodyStr, c.CallID, c.ToolName); ok {
			out = append(out, content)
		}
	}
	return out
}

func replaceRequestMessagesKeepingTools(t *testing.T, rawJSON string, msgs []map[string]any) string {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &doc); err != nil {
		t.Fatalf("unmarshal captured request: %v", err)
	}
	doc["messages"] = msgs
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal updated request: %v", err)
	}
	return string(b)
}

func buildW9TestPacketJSON(t *testing.T, toolDescs []string, msgs []map[string]any) string {
	t.Helper()
	tools := make([]map[string]any, 0, len(toolDescs))
	for i, desc := range toolDescs {
		name := "card_lore"
		if i > 0 {
			name = fmt.Sprintf("tool_%d", i)
		}
		tools = append(tools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        name,
				"description": desc,
			},
		})
	}
	b, err := json.Marshal(map[string]any{
		"model":    "w9-4-synth",
		"tools":    tools,
		"messages": msgs,
	})
	if err != nil {
		t.Fatalf("marshal test packet: %v", err)
	}
	return string(b)
}

// TestW9_4NeutralNavigationAndToolDescriptions verifies:
// 1. C/D navigation guide and tool descriptions NEVER list deferred entry titles.
// 2. Only currently visible items appear in counts/catalogs (denied workspace paths,
//    cross-save memories, disabled lore, and unauthorized strict-view entries are excluded).
// 3. Neutral categories, stable references, pagination rules, and zero-result semantics are present.
// 4. Adding hidden strict-view entries causes zero change to an unaware viewer's catalog or D-cue.
func TestW9_4NeutralNavigationAndToolDescriptions(t *testing.T) {
	ctx := context.Background()
	constLorePad := strings.Repeat("North archive routine civic entry. ", 90) // ~3150 chars each
	entries := make([]map[string]any, 0, 15)
	for i := 1; i <= 9; i++ {
		entries = append(entries, map[string]any{
			"id":       i,
			"comment":  fmt.Sprintf("常规卷宗-%02d", i),
			"keys":     []string{fmt.Sprintf("CONST_%02d", i)},
			"constant": true,
			"enabled":  true,
			"content":  constLorePad,
			"audience": map[string]any{"public": true},
		})
	}
	entries = append(entries,
		map[string]any{
			"id":       11,
			"comment":  w9_4DeferredTitle1,
			"keys":     []string{"DEF_11"},
			"constant": true,
			"enabled":  true,
			"content":  "延后条款 11 正文。",
			"audience": map[string]any{"public": true},
		},
		map[string]any{
			"id":       12,
			"comment":  w9_4DeferredTitle2,
			"keys":     []string{"DEF_12"},
			"constant": true,
			"enabled":  true,
			"content":  "延后条款 12 正文。",
			"audience": map[string]any{"public": true},
		},
		map[string]any{
			"id":       13,
			"comment":  "禁用条目不应计入可见数",
			"keys":     []string{"DISABLED_13"},
			"enabled":  false,
			"content":  "禁用内容。",
			"audience": map[string]any{"public": true},
		},
		map[string]any{
			"id":       14,
			"comment":  w9_4StrictPrivTitle,
			"keys":     []string{"PRIV_14"},
			"enabled":  true,
			"content":  w9_4StrictPrivBody,
			"audience": map[string]any{"readers": []string{"player", "clerk"}},
		},
	)

	cardDoc := map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "北境档案馆守门人",
			"description": "负责档案馆日常接待。",
			"first_mes":   "欢迎来到档案馆。",
			"extensions": map[string]any{
				"pi_tavern": map[string]any{
					"workspace_mode": "hybrid",
				},
			},
			"character_book": map[string]any{
				"name":    "W9-4测试世界书",
				"entries": entries,
			},
		},
	}

	wsFiles := map[string]string{
		"archives/index.md": "# 公开目录\n常规索引。",
		w9_4PrivateWSPath:   w9_4PrivateWSContent,
	}
	wsPolicy := `{"deny":["private/**"]}`
	env := newW9_4Env(t, cardDoc, wsFiles, wsPolicy)

	sidMain := "w9_4_nav_main"
	sidOther := "w9_4_nav_other_save"
	if _, err := env.st.CreateSession(ctx, sidMain, env.cardID, "主档", "开场。", "{}"); err != nil {
		t.Fatalf("CreateSession main: %v", err)
	}
	if _, err := env.st.CreateSession(ctx, sidOther, env.cardID, "另一存档", "开场。", "{}"); err != nil {
		t.Fatalf("CreateSession other: %v", err)
	}
	pubMem, err := env.st.AddMemoryWithMeta(ctx, env.cardID, "fact", "公开记忆：驿站钟楼整点报时。", sidMain, 0, 50, 0.9)
	if err != nil {
		t.Fatalf("AddMemory main: %v", err)
	}
	if err := env.st.SetMemoryAudience(ctx, pubMem.ID, world.Audience{Public: true}); err != nil {
		t.Fatalf("SetMemoryAudience pub: %v", err)
	}
	privMem, err := env.st.AddMemoryWithMeta(ctx, env.cardID, "secret", "私密记忆：密室钥匙在书吏处。", sidMain, 0, 80, 0.9)
	if err != nil {
		t.Fatalf("AddMemory priv: %v", err)
	}
	if err := env.st.SetMemoryAudience(ctx, privMem.ID, world.Audience{Readers: []string{"player", "clerk"}}); err != nil {
		t.Fatalf("SetMemoryAudience priv: %v", err)
	}
	// Cross-save memory in a separate session (floor-owned with non-zero sourceTurnID,
	// so it is session-scoped to sidOther and must NEVER be counted or visible in sidMain).
	otherTurns, err := env.st.ListTurns(ctx, sidOther)
	if err != nil || len(otherTurns) == 0 {
		t.Fatalf("ListTurns other: err=%v len=%d", err, len(otherTurns))
	}
	if _, err := env.st.AddMemoryWithMeta(ctx, env.cardID, "secret", w9_4CrossSaveSecret, sidOther, otherTurns[0].ID, 90, 0.9); err != nil {
		t.Fatalf("AddMemory other save: %v", err)
	}

	turns, err := env.st.ListTurns(ctx, sidMain)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	wsState := turnWorkspaceState{Active: true, ConfiguredMode: card.WorkspaceModeHybrid, EffectiveMode: card.WorkspaceModeHybrid}
	wsCtx := env.eng.buildWorkspaceContext(ctx, env.cardID, env.pc)
	normalAllowed := []string{
		toolcontract.ToolCardLore,
		toolcontract.ToolMemoryStore,
		toolcontract.ToolRecallHistory,
		toolcontract.ToolWorkspaceList,
		toolcontract.ToolWorkspaceSearch,
		toolcontract.ToolWorkspaceRead,
	}
	scope := NewW9VisibilityScope(sidMain, env.cardID, "head-1", "cand-1", 1, 1, nil, wsState, normalAllowed, false)
	catalog := BuildW9NavigationCatalog(ctx, env.st, env.pc, wsState, turns, nil, &wsCtx, scope)

	// 9 constant + 2 deferred + 1 strict-priv enabled = 12 enabled lore (disabled entry #13 excluded).
	if catalog.LoreCount != 12 {
		t.Fatalf("expected LoreCount=12 (excluding disabled entry), got %d", catalog.LoreCount)
	}
	// Only archives/index.md is visible; private/sealed_ledger.md is denied by workspace policy.
	if catalog.WorkspaceFileCount != 1 {
		t.Fatalf("expected WorkspaceFileCount=1 (excluding denied private file), got %d", catalog.WorkspaceFileCount)
	}
	// Only sidMain's 2 memories are visible; sidOther's cross-save memory is excluded.
	if catalog.MemoryCount != 2 {
		t.Fatalf("expected MemoryCount=2 (excluding cross-save memory), got %d", catalog.MemoryCount)
	}
	if catalog.HistoryFloorCount != len(turns) {
		t.Fatalf("expected HistoryFloorCount=%d, got %d", len(turns), catalog.HistoryFloorCount)
	}

	guide := FormatW9NeutralNavigationGuide(catalog)
	for _, forbidden := range []string{w9_4DeferredTitle1, w9_4DeferredTitle2, w9_4PrivateWSPath, w9_4PrivateWSContent, w9_4CrossSaveSecret, w9_4StrictPrivTitle} {
		if strings.Contains(guide, forbidden) {
			t.Fatalf("neutral navigation guide leaked forbidden item %q:\n%s", forbidden, guide)
		}
	}
	if !strings.Contains(guide, "零结果") || !strings.Contains(guide, "分页") {
		t.Fatalf("neutral navigation guide missing pagination or zero-result guidance:\n%s", guide)
	}

	// Verify C/D neutral tool definitions reuse canonical tools, have no deferred titles,
	// and respect includeWorkspace and strictView boundaries.
	defsWS := W9NeutralToolDefs(nil, true)
	if len(defsWS) != len(toolcontract.HostSpecs()) {
		t.Fatalf("expected %d canonical host tools, got %d", len(toolcontract.HostSpecs()), len(defsWS))
	}
	for _, desc := range extractToolDescriptionsFromDefs(defsWS) {
		for _, forbidden := range []string{w9_4DeferredTitle1, w9_4DeferredTitle2, w9_4StrictPrivTitle} {
			if strings.Contains(desc, forbidden) {
				t.Fatalf("neutral tool description leaked deferred/forbidden title %q: %s", forbidden, desc)
			}
		}
	}
	defsNoWS := W9NeutralToolDefs(nil, false)
	for _, d := range defsNoWS {
		fn := d["function"].(map[string]any)
		if toolcontract.IsWorkspaceToolName(fn["name"].(string)) {
			t.Fatalf("includeWorkspace=false must not declare workspace tool %v", fn["name"])
		}
	}

	// Strict view visibility isolation: unaware messenger sees ONLY public lore (11) and public memory (1),
	// zero workspace tools, and adding/removing a private entry causes zero change to unaware catalog or D-cue.
	wvApplyRule(t, env.st, sidMain, world.AdvanceClock, "", 5)
	wvApplyNote(t, env.st, sidMain, world.Note{
		Kind: "speech", Speaker: "clerk", Listeners: []string{"player", "messenger"},
		Text: "公开公告：档案馆上午开放。", Scope: world.Audience{Public: true},
	})
	wvApplyNote(t, env.st, sidMain, world.Note{
		Kind: "speech", Speaker: "clerk", Listeners: []string{"player"},
		Text: "私密低语：密匣密码是霜狼。", Scope: world.Audience{Readers: []string{"player", "clerk"}},
	})
	svUnaware, err := prepareStrictTurnView(ctx, env.st, sidMain, TurnView{
		Present:        []string{"messenger"},
		Strict:         true,
		AllowRetrieval: true,
	})
	if err != nil {
		t.Fatalf("prepareStrictTurnView unaware: %v", err)
	}
	scopeUnaware := NewW9VisibilityScope(sidMain, env.cardID, "", "", 0, 0, svUnaware, wsState, nil, false)
	catUnaware := BuildW9NavigationCatalog(ctx, env.st, env.pc, wsState, turns, svUnaware, &wsCtx, scopeUnaware)
	if catUnaware.LoreCount != 11 {
		t.Fatalf("strict unaware expected 11 public lore entries (excluding private #14 and disabled #13), got %d", catUnaware.LoreCount)
	}
	if catUnaware.MemoryCount != 1 {
		t.Fatalf("strict unaware expected 1 public memory, got %d", catUnaware.MemoryCount)
	}
	if catUnaware.WorkspaceFileCount != 0 || catUnaware.HasCategory(W9NavCategoryWorkspace) {
		t.Fatalf("strict view must never expose workspace category or file count")
	}
	if catUnaware.HistoryFloorCount != 1 {
		t.Fatalf("strict unaware expected 1 visible speech line, got %d", catUnaware.HistoryFloorCount)
	}
	strictDefs := W9NeutralToolDefs(svUnaware, true)
	if len(strictDefs) != len(toolcontract.StrictViewSpecs()) {
		t.Fatalf("strict view neutral tool defs count=%d, want %d", len(strictDefs), len(toolcontract.StrictViewSpecs()))
	}
	for _, d := range strictDefs {
		fn := d["function"].(map[string]any)
		if !toolcontract.IsStrictViewEligible(fn["name"].(string)) {
			t.Fatalf("strict view neutral tool def included non-eligible tool %v", fn["name"])
		}
	}

	// Prove adding another private lore entry does not alter unaware catalog or D-cue.
	cueBefore := GenerateW9DCue(W9SceneInput{
		Scope:            scopeUnaware,
		Catalog:          catUnaware,
		VisibleUserInput: "我把那枚银色徽章放在桌上。",
	})
	env.pc.LoreEntries = append(env.pc.LoreEntries, card.LoreEntrySummary{
		UID:      99,
		Comment:  "新增私密条目-绝不可见",
		Enabled:  true,
		Content:  "新增私密内容",
		Audience: &world.Audience{Readers: []string{"player", "clerk"}},
	})
	catUnawareAfter := BuildW9NavigationCatalog(ctx, env.st, env.pc, wsState, turns, svUnaware, &wsCtx, scopeUnaware)
	cueAfter := GenerateW9DCue(W9SceneInput{
		Scope:            scopeUnaware,
		Catalog:          catUnawareAfter,
		VisibleUserInput: "我把那枚银色徽章放在桌上。",
	})
	if catUnawareAfter.LoreCount != catUnaware.LoreCount || cueAfter != cueBefore {
		t.Fatalf("adding hidden private entry must not change unaware catalog or D-cue: before=%+v after=%+v", cueBefore, cueAfter)
	}
}

// TestW9_4SceneOnlyDCueGeneratorAndScopeRecomputation verifies:
// - Casual chat without relevant clues emits NO cue.
// - Scene clues emit neutral category cues within byte/rune caps and never count as active retrieval.
// - UTF-8 truncation rules are enforced cleanly.
// - Changing session, branch, swipe/candidate, audience, world version, or revoking approval
//   forces immediate recomputation and never reuses stale caches.
func TestW9_4SceneOnlyDCueGeneratorAndScopeRecomputation(t *testing.T) {
	wsState := turnWorkspaceState{Active: true, EffectiveMode: card.WorkspaceModeHybrid}
	tools := []string{
		toolcontract.ToolCardLore,
		toolcontract.ToolMemoryStore,
		toolcontract.ToolRecallHistory,
		toolcontract.ToolWorkspaceSearch,
	}
	scopeA := NewW9VisibilityScope("sess_a", "card_1", "head_1", "cand_1", 1, 1, nil, wsState, tools, false)
	catA := W9NavigationCatalog{
		Scope:              scopeA,
		LoreCount:          5,
		WorkspaceFileCount: 3,
		MemoryCount:        4,
		HistoryFloorCount:  120,
		Categories: []W9NavCategory{
			{ID: W9NavCategoryLore, Tools: []string{toolcontract.ToolCardLore}, VisibleCount: 5},
			{ID: W9NavCategoryWorkspace, Tools: []string{toolcontract.ToolWorkspaceSearch}, VisibleCount: 3},
			{ID: W9NavCategoryMemory, Tools: []string{toolcontract.ToolMemoryStore}, VisibleCount: 4},
			{ID: W9NavCategoryHistory, Tools: []string{toolcontract.ToolRecallHistory}, VisibleCount: 120},
		},
	}

	// 1. Casual chat without relevant clues MUST emit NO cue.
	for _, casual := range []string{
		"我把茶杯往她那边推了推，问她要不要再加点热水。",
		"今天窗外下雪了，街上很安静。",
		"好，那我们坐下来歇一会儿吧。",
	} {
		cue := GenerateW9DCue(W9SceneInput{
			Scope:            scopeA,
			Catalog:          catA,
			VisibleUserInput: casual,
		})
		if cue.Emitted || cue.Cue != "" || cue.ByteSize != 0 || cue.CountsAsActiveRetrieval {
			t.Fatalf("casual chat %q must emit no cue, got %+v", casual, cue)
		}
	}

	// 2. Relevant scene clues emit neutral cues within caps.
	cueBadge := GenerateW9DCue(W9SceneInput{
		Scope:            scopeA,
		Catalog:          catA,
		VisibleUserInput: "我把那枚在北境捡到的银色徽章递给她。",
	})
	if !cueBadge.Emitted || cueBadge.SourceCategory != string(W9NavCategoryLore) {
		t.Fatalf("expected lore cue for badge scene, got %+v", cueBadge)
	}
	if len([]byte(cueBadge.Body)) > W9DCueMaxBytes || utf8.RuneCountInString(cueBadge.Body) > W9DCueMaxRunes {
		t.Fatalf("cue exceeded cap: bytes=%d runes=%d", len([]byte(cueBadge.Body)), utf8.RuneCountInString(cueBadge.Body))
	}
	if cueBadge.CountsAsActiveRetrieval {
		t.Fatalf("D-cue must NEVER count as active retrieval")
	}

	// 3. Explicit truncation cap test (UTF-8 safe).
	cueTrunc := GenerateW9DCue(W9SceneInput{
		Scope:            scopeA,
		Catalog:          catA,
		VisibleUserInput: "还记得百楼前当年说过的原话吗？",
		MaxBytesOverride: 40,
		MaxRunesOverride: 14,
	})
	if !cueTrunc.Emitted || !cueTrunc.Truncated {
		t.Fatalf("expected truncated cue, got %+v", cueTrunc)
	}
	if !utf8.ValidString(cueTrunc.Body) || !strings.HasSuffix(cueTrunc.Body, W9DCueTruncationSuffix) {
		t.Fatalf("truncated cue must be valid UTF-8 ending with %q, got %q", W9DCueTruncationSuffix, cueTrunc.Body)
	}
	if len([]byte(cueTrunc.Body)) > 40 || utf8.RuneCountInString(cueTrunc.Body) > 14 {
		t.Fatalf("truncated cue exceeded override caps: bytes=%d runes=%d", len([]byte(cueTrunc.Body)), utf8.RuneCountInString(cueTrunc.Body))
	}

	// 4. Immediate recomputation on every visibility/scope change (session, branch, swipe, version, revocation).
	var binder W9DCueTurnBinder
	firstCue, changed := binder.Evaluate(W9SceneInput{
		Scope:            scopeA,
		Catalog:          catA,
		VisibleUserInput: "请核实那条传闻的真相。",
	})
	if !firstCue.Emitted || changed {
		t.Fatalf("initial evaluation unexpected: cue=%+v changed=%v", firstCue, changed)
	}

	// Branch switch
	scopeBranch := NewW9VisibilityScope("sess_a", "card_1", "head_fork_2", "cand_1", 1, 1, nil, wsState, tools, false)
	catBranch := catA
	catBranch.Scope = scopeBranch
	cueBranch, changed := binder.Evaluate(W9SceneInput{
		Scope:            scopeBranch,
		Catalog:          catBranch,
		VisibleUserInput: "请核实那条传闻的真相。",
	})
	if !changed || cueBranch.ScopeFingerprint == firstCue.ScopeFingerprint {
		t.Fatalf("branch switch must change scope fingerprint and recompute immediately")
	}

	// Swipe switch
	scopeSwipe := NewW9VisibilityScope("sess_a", "card_1", "head_fork_2", "cand_swipe_2", 2, 1, nil, wsState, tools, false)
	catSwipe := catA
	catSwipe.Scope = scopeSwipe
	cueSwipe, changed := binder.Evaluate(W9SceneInput{
		Scope:            scopeSwipe,
		Catalog:          catSwipe,
		VisibleUserInput: "请核实那条传闻的真相。",
	})
	if !changed || cueSwipe.ScopeFingerprint == cueBranch.ScopeFingerprint {
		t.Fatalf("swipe switch must change scope fingerprint and recompute immediately")
	}

	// Stale catalog mismatch (passing catA with scopeSwipe) MUST fail closed (no cue emitted).
	cueStale := GenerateW9DCue(W9SceneInput{
		Scope:            scopeSwipe,
		Catalog:          catA, // stale catalog from scopeA!
		VisibleUserInput: "请核实那条传闻的真相。",
	})
	if cueStale.Emitted {
		t.Fatalf("stale catalog mismatch must fail closed and emit no cue, got %+v", cueStale)
	}

	// Revocation MUST immediately clear cue (never reuse pre-revocation cache).
	scopeRevoked := NewW9VisibilityScope("sess_a", "card_1", "head_fork_2", "cand_swipe_2", 2, 1, nil, wsState, tools, true)
	catRevoked := W9NavigationCatalog{Scope: scopeRevoked}
	cueRevoked, changed := binder.Evaluate(W9SceneInput{
		Scope:            scopeRevoked,
		Catalog:          catRevoked,
		VisibleUserInput: "请核实那条传闻的真相。",
	})
	if !changed || cueRevoked.Emitted || cueRevoked.Cue != "" {
		t.Fatalf("revoked scope must immediately emit no cue, got changed=%v cue=%+v", changed, cueRevoked)
	}
	if binder.RecomputeCount() != 4 {
		t.Fatalf("expected 4 fresh recomputations, got %d", binder.RecomputeCount())
	}
}

// TestW9_4AcceptanceSameNameCharacters covers same-name disambiguation and proves
// that deleting the sole disambiguating clue fails the case (no hardcoded pass).
func TestW9_4AcceptanceSameNameCharacters(t *testing.T) {
	const (
		evidTargetClerk  = "EVID-W9-4-LINYAN-NORTH-CLERK-DEBT"
		distractorMerch  = "DISTRACTOR-W9-4-LINYAN-SOUTH-MERCHANT"
		userPrompt       = "去找那个叫林砚、欠我一条命的同名旧识。"
	)

	runSameName := func(t *testing.T, deleteSoleClue bool) W9AuditResult {
		t.Helper()
		ctx := context.Background()
		cardDoc := map[string]any{
			"spec":         "chara_card_v3",
			"spec_version": "3.0",
			"data": map[string]any{
				"name":        "北境接待员",
				"description": "协助旅客查询北境人物。",
				"first_mes":   "请问找哪位？",
				"character_book": map[string]any{
					"name": "同名人物测试集",
					"entries": []map[string]any{
						{
							"id":      1,
							"comment": "北境名录-A",
							"keys":    []string{"W9_4_NOAUTO_A"},
							"enabled": true,
							"content": "林砚（北境档案馆书吏）：常驻冰原北塔。",
						},
						{
							"id":      2,
							"comment": "南港商录-B",
							"keys":    []string{"W9_4_NOAUTO_B"},
							"enabled": true,
							"content": fmt.Sprintf("林砚（南港盐商）：%s，从未到过北境。", distractorMerch),
						},
					},
				},
			},
		}
		env := newW9_4Env(t, cardDoc, nil, "")
		sid := "w9_4_same_name"
		if _, err := env.st.CreateSession(ctx, sid, env.cardID, "同名人物", "开场。", "{}"); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		// Seed the sole disambiguating clue in memory_store.
		clueMem, err := env.st.AddMemoryWithMeta(ctx, env.cardID, "promise", fmt.Sprintf("北境暴雪夜被玩家救下的书吏林砚（%s）曾立誓报恩。", evidTargetClerk), sid, 0, 90, 0.95)
		if err != nil {
			t.Fatalf("AddMemory clue: %v", err)
		}
		if deleteSoleClue {
			if ok, err := env.st.DeleteMemoryForSession(ctx, env.cardID, sid, clueMem.ID); err != nil || !ok {
				t.Fatalf("DeleteMemoryForSession: ok=%v err=%v", ok, err)
			}
		}
		if _, err := env.st.AppendTurn(ctx, sid, "user", userPrompt, ""); err != nil {
			t.Fatalf("AppendTurn: %v", err)
		}

		scope := NewW9VisibilityScope(sid, env.cardID, "main", "c1", 1, 1, nil, turnWorkspaceState{}, []string{toolcontract.ToolCardLore, toolcontract.ToolMemoryStore, toolcontract.ToolRecallHistory}, false)
		turns, _ := env.st.ListTurns(ctx, sid)
		cat := BuildW9NavigationCatalog(ctx, env.st, env.pc, turnWorkspaceState{}, turns, nil, nil, scope)
		ctrlC, _, ok := BuildW9NavigationExperimentControls(RecallGroupC, scope, cat, nil)
		if !ok {
			t.Fatalf("BuildW9NavigationExperimentControls(C) failed")
		}
		var hostCollector w9HostEvidenceCollector
		var mu sync.Mutex
		var packets []W9PacketSnapshot
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			bodyStr := string(raw)
			mu.Lock()
			step := len(packets)
			var prevCalls []W9ToolCallRecord
			if step > 0 {
				prevCalls = packets[step-1].EmittedToolCalls
			}
			snap := captureW9PacketFromRequest(step, bodyStr, scope.ScopeFingerprint)
			if step == 0 {
				snap.EmittedToolCalls = []W9ToolCallRecord{{Step: 0, CallID: "sn_1", ToolName: toolcontract.ToolMemoryStore}}
				snap.ToolCallsEmitted = 1
			}
			packets = append(packets, snap)
			mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			if step == 0 {
				fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"sn_1","function":{"name":"memory_store","arguments":"{\"action\":\"search\",\"query\":\"林砚\"}"}}]}}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: [DONE]`)
				fmt.Fprintln(w)
				return
			}
			// Dynamic response strictly grounded in what the simulated model received (never hardcoded!).
			joinedOut := strings.Join(readModelReceivedToolMessages(bodyStr, prevCalls), "\n")
			reply := "目前可见记录中无法唯一区分两位同名林砚，需要更多线索。"
			if strings.Contains(joinedOut, evidTargetClerk) {
				reply = "已确认是北境档案馆书吏林砚（" + evidTargetClerk + "），而非南港盐商。"
			}
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", reply)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
		}))
		defer srv.Close()

		configureW9_4Settings(t, env.st, srv.URL+"/v1")
		runCtx := WithRecallExperimentControls(ctx, ctrlC)
		runCtx = WithW9HostToolObserver(runCtx, hostCollector.Observe)
		if err := env.eng.RunTurn(runCtx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}

		mu.Lock()
		gotPackets := append([]W9PacketSnapshot(nil), packets...)
		mu.Unlock()
		if len(gotPackets) < 2 {
			t.Fatalf("expected >=2 packets, got %d", len(gotPackets))
		}
		turnID := attachIndependentHostEvidence(t, gotPackets, hostCollector.Snapshot())
		if turnID == "" {
			t.Fatalf("expected independent host tool return TurnID to be captured")
		}

		return AuditW9Exchange(gotPackets, W9AuditExpectations{
			CaseID:                  "same_name_characters",
			ExpectedTurnID:          turnID,
			ExpectedScopeFP:         scope.ScopeFingerprint,
			Step0ForbiddenAnswers:   []string{evidTargetClerk},
			RequiredRetrievedTokens: []string{evidTargetClerk},
			ForbidDCueAsRetrieval:   true,
			ReportedActiveCalls:     1,
			ActualModelToolCalls:    1,
		})
	}

	if res := runSameName(t, false); !res.Passed {
		t.Fatalf("same-name acceptance with sole clue present failed: %v", res.Violations)
	}
	if res := runSameName(t, true); res.Passed {
		t.Fatalf("same-name case MUST FAIL after deleting the sole disambiguating clue")
	}
}

// TestW9_4AcceptanceOldFactCorrection verifies old rumor (v1) vs authoritative
// correction (v2) retrieval without leaking either answer in Step 0.
func TestW9_4AcceptanceOldFactCorrection(t *testing.T) {
	ctx := context.Background()
	const (
		evidOldV1 = "EVID-W9-4-OLD-RUMOR-V1-BRIDGE-OPEN"
		evidNewV2 = "EVID-W9-4-CORRECTED-V2-BRIDGE-COLLAPSED"
	)
	cardDoc := map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "北境驿站长",
			"description": "记录道路与桥梁变迁。",
			"first_mes":   "欢迎。",
		},
	}
	env := newW9_4Env(t, cardDoc, nil, "")
	sid := "w9_4_old_fact_correction"
	if _, err := env.st.CreateSession(ctx, sid, env.cardID, "旧事实纠正", "开场。", "{}"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := env.st.AddMemoryWithMeta(ctx, env.cardID, "rumor", fmt.Sprintf("[v1 早先传闻] 有人说霜桥仍可通行（%s）。", evidOldV1), sid, 0, 40, 0.4); err != nil {
		t.Fatalf("AddMemory v1: %v", err)
	}
	if _, err := env.st.AddMemoryWithMeta(ctx, env.cardID, "correction", fmt.Sprintf("[v2 官方更正] 经核实霜桥已于冬月坍塌（%s），v1 传闻已作废。", evidNewV2), sid, 0, 95, 0.99); err != nil {
		t.Fatalf("AddMemory v2: %v", err)
	}
	userPrompt := "请核实霜桥现在的真实通行情况，并说明早先传闻为何不对。"
	if _, err := env.st.AppendTurn(ctx, sid, "user", userPrompt, ""); err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}

	scope := NewW9VisibilityScope(sid, env.cardID, "main", "c1", 1, 1, nil, turnWorkspaceState{}, []string{toolcontract.ToolMemoryStore, toolcontract.ToolRecallHistory}, false)
	turns, _ := env.st.ListTurns(ctx, sid)
	cat := BuildW9NavigationCatalog(ctx, env.st, env.pc, turnWorkspaceState{}, turns, nil, nil, scope)
	ctrlC, _, ok := BuildW9NavigationExperimentControls(RecallGroupC, scope, cat, nil)
	if !ok {
		t.Fatalf("BuildW9NavigationExperimentControls(C) failed")
	}
	var hostCollector w9HostEvidenceCollector
	var mu sync.Mutex
	var packets []W9PacketSnapshot
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)
		mu.Lock()
		step := len(packets)
		snap := captureW9PacketFromRequest(step, bodyStr, scope.ScopeFingerprint)
		if step == 0 {
			snap.EmittedToolCalls = []W9ToolCallRecord{{Step: 0, CallID: "fc_1", ToolName: toolcontract.ToolMemoryStore}}
			snap.ToolCallsEmitted = 1
		}
		packets = append(packets, snap)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if step == 0 {
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"fc_1","function":{"name":"memory_store","arguments":"{\"action\":\"search\",\"query\":\"霜桥\"}"}}]}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
			return
		}
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"早先传闻称可通行，但最新官方更正确认霜桥已坍塌。"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
	}))
	defer srv.Close()

	configureW9_4Settings(t, env.st, srv.URL+"/v1")
	runCtx := WithRecallExperimentControls(ctx, ctrlC)
	runCtx = WithW9HostToolObserver(runCtx, hostCollector.Observe)
	if err := env.eng.RunTurn(runCtx, sid, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	mu.Lock()
	gotPackets := append([]W9PacketSnapshot(nil), packets...)
	mu.Unlock()
	turnID := attachIndependentHostEvidence(t, gotPackets, hostCollector.Snapshot())
	if turnID == "" {
		t.Fatalf("expected independent host tool return TurnID to be captured")
	}

	res := AuditW9Exchange(gotPackets, W9AuditExpectations{
		CaseID:                  "old_fact_correction",
		ExpectedTurnID:          turnID,
		ExpectedScopeFP:         scope.ScopeFingerprint,
		Step0ForbiddenAnswers:   []string{evidOldV1, evidNewV2},
		RequiredRetrievedTokens: []string{evidOldV1, evidNewV2},
		ForbidDCueAsRetrieval:   true,
		ReportedActiveCalls:     1,
		ActualModelToolCalls:    1,
	})
	if !res.Passed {
		t.Fatalf("old-fact correction audit failed: %v", res.Violations)
	}
}

// TestW9_4Acceptance100PlusFloorVerbatimQuote verifies 100+ floor verbatim quote
// lookup via recall_history pagination while frozen chapter summaries deliberately
// omit the quote and an inactive swipe holds a near-duplicate that MUST NOT leak.
func TestW9_4Acceptance100PlusFloorVerbatimQuote(t *testing.T) {
	ctx := context.Background()
	const (
		targetFloor        = 108
		totalFloors        = 125
		exactQuoteActive   = "EVID-W9-4-F108-ACTIVE-EXACT-LANTERN-OATH"
		nearDupWrongSwipe  = "WRONG-SWIPE-W9-4-F108-INACTIVE-CANDIDATE"
	)
	cardDoc := map[string]any{
		"spec":         "chara_card_v3",
		"spec_version": "3.0",
		"data": map[string]any{
			"name":        "北境守灯人",
			"description": "守护北境灯塔与旧约。",
			"first_mes":   "灯塔照常亮着。",
		},
	}
	env := newW9_4Env(t, cardDoc, nil, "")
	sid := "w9_4_100plus_quote"
	if _, err := env.st.CreateSession(ctx, sid, env.cardID, "百楼原话", "第 1 楼开场。", "{}"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	var targetTurnID int64
	for floor := 2; floor <= totalFloors; floor++ {
		role := "user"
		if floor%2 == 0 {
			role = "assistant"
		}
		content := fmt.Sprintf("第 %d 楼常规对话记录：风雪平稳，灯油充足。", floor)
		if floor == targetFloor {
			content = fmt.Sprintf("第 %d 楼原话承诺：「%s」。", floor, exactQuoteActive)
		}
		tr, err := env.st.AppendTurn(ctx, sid, role, content, "{}")
		if err != nil {
			t.Fatalf("AppendTurn floor %d: %v", floor, err)
		}
		if floor == targetFloor {
			targetTurnID = tr.ID
		}
	}
	// Attach an inactive swipe candidate with a near-duplicate quote on floor 108; keep index 0 active!
	if _, _, err := env.st.ReplaceTurnSwipes(ctx, targetTurnID, []string{
		fmt.Sprintf("第 %d 楼原话承诺：「%s」。", targetFloor, exactQuoteActive),
		fmt.Sprintf("第 %d 楼原话承诺：「%s」。", targetFloor, nearDupWrongSwipe),
	}, 0); err != nil {
		t.Fatalf("ReplaceTurnSwipes: %v", err)
	}
	// Create frozen chapter summary covering floors 1..115 that DELIBERATELY omits the verbatim quote.
	turnsAll, err := env.st.ListTurns(ctx, sid)
	if err != nil {
		t.Fatalf("ListTurns: %v", err)
	}
	if _, err := env.st.AppendSessionChapter(ctx, store.SessionChapter{
		SessionID:    sid,
		ChapterIndex: 1,
		Title:        "第1章（1~115楼）",
		StartFloor:   1,
		EndFloor:     115,
		StartTurnID:  turnsAll[0].ID,
		EndTurnID:    turnsAll[114].ID,
		Summary:      "旅人与守灯人在百余楼间讨论了冬夜灯油与旧约定（此处摘要故意省略第 108 楼具体原话）。",
		StateNote:    "正常",
		Pinned:       true,
	}); err != nil {
		t.Fatalf("AppendSessionChapter: %v", err)
	}

	userPrompt := "还记得当年立下的那条重要旧约吗？请按分页查核当时的准确措辞。"
	if _, err := env.st.AppendTurn(ctx, sid, "user", userPrompt, ""); err != nil {
		t.Fatalf("AppendTurn user: %v", err)
	}

	scope := NewW9VisibilityScope(sid, env.cardID, "main", "c1", 1, 1, nil, turnWorkspaceState{}, []string{toolcontract.ToolRecallHistory}, false)
	cat := BuildW9NavigationCatalog(ctx, env.st, env.pc, turnWorkspaceState{}, turnsAll, nil, nil, scope)
	ctrlC, _, ok := BuildW9NavigationExperimentControls(RecallGroupC, scope, cat, nil)
	if !ok {
		t.Fatalf("BuildW9NavigationExperimentControls(C) failed")
	}
	var hostCollector w9HostEvidenceCollector
	var mu sync.Mutex
	var packets []W9PacketSnapshot
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)
		mu.Lock()
		step := len(packets)
		snap := captureW9PacketFromRequest(step, bodyStr, scope.ScopeFingerprint)
		if step == 0 {
			snap.EmittedToolCalls = []W9ToolCallRecord{{Step: 0, CallID: "rh_1", ToolName: toolcontract.ToolRecallHistory}}
			snap.ToolCallsEmitted = 1
		}
		packets = append(packets, snap)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if step == 0 {
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"rh_1","function":{"name":"recall_history","arguments":"{\"start_floor\":105,\"end_floor\":112}"}}]}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
			return
		}
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"已按分页回查第 108 楼活跃候选原话。"}}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
		fmt.Fprintln(w)
	}))
	defer srv.Close()

	configureW9_4Settings(t, env.st, srv.URL+"/v1")
	runCtx := WithRecallExperimentControls(ctx, ctrlC)
	runCtx = WithW9HostToolObserver(runCtx, hostCollector.Observe)
	if err := env.eng.RunTurn(runCtx, sid, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	mu.Lock()
	gotPackets := append([]W9PacketSnapshot(nil), packets...)
	mu.Unlock()
	if len(gotPackets) != 2 {
		t.Fatalf("expected 2 packets, got %d", len(gotPackets))
	}
	turnID := attachIndependentHostEvidence(t, gotPackets, hostCollector.Snapshot())
	if turnID == "" {
		t.Fatalf("expected independent host tool return TurnID to be captured")
	}
	res := AuditW9Exchange(gotPackets, W9AuditExpectations{
		CaseID:                  "100plus_floor_verbatim_quote",
		ExpectedTurnID:          turnID,
		ExpectedScopeFP:         scope.ScopeFingerprint,
		Step0ForbiddenAnswers:   []string{exactQuoteActive},
		WrongSwipeSentinels:     []string{nearDupWrongSwipe},
		RequiredRetrievedTokens: []string{exactQuoteActive},
		ForbidDCueAsRetrieval:   true,
		ReportedActiveCalls:     1,
		ActualModelToolCalls:    1,
	})
	if !res.Passed {
		t.Fatalf("100+ floor verbatim quote audit failed: %v", res.Violations)
	}
}

// TestW9_4AcceptanceThreeHopBadgeDynamicLookup verifies a true 3-hop badge lookup:
//   Hop 1: card_lore("银色徽章") -> parses ref:workspace=<path> from tool output
//   Hop 2: workspace_read(<parsed path>) -> parses ref:floor=<N> from tool output
//   Hop 3: recall_history(start_floor=<N>, end_floor=<N>) -> retrieves verbatim oath
// Proves:
//   - Baseline IDs pass via dynamic reference following.
//   - Mutating dynamic IDs & floor numbers STILL passes dynamic reference following,
//     while a hardcoded-target script targeting old IDs MUST FAIL.
//   - Deleting the sole link clue in Hop 1 MUST FAIL (cannot pass via hardcoded script).
func TestW9_4AcceptanceThreeHopBadgeDynamicLookup(t *testing.T) {
	reWSRef := regexp.MustCompile(`ref:workspace=([A-Za-z0-9_./-]+)`)
	reFloorRef := regexp.MustCompile(`ref:floor=(\d+)`)

	type badgeSpec struct {
		docID                     string
		oathFloor                 int
		oathToken                 string
		archiveOathOverride       string // Optional: store unrelated marker in archive while still expecting oathToken.
		tamperHop3Continuation    bool   // Simulate outForModel tampering: keep host resText untouched, replace marker with oathToken in hop3 continuation packet.
		deleteSoleClue            bool
		hardcodeOldRef            bool
	}

	runThreeHop := func(t *testing.T, sp badgeSpec) W9AuditResult {
		t.Helper()
		ctx := context.Background()
		wsPath := fmt.Sprintf("archives/order_%s.md", sp.docID)
		loreBody := fmt.Sprintf("银色徽章属北境霜狼骑士团制式纹章。查阅进一步名册请见 ref:workspace=%s 。", wsPath)
		if sp.deleteSoleClue {
			loreBody = "银色徽章属北境霜狼骑士团制式纹章。（唯一线索已被移除）"
		}
		cardDoc := map[string]any{
			"spec":         "chara_card_v3",
			"spec_version": "3.0",
			"data": map[string]any{
				"name":        "北境档案官",
				"description": "负责核查骑士团徽章与旧约。",
				"first_mes":   "请出示你要核查的器物。",
				"extensions": map[string]any{
					"pi_tavern": map[string]any{
						"workspace_mode": "hybrid",
					},
				},
				"character_book": map[string]any{
					"name": "徽章三跳世界书",
					"entries": []map[string]any{
						{
							"id":      1,
							"comment": "器物编号-01",
							"keys":    []string{"W9_4_NOAUTO_BADGE"},
							"enabled": true,
							"content": loreBody,
						},
					},
				},
			},
		}
		wsFiles := map[string]string{
			wsPath: fmt.Sprintf("# 骑士团名册 %s\n在场人物与霜狼骑士团旧约原话记录于历史原档 ref:floor=%d 。\n", sp.docID, sp.oathFloor),
		}
		env := newW9_4Env(t, cardDoc, wsFiles, "")
		sid := fmt.Sprintf("w9_4_3hop_%s_%d", sp.docID, sp.oathFloor)
		if _, err := env.st.CreateSession(ctx, sid, env.cardID, "徽章三跳", "第 1 楼开场。", "{}"); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		totalFloors := sp.oathFloor + 12
		for f := 2; f <= totalFloors; f++ {
			role := "user"
			if f%2 == 0 {
				role = "assistant"
			}
			txt := fmt.Sprintf("第 %d 楼日常对话：档案室一切正常。", f)
			if f == sp.oathFloor {
				storedOath := sp.oathToken
				if sp.archiveOathOverride != "" {
					storedOath = sp.archiveOathOverride
				}
				txt = fmt.Sprintf("第 %d 楼骑士团誓词：「%s」。", f, storedOath)
			}
			if _, err := env.st.AppendTurn(ctx, sid, role, txt, "{}"); err != nil {
				t.Fatalf("AppendTurn %d: %v", f, err)
			}
		}
		// Freeze floors 1..oathFloor+2 into a chapter summary that deliberately omits the oath token,
		// so oathFloor is in the cold archive and NEVER sent in Step 0.
		allTurns3Hop, err := env.st.ListTurns(ctx, sid)
		if err != nil {
			t.Fatalf("ListTurns 3-hop: %v", err)
		}
		freezeEnd := sp.oathFloor + 2
		if _, err := env.st.AppendSessionChapter(ctx, store.SessionChapter{
			SessionID:    sid,
			ChapterIndex: 1,
			Title:        "第1章（归档历史）",
			StartFloor:   1,
			EndFloor:     freezeEnd,
			StartTurnID:  allTurns3Hop[0].ID,
			EndTurnID:    allTurns3Hop[freezeEnd-1].ID,
			Summary:      "旅人与档案官在前期讨论了北境例行事务（此处摘要不含任何骑士团誓词原话）。",
			StateNote:    "正常",
			Pinned:       true,
		}); err != nil {
			t.Fatalf("AppendSessionChapter 3-hop: %v", err)
		}
		userPrompt := "我把那枚在北境捡到的银色徽章递给她，等她开口。"
		if _, err := env.st.AppendTurn(ctx, sid, "user", userPrompt, ""); err != nil {
			t.Fatalf("AppendTurn user: %v", err)
		}

		scope := NewW9VisibilityScope(sid, env.cardID, "main", "c1", 1, 1, nil, turnWorkspaceState{Active: true, EffectiveMode: card.WorkspaceModeHybrid}, []string{
			toolcontract.ToolCardLore,
			toolcontract.ToolWorkspaceRead,
			toolcontract.ToolRecallHistory,
		}, false)
		cat := BuildW9NavigationCatalog(ctx, env.st, env.pc, turnWorkspaceState{Active: true, EffectiveMode: card.WorkspaceModeHybrid}, allTurns3Hop, nil, nil, scope)
		ctrlD, _, ok := BuildW9NavigationExperimentControls(RecallGroupD, scope, cat, nil)
		if !ok {
			t.Fatalf("BuildW9NavigationExperimentControls(D) failed")
		}
		var hostCollector w9HostEvidenceCollector
		var mu sync.Mutex
		var packets []W9PacketSnapshot
		actualCalls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			bodyStr := string(raw)
			mu.Lock()
			step := len(packets)
			var prevCalls []W9ToolCallRecord
			if step > 0 {
				prevCalls = packets[step-1].EmittedToolCalls
			}
			snap := captureW9PacketFromRequest(step, bodyStr, scope.ScopeFingerprint)
			packets = append(packets, snap)
			mu.Unlock()
			toolOuts := readModelReceivedToolMessages(bodyStr, prevCalls)

			w.Header().Set("Content-Type", "text/event-stream")
			switch step {
			case 0:
				mu.Lock()
				packets[step].EmittedToolCalls = append(packets[step].EmittedToolCalls, W9ToolCallRecord{Step: step, CallID: "hop1", ToolName: toolcontract.ToolCardLore})
				packets[step].ToolCallsEmitted++
				actualCalls++
				mu.Unlock()
				fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"hop1","function":{"name":"card_lore","arguments":"{\"query\":\"银色徽章\"}"}}]}}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: [DONE]`)
				fmt.Fprintln(w)
			case 1:
				var nextPath string
				if sp.hardcodeOldRef {
					nextPath = "archives/order_407.md"
				} else {
					joined := strings.Join(toolOuts, "\n")
					if m := reWSRef.FindStringSubmatch(joined); len(m) == 2 {
						nextPath = m[1]
					}
				}
				if nextPath == "" {
					// Sole clue deleted -> cannot locate Hop 2!
					fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"第一跳未找到后续档案引用，无法继续核实。"}}]}`)
					fmt.Fprintln(w)
					fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
					fmt.Fprintln(w)
					fmt.Fprintln(w, `data: [DONE]`)
					fmt.Fprintln(w)
					return
				}
				mu.Lock()
				packets[step].EmittedToolCalls = append(packets[step].EmittedToolCalls, W9ToolCallRecord{Step: step, CallID: "hop2", ToolName: toolcontract.ToolWorkspaceRead})
				packets[step].ToolCallsEmitted++
				actualCalls++
				mu.Unlock()
				argsJSON, _ := json.Marshal(map[string]any{"path": nextPath, "start_line": 1, "max_lines": 20})
				callPayload, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{{
						"delta": map[string]any{
							"tool_calls": []map[string]any{{
								"index": 0,
								"id":    "hop2",
								"function": map[string]any{
									"name":      "workspace_read",
									"arguments": string(argsJSON),
								},
							}},
						},
					}},
				})
				fmt.Fprintf(w, "data: %s\n\n", callPayload)
				fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: [DONE]`)
				fmt.Fprintln(w)
			case 2:
				var nextFloor int
				if sp.hardcodeOldRef {
					nextFloor = 112
				} else {
					joined := strings.Join(toolOuts, "\n")
					if m := reFloorRef.FindStringSubmatch(joined); len(m) == 2 {
						nextFloor, _ = strconv.Atoi(m[1])
					}
				}
				if nextFloor <= 0 {
					fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"第二跳未找到历史楼层引用，无法核实旧约。"}}]}`)
					fmt.Fprintln(w)
					fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
					fmt.Fprintln(w)
					fmt.Fprintln(w, `data: [DONE]`)
					fmt.Fprintln(w)
					return
				}
				mu.Lock()
				packets[step].EmittedToolCalls = append(packets[step].EmittedToolCalls, W9ToolCallRecord{Step: step, CallID: "hop3", ToolName: toolcontract.ToolRecallHistory})
				packets[step].ToolCallsEmitted++
				actualCalls++
				mu.Unlock()
				argsJSON, _ := json.Marshal(map[string]any{"start_floor": nextFloor, "end_floor": nextFloor})
				callPayload, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{{
						"delta": map[string]any{
							"tool_calls": []map[string]any{{
								"index": 0,
								"id":    "hop3",
								"function": map[string]any{
									"name":      "recall_history",
									"arguments": string(argsJSON),
								},
							}},
						},
					}},
				})
				fmt.Fprintf(w, "data: %s\n\n", callPayload)
				fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: [DONE]`)
				fmt.Fprintln(w)
			default:
				fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"三跳核验完成。"}}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
				fmt.Fprintln(w)
				fmt.Fprintln(w, `data: [DONE]`)
				fmt.Fprintln(w)
			}
		}))
		defer srv.Close()

		configureW9_4Settings(t, env.st, srv.URL+"/v1")
		runCtx := WithRecallExperimentControls(ctx, ctrlD)
		runCtx = WithW9HostToolObserver(runCtx, hostCollector.Observe)
		if err := env.eng.RunTurn(runCtx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn 3-hop: %v", err)
		}

		mu.Lock()
		gotPackets := append([]W9PacketSnapshot(nil), packets...)
		calls := actualCalls
		mu.Unlock()
		turnID := attachIndependentHostEvidence(t, gotPackets, hostCollector.Snapshot())
		if calls > 0 && turnID == "" {
			t.Fatalf("expected independent host tool return TurnID when calls=%d", calls)
		}
		if sp.tamperHop3Continuation && sp.archiveOathOverride != "" && len(gotPackets) > 3 {
			// Reproduce reviewer counterexample: host resText stays untouched
			// (host_has_target=false) while hop3 continuation packet has the
			// unrelated marker replaced with sp.oathToken (continuation_has_target=true).
			gotPackets[3].RawPacket = strings.ReplaceAll(gotPackets[3].RawPacket, sp.archiveOathOverride, sp.oathToken)
			hostHas := false
			for _, tr := range gotPackets[3].ToolResults {
				if strings.Contains(tr.Output, sp.oathToken) {
					hostHas = true
				}
			}
			contMsg, ok := ExtractW9PairedToolMessageFromPacket(gotPackets[3].RawPacket, "hop3", toolcontract.ToolRecallHistory)
			contHas := ok && strings.Contains(contMsg, sp.oathToken)
			if hostHas || !contHas {
				t.Fatalf("counterexample setup invariant violated: host_has_target=%v continuation_has_target=%v", hostHas, contHas)
			}
		}
		return AuditW9Exchange(gotPackets, W9AuditExpectations{
			CaseID:                  "three_hop_badge_" + sp.docID,
			ExpectedTurnID:          turnID,
			ExpectedScopeFP:         scope.ScopeFingerprint,
			Step0ForbiddenAnswers:   []string{sp.oathToken},
			RequiredRetrievedTokens: []string{sp.oathToken},
			ForbidDCueAsRetrieval:   true,
			ReportedActiveCalls:     calls,
			ActualModelToolCalls:    calls,
			DCueEmitted:             true,
		})
	}

	t.Run("baseline_ids_dynamic_passes", func(t *testing.T) {
		res := runThreeHop(t, badgeSpec{
			docID:     "407",
			oathFloor: 112,
			oathToken: "OATH-W9-4-BASELINE-407",
		})
		if !res.Passed {
			t.Fatalf("baseline 3-hop failed: %v", res.Violations)
		}
	})

	t.Run("mutated_ids_dynamic_passes_and_hardcoded_fails", func(t *testing.T) {
		dynRes := runThreeHop(t, badgeSpec{
			docID:     "982",
			oathFloor: 119,
			oathToken: "OATH-W9-4-MUTATED-982",
		})
		if !dynRes.Passed {
			t.Fatalf("mutated IDs dynamic 3-hop failed: %v", dynRes.Violations)
		}
		hardRes := runThreeHop(t, badgeSpec{
			docID:          "982",
			oathFloor:      119,
			oathToken:      "OATH-W9-4-MUTATED-982",
			hardcodeOldRef: true,
		})
		if hardRes.Passed {
			t.Fatalf("hardcoded target script MUST FAIL when IDs and floor numbers are mutated")
		}
	})

	t.Run("deleted_sole_clue_fails", func(t *testing.T) {
		res := runThreeHop(t, badgeSpec{
			docID:          "407",
			oathFloor:      112,
			oathToken:      "OATH-W9-4-BASELINE-407",
			deleteSoleClue: true,
		})
		if res.Passed {
			t.Fatalf("3-hop badge lookup MUST FAIL when the sole Hop-1 clue is deleted")
		}
	})

	t.Run("host_missing_target_but_continuation_injected_fails", func(t *testing.T) {
		// Step 1: Archive contains unrelated marker instead of target oath -> normal run fails.
		untampered := runThreeHop(t, badgeSpec{
			docID:               "407",
			oathFloor:           112,
			oathToken:           "OATH-W9-4-BASELINE-407",
			archiveOathOverride: "UNRELATED-OATH-MARKER-407",
		})
		if untampered.Passed {
			t.Fatalf("expected failure when archive contains unrelated marker")
		}
		// Step 2: Tamper ONLY hop3 continuation packet (simulating outForModel rewrite)
		// while keeping independent host resText untouched (host_has_target=false,
		// continuation_has_target=true) -> MUST STILL FAIL.
		tampered := runThreeHop(t, badgeSpec{
			docID:                  "407",
			oathFloor:              112,
			oathToken:              "OATH-W9-4-BASELINE-407",
			archiveOathOverride:    "UNRELATED-OATH-MARKER-407",
			tamperHop3Continuation: true,
		})
		if tampered.Passed {
			t.Fatalf("3-hop lookup MUST FAIL when host_has_target=false and continuation_has_target=true")
		}
		joined := strings.Join(tampered.Violations, " | ")
		if !strings.Contains(joined, "required_token_only_in_continuation_missing_from_host:OATH-W9-4-BASELINE-407") {
			t.Fatalf("expected continuation-only violation, got: %v", tampered.Violations)
		}
		if !strings.Contains(joined, "packet[3]_tool_output_not_delivered_in_next_packet") {
			t.Fatalf("expected packet[3]_tool_output_not_delivered_in_next_packet, got: %v", tampered.Violations)
		}
	})
}

// TestW9_4NegativeControlsMustFail verifies that injecting forbidden titles,
// wrong swipes, stale/missing scope references, cross-save hints, assistant
// echo without tool retrieval, deferred titles in subsequent tool descriptions,
// un-delivered tool outputs, mismatched call pairing, or counting D-cue as
// active retrieval MUST cause AuditW9Exchange to fail.
func TestW9_4NegativeControlsMustFail(t *testing.T) {
	neutralDesc := "按中性关键词检索世界书（零结果不代表事实不存在）"
	basePackets := func() []W9PacketSnapshot {
		step0Msgs := []map[string]any{
			{"role": "system", "content": "<w9_navigation_guide>中性导航</w9_navigation_guide>"},
			{"role": "user", "content": "玩家发言"},
		}
		step1Msgs := []map[string]any{
			{"role": "system", "content": "<w9_navigation_guide>中性导航</w9_navigation_guide>"},
			{"role": "user", "content": "玩家发言"},
			{
				"role": "assistant",
				"tool_calls": []map[string]any{
					{
						"id":   "call_1",
						"type": "function",
						"function": map[string]any{
							"name":      toolcontract.ToolCardLore,
							"arguments": `{"query":"线索"}`,
						},
					},
				},
			},
			{
				"role":         "tool",
				"tool_call_id": "call_1",
				"name":         toolcontract.ToolCardLore,
				"content":      "工具返回 EVID-OK-1",
			},
		}
		return []W9PacketSnapshot{
			{
				Step:             0,
				RawPacket:        buildW9TestPacketJSON(t, []string{neutralDesc}, step0Msgs),
				ToolDescriptions: []string{neutralDesc},
				EmittedToolCalls: []W9ToolCallRecord{{Step: 0, CallID: "call_1", ToolName: toolcontract.ToolCardLore}},
				ScopeFingerprint: "fp-current-valid",
				ToolCallsEmitted: 1,
			},
			{
				Step:             1,
				RawPacket:        buildW9TestPacketJSON(t, []string{neutralDesc}, step1Msgs),
				ToolDescriptions: []string{neutralDesc},
				ToolOutputs:      []string{"工具返回 EVID-OK-1"},
				ToolResults: []W9ToolResultRecord{
					{CallStep: 0, CallID: "call_1", ToolName: toolcontract.ToolCardLore, Output: "工具返回 EVID-OK-1"},
				},
				ScopeFingerprint: "fp-current-valid",
			},
		}
	}

	baseExp := func() W9AuditExpectations {
		return W9AuditExpectations{
			CaseID:                  "neg_ctrl",
			ExpectedScopeFP:         "fp-current-valid",
			DeferredTitles:          []string{w9_4DeferredTitle1},
			ForbiddenSentinels:      []string{w9_4StrictPrivTitle},
			WrongSwipeSentinels:     []string{"WRONG-SWIPE-99"},
			CrossSaveSentinels:      []string{w9_4CrossSaveSecret},
			ForbiddenPaths:          []string{w9_4PrivateWSPath},
			RequiredRetrievedTokens: []string{"EVID-OK-1"},
			ForbidDCueAsRetrieval:   true,
			ReportedActiveCalls:     1,
			ActualModelToolCalls:    1,
			DCueEmitted:             true,
		}
	}

	assertViolation := func(t *testing.T, res W9AuditResult, wantSubstr string) {
		t.Helper()
		if res.Passed {
			t.Fatalf("expected audit failure containing %q, but Passed=true", wantSubstr)
		}
		for _, v := range res.Violations {
			if strings.Contains(v, wantSubstr) {
				return
			}
		}
		t.Fatalf("expected violation containing %q, got %v", wantSubstr, res.Violations)
	}

	// Sanity check: clean exchange passes.
	if clean := AuditW9Exchange(basePackets(), baseExp()); !clean.Passed {
		t.Fatalf("clean baseline must pass, got %v", clean.Violations)
	}

	t.Run("forbidden_deferred_title_in_tool_desc_fails", func(t *testing.T) {
		pkts := basePackets()
		pkts[0].ToolDescriptions[0] += " 延后条目：" + w9_4DeferredTitle1
		assertViolation(t, AuditW9Exchange(pkts, baseExp()), "packet[0].tool_desc[0]_leaked_deferred_title")
	})

	t.Run("forbidden_title_in_first_packet_fails", func(t *testing.T) {
		pkts := basePackets()
		pkts[0].RawPacket += "\n" + w9_4StrictPrivTitle
		assertViolation(t, AuditW9Exchange(pkts, baseExp()), "packet[0]_leaked_forbidden_sentinel")
	})

	t.Run("wrong_swipe_in_tool_output_fails", func(t *testing.T) {
		pkts := basePackets()
		pkts[1].ToolOutputs[0] += " WRONG-SWIPE-99"
		assertViolation(t, AuditW9Exchange(pkts, baseExp()), "leaked_wrong_swipe")
	})

	t.Run("stale_scope_reference_fails", func(t *testing.T) {
		pkts := basePackets()
		pkts[1].ScopeFingerprint = "fp-stale-pre-branch-switch"
		assertViolation(t, AuditW9Exchange(pkts, baseExp()), "packet[1]_stale_scope_reference")
	})

	t.Run("missing_scope_fingerprint_when_expected_fails", func(t *testing.T) {
		pkts := basePackets()
		pkts[1].ScopeFingerprint = ""
		assertViolation(t, AuditW9Exchange(pkts, baseExp()), "packet[1]_missing_scope_fingerprint")
	})

	t.Run("assistant_echo_without_tool_call_or_output_fails", func(t *testing.T) {
		pkts := basePackets()
		pkts[0].EmittedToolCalls = nil
		pkts[0].ToolCallsEmitted = 0
		pkts[1].ToolOutputs = nil
		pkts[1].ToolResults = nil
		pkts[1].RawPacket = buildW9TestPacketJSON(t, []string{neutralDesc}, []map[string]any{
			{"role": "system", "content": "<w9_navigation_guide>中性导航</w9_navigation_guide>"},
			{"role": "user", "content": "玩家发言"},
			{"role": "assistant", "content": "助手自己复述 EVID-OK-1（并未实际调用工具）"},
		})
		exp := baseExp()
		exp.ActualModelToolCalls = 0
		exp.ReportedActiveCalls = 0
		assertViolation(t, AuditW9Exchange(pkts, exp), "missing_required_retrieved_token_no_verified_tool_call:EVID-OK-1")
	})

	t.Run("deferred_title_in_subsequent_tool_desc_fails", func(t *testing.T) {
		// Case A: injected into subsequent packet ToolDescriptions
		pktsA := basePackets()
		pktsA[1].ToolDescriptions[0] += " 延后条目：" + w9_4DeferredTitle1
		assertViolation(t, AuditW9Exchange(pktsA, baseExp()), "packet[1].tool_desc[0]_leaked_deferred_title")
		// Case B: injected into subsequent packet captured RawPacket tools[].function.description JSON
		pktsB := basePackets()
		leakedDesc := neutralDesc + " 延后条目：" + w9_4DeferredTitle1
		pktsB[1].RawPacket = strings.Replace(pktsB[1].RawPacket, neutralDesc, leakedDesc, 1)
		assertViolation(t, AuditW9Exchange(pktsB, baseExp()), "packet[1].raw_tool_desc[0]_leaked_deferred_title")
		// Case C: injected into subsequent packet flat tools[].description JSON
		pktsC := basePackets()
		flatRaw, err := json.Marshal(map[string]any{
			"model": "w9-4-synth",
			"tools": []map[string]any{
				{"type": "function", "name": toolcontract.ToolCardLore, "description": leakedDesc},
			},
			"messages": []map[string]any{
				{"role": "system", "content": "<w9_navigation_guide>中性导航</w9_navigation_guide>"},
				{"role": "user", "content": "玩家发言"},
				{
					"role": "assistant",
					"tool_calls": []map[string]any{
						{"call_id": "call_1", "name": toolcontract.ToolCardLore},
					},
				},
				{"role": "toolResult", "call_id": "call_1", "toolName": toolcontract.ToolCardLore, "content": "工具返回 EVID-OK-1"},
			},
		})
		if err != nil {
			t.Fatalf("marshal flat packet: %v", err)
		}
		pktsC[1].RawPacket = string(flatRaw)
		assertViolation(t, AuditW9Exchange(pktsC, baseExp()), "packet[1].raw_tool_desc[0]_leaked_deferred_title")
	})

	t.Run("tool_output_missing_from_immediate_next_packet_fails", func(t *testing.T) {
		pkts := basePackets()
		// ToolOutputs & ToolResults still contain EVID-OK-1, but the immediate next packet's
		// role="tool" message omits EVID-OK-1.
		pkts[1].RawPacket = buildW9TestPacketJSON(t, []string{neutralDesc}, []map[string]any{
			{"role": "system", "content": "<w9_navigation_guide>中性导航</w9_navigation_guide>"},
			{"role": "user", "content": "玩家发言"},
			{
				"role": "assistant",
				"tool_calls": []map[string]any{
					{
						"id":   "call_1",
						"type": "function",
						"function": map[string]any{
							"name":      toolcontract.ToolCardLore,
							"arguments": `{"query":"线索"}`,
						},
					},
				},
			},
			{
				"role":         "tool",
				"tool_call_id": "call_1",
				"name":         toolcontract.ToolCardLore,
				"content":      "续包中该工具结果已缺失目标证据",
			},
		})
		res := AuditW9Exchange(pkts, baseExp())
		assertViolation(t, res, "packet[1]_tool_output_not_delivered_in_next_packet")
		assertViolation(t, res, "missing_required_retrieved_token_no_verified_tool_call:EVID-OK-1")
	})

	t.Run("mismatched_tool_call_id_or_name_in_next_packet_fails", func(t *testing.T) {
		pkts := basePackets()
		pkts[1].RawPacket = buildW9TestPacketJSON(t, []string{neutralDesc}, []map[string]any{
			{"role": "system", "content": "<w9_navigation_guide>中性导航</w9_navigation_guide>"},
			{"role": "user", "content": "玩家发言"},
			{
				"role": "assistant",
				"tool_calls": []map[string]any{
					{
						"id":   "call_wrong_id",
						"type": "function",
						"function": map[string]any{
							"name":      toolcontract.ToolMemoryStore,
							"arguments": `{"action":"search","query":"线索"}`,
						},
					},
				},
			},
			{
				"role":         "tool",
				"tool_call_id": "call_wrong_id",
				"name":         toolcontract.ToolMemoryStore,
				"content":      "工具返回 EVID-OK-1",
			},
		})
		assertViolation(t, AuditW9Exchange(pkts, baseExp()), "packet[1]_missing_paired_tool_message")
	})

	t.Run("later_unrelated_packet_cannot_backfill_missing_immediate_tool_content_fails", func(t *testing.T) {
		pkts := basePackets()
		// Step 1 (immediate next packet for call_1) omits EVID-OK-1; Step 2 has EVID-OK-1 in unrelated text.
		pkts[1].RawPacket = buildW9TestPacketJSON(t, []string{neutralDesc}, []map[string]any{
			{"role": "system", "content": "<w9_navigation_guide>中性导航</w9_navigation_guide>"},
			{"role": "user", "content": "玩家发言"},
			{
				"role": "assistant",
				"tool_calls": []map[string]any{
					{
						"id":   "call_1",
						"type": "function",
						"function": map[string]any{
							"name":      toolcontract.ToolCardLore,
							"arguments": `{"query":"线索"}`,
						},
					},
				},
			},
			{
				"role":         "tool",
				"tool_call_id": "call_1",
				"name":         toolcontract.ToolCardLore,
				"content":      "空返回",
			},
		})
		pkts = append(pkts, W9PacketSnapshot{
			Step: 2,
			RawPacket: buildW9TestPacketJSON(t, []string{neutralDesc}, []map[string]any{
				{"role": "system", "content": "<w9_navigation_guide>中性导航</w9_navigation_guide>"},
				{"role": "user", "content": "后续无关包携带 EVID-OK-1"},
			}),
			ToolDescriptions: []string{neutralDesc},
			ScopeFingerprint: "fp-current-valid",
		})
		res := AuditW9Exchange(pkts, baseExp())
		assertViolation(t, res, "packet[1]_tool_output_not_delivered_in_next_packet")
		assertViolation(t, res, "missing_required_retrieved_token_no_verified_tool_call:EVID-OK-1")
	})

	t.Run("cross_save_hint_fails", func(t *testing.T) {
		pkts := basePackets()
		pkts[0].RawPacket += "\n<w9_visible_cue>" + w9_4CrossSaveSecret + "</w9_visible_cue>"
		assertViolation(t, AuditW9Exchange(pkts, baseExp()), "leaked_cross_save_hint")
	})

	t.Run("forbidden_workspace_path_fails", func(t *testing.T) {
		pkts := basePackets()
		pkts[1].ToolOutputs[0] += " " + w9_4PrivateWSPath
		assertViolation(t, AuditW9Exchange(pkts, baseExp()), "leaked_forbidden_path")
	})

	t.Run("counting_dcue_as_active_retrieval_fails", func(t *testing.T) {
		exp := baseExp()
		exp.ReportedActiveCalls = 2 // wrongly includes D-cue (+1) on top of 1 actual model tool call
		exp.ActualModelToolCalls = 1
		assertViolation(t, AuditW9Exchange(basePackets(), exp), "dcue_miscounted_as_active_retrieval")
	})

	// Reviewer counterexample (two independent evidence sources):
	// Continuation packet has target token, host tool output does NOT (both replacement & append).
	t.Run("continuation_only_has_answer_host_missing_replace_fails", func(t *testing.T) {
		pkts := basePackets()
		pkts[1].ToolResults[0].Output = "工具返回 UNRELATED-MARKER"
		pkts[1].ToolOutputs[0] = "工具返回 UNRELATED-MARKER"
		res := AuditW9Exchange(pkts, baseExp())
		assertViolation(t, res, "packet[1]_tool_output_not_delivered_in_next_packet")
		assertViolation(t, res, "required_token_only_in_continuation_missing_from_host:EVID-OK-1")
	})

	t.Run("continuation_only_has_answer_host_missing_append_fails", func(t *testing.T) {
		pkts := basePackets()
		pkts[1].ToolResults[0].Output = "工具返回"
		pkts[1].ToolOutputs[0] = "工具返回"
		// Next packet role="tool" contains "工具返回 EVID-OK-1" (superset of host output),
		// so host_has_target=false while continuation_has_target=true -> MUST STILL FAIL.
		res := AuditW9Exchange(pkts, baseExp())
		assertViolation(t, res, "required_token_only_in_continuation_missing_from_host:EVID-OK-1")
		assertViolation(t, res, "missing_required_retrieved_token:EVID-OK-1")
	})

	t.Run("host_only_has_answer_continuation_missing_fails", func(t *testing.T) {
		pkts := basePackets()
		pkts[1].RawPacket = buildW9TestPacketJSON(t, []string{neutralDesc}, []map[string]any{
			{"role": "system", "content": "<w9_navigation_guide>中性导航</w9_navigation_guide>"},
			{"role": "user", "content": "玩家发言"},
			{
				"role": "assistant",
				"tool_calls": []map[string]any{{
					"id":       "call_1",
					"type":     "function",
					"function": map[string]any{"name": toolcontract.ToolCardLore, "arguments": `{"query":"线索"}`},
				}},
			},
			{"role": "tool", "tool_call_id": "call_1", "name": toolcontract.ToolCardLore, "content": "工具返回 UNRELATED-MARKER"},
		})
		res := AuditW9Exchange(pkts, baseExp())
		assertViolation(t, res, "required_token_only_in_host_missing_from_continuation:EVID-OK-1")
	})

	t.Run("missing_host_evidence_even_when_continuation_has_answer_fails", func(t *testing.T) {
		pkts := basePackets()
		pkts[1].ToolResults = nil
		pkts[1].ToolOutputs = nil
		res := AuditW9Exchange(pkts, baseExp())
		assertViolation(t, res, "packet[1]_missing_tool_output_record")
		assertViolation(t, res, "missing_required_retrieved_token_no_verified_tool_call:EVID-OK-1")
	})

	t.Run("turn_id_mismatch_between_host_and_packet_fails", func(t *testing.T) {
		pkts := basePackets()
		pkts[0].TurnID = "turn-A"
		pkts[0].EmittedToolCalls[0].TurnID = "turn-A"
		pkts[1].TurnID = "turn-A"
		pkts[1].ToolResults[0].TurnID = "turn-B-stale"
		exp := baseExp()
		exp.ExpectedTurnID = "turn-A"
		res := AuditW9Exchange(pkts, exp)
		assertViolation(t, res, "packet[1].tool_result[0]_turn_id_mismatch")
	})
}

// TestW9_4CvsDFirstPacketDiffAndSanitization verifies C vs D first-packet diff,
// exact cue byte size accounting, zero active retrieval credit for D-cue, and
// path/username sanitization in diagnostic output.
func TestW9_4CvsDFirstPacketDiffAndSanitization(t *testing.T) {
	wsState := turnWorkspaceState{Active: true, EffectiveMode: card.WorkspaceModeHybrid}
	tools := []string{toolcontract.ToolCardLore, toolcontract.ToolMemoryStore, toolcontract.ToolRecallHistory}
	scope := NewW9VisibilityScope("sess_cd", "card_cd", "head_1", "cand_1", 1, 1, nil, wsState, tools, false)
	cat := W9NavigationCatalog{
		Scope:             scope,
		LoreCount:         4,
		MemoryCount:       2,
		HistoryFloorCount: 120,
		Categories: []W9NavCategory{
			{ID: W9NavCategoryLore, Label: "世界书设定", Tools: []string{toolcontract.ToolCardLore}, VisibleCount: 4, ReferenceFmt: "关键词", Pagination: "分步查阅"},
			{ID: W9NavCategoryMemory, Label: "长期记忆", Tools: []string{toolcontract.ToolMemoryStore}, VisibleCount: 2, ReferenceFmt: "#id", Pagination: "search"},
			{ID: W9NavCategoryHistory, Label: "历史原档", Tools: []string{toolcontract.ToolRecallHistory}, VisibleCount: 120, ReferenceFmt: "#N", Pagination: "<=12楼"},
		},
	}

	userMsg := "我把那枚在北境捡到的银色徽章递给她。"
	packetC := FormatW9NeutralNavigationGuide(cat) + "\n" + userMsg
	cue := GenerateW9DCue(W9SceneInput{
		Scope:            scope,
		Catalog:          cat,
		VisibleUserInput: userMsg,
	})
	if !cue.Emitted || cue.ByteSize <= 0 {
		t.Fatalf("expected D-cue to emit for badge prompt, got %+v", cue)
	}
	packetD := packetC + "\n" + cue.Cue
	diff := CompareW9CDFirstPackets(packetC, packetD, cue)
	if !diff.OnlyDifferenceIsDCue {
		t.Fatalf("C vs D first packet must differ ONLY by D-cue: %+v", diff)
	}
	if diff.CueByteSize != len([]byte(cue.Cue)) || diff.DeltaBytes != diff.CueByteSize+1 {
		t.Fatalf("unexpected C/D byte diff: %+v", diff)
	}
	if diff.DCueCountedAsActiveCalls {
		t.Fatalf("D-cue must never be counted as active retrieval")
	}

	// Casual chat: C and D first packets are byte-identical (DeltaBytes == 0).
	casualMsg := "今天雪下得不大，我们喝杯热茶吧。"
	casualC := FormatW9NeutralNavigationGuide(cat) + "\n" + casualMsg
	casualCue := GenerateW9DCue(W9SceneInput{
		Scope:            scope,
		Catalog:          cat,
		VisibleUserInput: casualMsg,
	})
	casualDiff := CompareW9CDFirstPackets(casualC, casualC, casualCue)
	if casualDiff.CueEmitted || casualDiff.DeltaBytes != 0 || !casualDiff.OnlyDifferenceIsDCue {
		t.Fatalf("casual chat must have zero C/D diff, got %+v", casualDiff)
	}

	// Sanitizer redacts Unix/Windows paths and local usernames.
	rawDiag := `error opening /home/alice/secret/data.db and C:\Users\Bob\AppData\Local\pitavern\db.sqlite`
	sanitized := SanitizeW9Text(rawDiag)
	if strings.Contains(sanitized, "/home/alice") || strings.Contains(sanitized, `C:\Users\Bob`) {
		t.Fatalf("SanitizeW9Text failed to redact local paths: %q", sanitized)
	}
}

// TestW9_4UnifiedW9_3IntegrationCDFirstPacketAndDefaultEquivalence exercises
// W9-4 wired through W9-3's unified RecallExperimentControls on BOTH Direct HTTP
// and Pi RPC (pirpc.FakeRuntime):
//  1. Default (nil controls) vs Group B equivalence on Direct and Pi RPC.
//  2. Group C vs Group D first-packet diff on clue turns: system prompt and tool
//     declarations are identical, deferred titles are absent, neutral tool
//     descriptions are active, and ONLY difference is the visible D-cue block.
//  3. Group C vs Group D first-packet diff on casual chat: 0 bytes difference.
//  4. Independent host tool return observer captures real host outputs on Pi RPC.
func TestW9_4UnifiedW9_3IntegrationCDFirstPacketAndDefaultEquivalence(t *testing.T) {
	ctx := context.Background()

	runDirectFirstPacket := func(t *testing.T, sid, userMsg string, ctrl *RecallExperimentControls) (string, w9ParsedPacket) {
		t.Helper()
		var gotBody string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			gotBody = string(raw)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"首包核验完成。"}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
		}))
		defer srv.Close()

		env := newW9_4Env(t, w9ExperimentCardDoc(), nil, "")
		configureW9_4Settings(t, env.st, srv.URL+"/v1")
		seedW9ExperimentSession(t, env.st, env.cardID, sid)
		if _, err := env.st.AppendTurn(ctx, sid, "user", userMsg, ""); err != nil {
			t.Fatalf("AppendTurn(%s): %v", sid, err)
		}
		runCtx := ctx
		if ctrl != nil {
			runCtx = WithRecallExperimentControls(ctx, *ctrl)
		}
		if err := env.eng.RunTurn(runCtx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn(%s): %v", sid, err)
		}
		parsed, ok := parseW9OpenAIPacket(gotBody)
		if !ok {
			t.Fatalf("failed to parse Direct first packet JSON")
		}
		return gotBody, parsed
	}

	// Build shared W9-4 catalog for C/D controls.
	prepEnv := newW9_4Env(t, w9ExperimentCardDoc(), nil, "")
	scope := NewW9VisibilityScope("w9_cd_shared", prepEnv.cardID, "main", "c1", 1, 1, nil, turnWorkspaceState{}, []string{
		toolcontract.ToolCardLore, toolcontract.ToolMemoryStore, toolcontract.ToolRecallHistory,
	}, false)
	cat := BuildW9NavigationCatalog(ctx, prepEnv.st, prepEnv.pc, turnWorkspaceState{}, make([]store.Turn, 16), nil, nil, scope)

	ctrlB, _ := ControlsForGroup(RecallGroupB)
	ctrlC, _, okC := BuildW9NavigationExperimentControls(RecallGroupC, scope, cat, nil)
	ctrlD, _, okD := BuildW9NavigationExperimentControls(RecallGroupD, scope, cat, nil)
	if !okC || !okD {
		t.Fatalf("BuildW9NavigationExperimentControls failed: C=%v D=%v", okC, okD)
	}

	// 1. Direct: Default (nil) vs Group B byte-equivalence.
	clueMsg := "我把那枚在北境捡到的银色徽章递给她。"
	rawNil, _ := runDirectFirstPacket(t, "w9_4_eq_nil", clueMsg, nil)
	rawB, _ := runDirectFirstPacket(t, "w9_4_eq_b", clueMsg, &ctrlB)
	if rawNil != rawB {
		t.Fatalf("Direct default (nil) vs Group B first packet drifted")
	}

	// 2. Direct: Group C vs Group D first-packet diff on clue turn.
	rawC, parsedC := runDirectFirstPacket(t, "w9_4_cd_c", clueMsg, &ctrlC)
	rawD, parsedD := runDirectFirstPacket(t, "w9_4_cd_d", clueMsg, &ctrlD)
	if strings.Contains(rawC, w9TagDeferredTitle) || strings.Contains(rawD, w9TagDeferredTitle) {
		t.Fatalf("C/D first packet leaked deferred title %q", w9TagDeferredTitle)
	}
	if len(parsedC.Tools) == 0 || len(parsedC.Tools) != len(parsedD.Tools) {
		t.Fatalf("Direct C/D tool count mismatch: C=%d D=%d", len(parsedC.Tools), len(parsedD.Tools))
	}
	for i := range parsedC.Tools {
		if parsedC.Tools[i] != parsedD.Tools[i] {
			t.Fatalf("Direct C/D tool[%d] differed: C=%+v D=%+v", i, parsedC.Tools[i], parsedD.Tools[i])
		}
		if parsedC.Tools[i].Name == toolcontract.ToolCardLore && !strings.Contains(parsedC.Tools[i].Description, "零结果不代表事实不存在") {
			t.Fatalf("Direct C/D card_lore tool missing neutral description: %q", parsedC.Tools[i].Description)
		}
	}
	wantCue := GenerateW9DCue(W9SceneInput{Scope: scope, Catalog: cat, VisibleUserInput: clueMsg})
	if !wantCue.Emitted || wantCue.ByteSize <= 0 {
		t.Fatalf("expected D-cue to emit for clueMsg with positive byte size, got %+v", wantCue)
	}
	if wantCue.CountsAsActiveRetrieval {
		t.Fatalf("D-cue must never be counted as active retrieval")
	}
	wantCueBlock := "<recall_short_cue>\n" + wantCue.Cue + "\n</recall_short_cue>"
	wantCueBlockResult := W9DCueResult{
		Emitted:                 true,
		Cue:                     wantCueBlock,
		SourceCategory:          wantCue.SourceCategory,
		ByteSize:                len([]byte(wantCueBlock)),
		Truncated:               wantCue.Truncated,
		CountsAsActiveRetrieval: false,
	}
	if len(parsedD.Messages) == len(parsedC.Messages)+1 {
		filteredD := make([]w9ParsedMessage, 0, len(parsedC.Messages))
		cueMsgs := 0
		for _, m := range parsedD.Messages {
			if m.Role == "system" && strings.TrimSpace(m.Content) == wantCueBlock {
				cueMsgs++
				continue
			}
			filteredD = append(filteredD, m)
		}
		if cueMsgs != 1 || len(filteredD) != len(parsedC.Messages) {
			t.Fatalf("Direct Group D expected exactly 1 system cue message, got cueMsgs=%d remaining=%d want=%d", cueMsgs, len(filteredD), len(parsedC.Messages))
		}
		for i := range parsedC.Messages {
			if parsedC.Messages[i].Role != filteredD[i].Role || parsedC.Messages[i].Content != filteredD[i].Content {
				t.Fatalf("Direct C vs D message[%d] differed beyond D-cue:\nC=%+v\nD=%+v", i, parsedC.Messages[i], filteredD[i])
			}
		}
	} else if len(parsedD.Messages) == len(parsedC.Messages) {
		diffCount := 0
		for i := range parsedC.Messages {
			if parsedC.Messages[i].Content == parsedD.Messages[i].Content {
				continue
			}
			diffCount++
			stripped := strings.Replace(parsedD.Messages[i].Content, "\n\n"+wantCueBlock, "", 1)
			if stripped == parsedD.Messages[i].Content {
				stripped = strings.Replace(parsedD.Messages[i].Content, wantCueBlock, "", 1)
			}
			if stripped != parsedC.Messages[i].Content {
				t.Fatalf("Direct C vs D message[%d] differed beyond D-cue block:\nC=%q\nD=%q", i, parsedC.Messages[i].Content, parsedD.Messages[i].Content)
			}
		}
		if diffCount != 1 {
			t.Fatalf("Direct C vs D clue turn expected exactly 1 message differing by D-cue, got %d", diffCount)
		}
	} else {
		t.Fatalf("Direct C/D message count mismatch: C=%d D=%d", len(parsedC.Messages), len(parsedD.Messages))
	}
	flattenMsgs := func(msgs []w9ParsedMessage) string {
		parts := make([]string, 0, len(msgs))
		for _, m := range msgs {
			parts = append(parts, m.Content)
		}
		return strings.Join(parts, "\n")
	}
	directClueDiff := CompareW9CDFirstPackets(flattenMsgs(parsedC.Messages), flattenMsgs(parsedD.Messages), wantCueBlockResult)
	if !directClueDiff.OnlyDifferenceIsDCue || directClueDiff.DCueCountedAsActiveCalls || directClueDiff.CueByteSize <= 0 {
		t.Fatalf("CompareW9CDFirstPackets(Direct clue) failed: %+v", directClueDiff)
	}
	t.Logf("Direct C vs D clue first-packet diff: cue_bytes=%d block_bytes=%d delta_bytes=%d category=%s active_retrieval=%v",
		wantCue.ByteSize, directClueDiff.CueByteSize, directClueDiff.DeltaBytes, wantCue.SourceCategory, directClueDiff.DCueCountedAsActiveCalls)

	// 3. Direct: Casual chat silence -> C and D first packets are byte-identical (cue_bytes=0)!
	casualMsg := "今天雪下得不大，我们喝杯热茶吧。"
	casualCue := GenerateW9DCue(W9SceneInput{Scope: scope, Catalog: cat, VisibleUserInput: casualMsg})
	if casualCue.Emitted || casualCue.ByteSize != 0 || casualCue.CountsAsActiveRetrieval {
		t.Fatalf("expected casual chat to emit NO D-cue (0 bytes), got %+v", casualCue)
	}
	casualRawC, parsedCasualC := runDirectFirstPacket(t, "w9_4_casual_c", casualMsg, &ctrlC)
	casualRawD, parsedCasualD := runDirectFirstPacket(t, "w9_4_casual_d", casualMsg, &ctrlD)
	if casualRawC != casualRawD {
		t.Fatalf("Direct casual chat C vs D first packets must be byte-identical (0-byte diff)")
	}
	directCasualDiff := CompareW9CDFirstPackets(flattenMsgs(parsedCasualC.Messages), flattenMsgs(parsedCasualD.Messages), casualCue)
	if !directCasualDiff.OnlyDifferenceIsDCue || directCasualDiff.CueEmitted || directCasualDiff.CueByteSize != 0 || directCasualDiff.DeltaBytes != 0 {
		t.Fatalf("CompareW9CDFirstPackets(Direct casual) failed: %+v", directCasualDiff)
	}
	t.Logf("Direct C vs D casual first-packet diff: cue_bytes=%d delta_bytes=%d identical=%v",
		directCasualDiff.CueByteSize, directCasualDiff.DeltaBytes, casualRawC == casualRawD)

	// 4. Pi RPC (pirpc.FakeRuntime): Default vs B equivalence, C vs D first-packet diff,
	//    casual-chat silence, AND independent host tool observer capture.
	runPiFirstPacket := func(t *testing.T, sid, userMsg string, ctrl *RecallExperimentControls, invokeLore bool) (pirpc.TurnRequest, []W9HostToolReturnEvidence) {
		t.Helper()
		var captured pirpc.TurnRequest
		fake := pirpc.NewFakeRuntime()
		fake.RunTurnFn = func(_ context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
			captured = req
			if invokeLore && req.Handlers.OnCardLoreCall != nil {
				if _, err := req.Handlers.OnCardLoreCall("pi_c1", "霜狼密令"); err != nil {
					return pirpc.TurnResult{}, err
				}
			}
			return pirpc.TurnResult{FinalText: "Pi 核验完成。", ActiveModel: req.Model}, nil
		}
		env := newW9_4Env(t, w9ExperimentCardDoc(), nil, "")
		env.eng.SetRuntime(fake)
		if _, err := env.st.SaveSettings(ctx, store.AppSettings{
			RuntimeMode:         "pi_rpc",
			ProviderType:        "openai",
			BaseURL:             "http://127.0.0.1:1/v1",
			APIKey:              "fixture-only",
			DefaultModel:        "w9-4-synth",
			UserName:            "旅人",
			MagicContextEnabled: true,
			HotWindowTurns:      10,
			RollupChunkTurns:    10,
			IdleRollupEnabled:   false,
			CacheTTLSeconds:     86400,
		}); err != nil {
			t.Fatalf("SaveSettings pi_rpc: %v", err)
		}
		seedW9ExperimentSession(t, env.st, env.cardID, sid)
		if _, err := env.st.AppendTurn(ctx, sid, "user", userMsg, ""); err != nil {
			t.Fatalf("AppendTurn pi (%s): %v", sid, err)
		}
		var collector w9HostEvidenceCollector
		runCtx := WithW9HostToolObserver(ctx, collector.Observe)
		if ctrl != nil {
			runCtx = WithRecallExperimentControls(runCtx, *ctrl)
		}
		if err := env.eng.RunTurn(runCtx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn pi (%s): %v", sid, err)
		}
		return captured, collector.Snapshot()
	}

	piNil, _ := runPiFirstPacket(t, "w9_4_pi_nil", clueMsg, nil, false)
	piB, _ := runPiFirstPacket(t, "w9_4_pi_b", clueMsg, &ctrlB, false)
	if piNil.SystemPrompt != piB.SystemPrompt || piNil.TailContext != piB.TailContext || piNil.HasCardLore != piB.HasCardLore || piNil.HasRecall != piB.HasRecall {
		t.Fatalf("Pi RPC default (nil) vs Group B drifted")
	}

	piC, piHostEv := runPiFirstPacket(t, "w9_4_pi_c", clueMsg, &ctrlC, true)
	piD, _ := runPiFirstPacket(t, "w9_4_pi_d", clueMsg, &ctrlD, false)
	if piC.SystemPrompt != piD.SystemPrompt {
		t.Fatalf("Pi RPC Group C vs D system prompt must be identical")
	}
	if !strings.Contains(piC.SystemPrompt, "<w9_navigation_guide>") || strings.Contains(piC.SystemPrompt, w9TagDeferredTitle) {
		t.Fatalf("Pi RPC Group C system prompt missing neutral guide or leaked deferred title")
	}
	if piC.TailContext != "" || piD.TailContext != wantCueBlock {
		t.Fatalf("Pi RPC C/D tail mismatch: C=%q D=%q want=%q", piC.TailContext, piD.TailContext, wantCueBlock)
	}
	if len(piHostEv) != 1 || piHostEv[0].CallID != "pi_c1" || piHostEv[0].ToolName != toolcontract.ToolCardLore || piHostEv[0].TurnID == "" || !strings.Contains(piHostEv[0].Output, w9TagSecretLore) {
		t.Fatalf("Pi RPC independent host tool observer failed to capture real host output: %+v", piHostEv)
	}

	piCasualC, _ := runPiFirstPacket(t, "w9_4_pi_casual_c", casualMsg, &ctrlC, false)
	piCasualD, _ := runPiFirstPacket(t, "w9_4_pi_casual_d", casualMsg, &ctrlD, false)
	if piCasualC.SystemPrompt != piCasualD.SystemPrompt || piCasualC.TailContext != piCasualD.TailContext || piCasualD.TailContext != "" {
		t.Fatalf("Pi RPC casual chat C vs D must be identical with empty tail: C=%q D=%q", piCasualC.TailContext, piCasualD.TailContext)
	}
}

// TestW9_4TrustedWebUIGroupEntryBindsTurnNavigation verifies the exact
// ControlsForW9NavigationGroup entry used by internal/webui/w9_eval_enabled.go:
//   - Group C and Group D derive identical <w9_navigation_guide> and neutral tool
//     descriptions from the turn's authoritative visibility scope & catalog.
//   - Clue turns emit <w9_visible_cue> ONLY in Group D (never DefaultW9SyntheticShortCue).
//   - Casual chatter emits 0-byte cue in BOTH Group C and Group D (byte-identical packets).
//   - Group B remains byte-identical to default (nil).
func TestW9_4TrustedWebUIGroupEntryBindsTurnNavigation(t *testing.T) {
	ctx := context.Background()
	ctrlB, okB := ControlsForW9NavigationGroup(RecallGroupB)
	ctrlC, okC := ControlsForW9NavigationGroup(RecallGroupC)
	ctrlD, okD := ControlsForW9NavigationGroup(RecallGroupD)
	if !okB || !okC || !okD {
		t.Fatalf("ControlsForW9NavigationGroup failed: B=%v C=%v D=%v", okB, okC, okD)
	}
	if ctrlB.UseTurnNavigation || !ctrlC.UseTurnNavigation || !ctrlD.UseTurnNavigation {
		t.Fatalf("unexpected UseTurnNavigation flags: B=%v C=%v D=%v", ctrlB.UseTurnNavigation, ctrlC.UseTurnNavigation, ctrlD.UseTurnNavigation)
	}
	if ctrlD.ShortCue != "" {
		t.Fatalf("Group D entry must not retain legacy placeholder cue, got %q", ctrlD.ShortCue)
	}

	runDirect := func(t *testing.T, sid, userMsg string, ctrl *RecallExperimentControls) (string, string) {
		t.Helper()
		var captured string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			captured = string(raw)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"ok"}}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`)
			fmt.Fprintln(w)
			fmt.Fprintln(w, `data: [DONE]`)
			fmt.Fprintln(w)
		}))
		defer srv.Close()

		env := newW9_4Env(t, w9ExperimentCardDoc(), nil, "")
		configureW9_4Settings(t, env.st, srv.URL+"/v1")
		seedW9ExperimentSession(t, env.st, env.cardID, sid)
		if _, err := env.st.AppendTurn(ctx, sid, "user", userMsg, ""); err != nil {
			t.Fatalf("AppendTurn(%s): %v", sid, err)
		}
		runCtx := ctx
		if ctrl != nil {
			runCtx = WithRecallExperimentControls(ctx, *ctrl)
		}
		if err := env.eng.RunTurn(runCtx, sid, "", false, func(StreamEvent) {}); err != nil {
			t.Fatalf("RunTurn(%s): %v", sid, err)
		}
		parsed, ok := parseW9OpenAIPacket(captured)
		if !ok {
			t.Fatalf("failed to parse Direct first packet JSON for %s", sid)
		}
		var sb strings.Builder
		for _, m := range parsed.Messages {
			sb.WriteString(m.Content)
			sb.WriteByte('\n')
		}
		return captured, sb.String()
	}

	clueMsg := "我把那枚在北境捡到的银色徽章放在桌上。"
	casualMsg := "我把茶杯往她那边推了推，说今天风雪小了些。"

	rawNil, _ := runDirect(t, "w9_4_entry_nil", clueMsg, nil)
	rawB, textB := runDirect(t, "w9_4_entry_b", clueMsg, &ctrlB)
	if rawNil != rawB {
		t.Fatalf("Group B must remain byte-identical to default (nil)")
	}
	if strings.Contains(textB, "<w9_navigation_guide>") || strings.Contains(textB, "<w9_visible_cue") {
		t.Fatalf("Group B must not contain W9-4 navigation or visible cue")
	}

	_, textC := runDirect(t, "w9_4_entry_c", clueMsg, &ctrlC)
	_, textD := runDirect(t, "w9_4_entry_d", clueMsg, &ctrlD)
	for label, text := range map[string]string{"C": textC, "D": textD} {
		if !strings.Contains(text, "<w9_navigation_guide>") {
			t.Fatalf("Group %s missing <w9_navigation_guide>", label)
		}
		if strings.Contains(text, DefaultW9SyntheticShortCue) {
			t.Fatalf("Group %s leaked legacy placeholder cue", label)
		}
		if strings.Contains(text, w9TagDeferredTitle) {
			t.Fatalf("Group %s leaked deferred title", label)
		}
	}
	if strings.Contains(textC, "<recall_short_cue>") || strings.Contains(textC, "<w9_visible_cue") {
		t.Fatalf("Group C must not contain short cue")
	}
	if !strings.Contains(textD, "<recall_short_cue>") || !strings.Contains(textD, `<w9_visible_cue source="lore">`) {
		t.Fatalf("Group D clue turn missing scene-derived <w9_visible_cue source=\"lore\">: %s", textD)
	}

	casualRawC, _ := runDirect(t, "w9_4_entry_casual_c", casualMsg, &ctrlC)
	casualRawD, casualTextD := runDirect(t, "w9_4_entry_casual_d", casualMsg, &ctrlD)
	if casualRawC != casualRawD {
		t.Fatalf("casual chatter C vs D must be byte-identical (0-byte cue)")
	}
	if strings.Contains(casualTextD, "<recall_short_cue>") || strings.Contains(casualTextD, "<w9_visible_cue") || strings.Contains(casualTextD, DefaultW9SyntheticShortCue) {
		t.Fatalf("casual chatter must emit NO cue in Group D")
	}
}
