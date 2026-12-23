package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func newMemoryRankStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "memory_rank.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, ctx
}

func addRankMemory(t *testing.T, ctx context.Context, st *Store, cardID, category, content string, importance int) *MemoryItem {
	t.Helper()
	item, err := st.AddMemoryWithMeta(ctx, cardID, category, content, "", 0, importance, 0.5)
	if err != nil {
		t.Fatalf("AddMemoryWithMeta %q: %v", content, err)
	}
	return item
}

func assertFixedMatchReason(t *testing.T, item MemoryItem, query string) {
	t.Helper()
	switch item.MatchReason {
	case MemoryMatchPhrase, MemoryMatchTerm, MemoryMatchCJKBigram, MemoryMatchCategory:
	default:
		t.Fatalf("unexpected matchReason %q for %q", item.MatchReason, item.Content)
	}
	if q := strings.ToLower(strings.TrimSpace(query)); q != "" && strings.Contains(strings.ToLower(item.MatchReason), q) {
		t.Fatalf("matchReason %q echoes query %q", item.MatchReason, query)
	}
}

// TestMemoryRankMatrix covers at least 12 fixed Chinese/English recall samples,
// including false-positive guards, false-negative guards and filtering-first.
func TestMemoryRankMatrix(t *testing.T) {
	st, ctx := newMemoryRankStore(t)
	const card = "card_rank_matrix"
	addRankMemory(t, ctx, st, card, "event", "The complicated mechanism sleeps in the workshop", 60)
	addRankMemory(t, ctx, st, card, "event", "A cat guards the harbor gate every night", 50)
	addRankMemory(t, ctx, st, card, "fact", "合成标记 PTMEMF005 已写入账本", 50)
	addRankMemory(t, ctx, st, card, "fact", "批准标记 APPROVED_MEM_OK 保留", 50)
	addRankMemory(t, ctx, st, card, "fact", "撤权标记 REVOKED_LIVE 已失效", 50)
	addRankMemory(t, ctx, st, card, "event", "我们明天去港口买面包", 50)
	addRankMemory(t, ctx, st, card, "fact", "钟楼钥匙由守夜人保管", 10)
	addRankMemory(t, ctx, st, card, "event", "钥匙藏在钟楼地下", 90)
	addRankMemory(t, ctx, st, card, "promise", "星港怀表的秘密约定只有船长知道", 50)
	addRankMemory(t, ctx, st, card, "event", "港口灯塔的高重要性记录", 100)

	cases := []struct {
		name     string
		query    string
		wantZero bool
		wantTop  string
		wantID   int64
	}{
		{name: "01-english-whole-word-false-positive-cat", query: "cat", wantTop: "A cat guards the harbor gate every night"},
		{name: "02-english-word-boundary-not-complicated", query: "complicated", wantTop: "The complicated mechanism sleeps in the workshop"},
		{name: "03-english-marker-PTMEMF005", query: "PTMEMF005", wantTop: "合成标记 PTMEMF005 已写入账本"},
		{name: "04-english-identifier-APPROVED_MEM_OK", query: "APPROVED_MEM_OK", wantTop: "批准标记 APPROVED_MEM_OK 保留"},
		{name: "05-english-identifier-REVOKED_LIVE", query: "REVOKED_LIVE", wantTop: "撤权标记 REVOKED_LIVE 已失效"},
		{name: "06-single-letter-query-zero", query: "a", wantZero: true},
		{name: "07-chinese-stopword-only-zero", query: "我们", wantZero: true},
		{name: "08-chinese-new-phrase-zero", query: "完全不存在的词汇", wantZero: true},
		{name: "09-chinese-phrase-beats-high-importance-fuzzy", query: "钟楼钥匙", wantTop: "钟楼钥匙由守夜人保管"},
		{name: "10-chinese-fuzzy-bigram-recall", query: "怀表的约定", wantTop: "星港怀表的秘密约定只有船长知道"},
		{name: "11-chinese-multi-term-with-space", query: "钟楼 钥匙", wantTop: "钥匙藏在钟楼地下"},
		{name: "12-chinese-stopword-split", query: "钟楼的钥匙", wantTop: "钥匙藏在钟楼地下"},
		{name: "13-chinese-bigram-only", query: "仓库钥匙", wantTop: "钥匙藏在钟楼地下"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			items, err := st.SearchMemories(ctx, card, tc.query, 10)
			if err != nil {
				t.Fatalf("SearchMemories %q: %v", tc.query, err)
			}
			if tc.wantZero {
				if len(items) != 0 {
					t.Fatalf("query %q should return zero, got %+v", tc.query, items)
				}
				return
			}
			if len(items) == 0 {
				t.Fatalf("query %q missed expected memory %q", tc.query, tc.wantTop)
			}
			if items[0].Content != tc.wantTop {
				t.Fatalf("query %q top = %q, want %q (all=%+v)", tc.query, items[0].Content, tc.wantTop, items)
			}
			assertFixedMatchReason(t, items[0], tc.query)
			// Unrelated high-importance memory must never ride along on relevance.
			for _, it := range items {
				if it.Content == "港口灯塔的高重要性记录" {
					t.Fatalf("query %q returned unrelated high-importance memory: %+v", tc.query, items)
				}
				if it.Confidence == 0.5 && it.MatchReason == "" {
					t.Fatalf("query %q returned hit without matchReason: %+v", tc.query, it)
				}
			}
		})
	}

	// Specific reason categories for representative samples.
	items, _ := st.SearchMemories(ctx, card, "PTMEMF005", 5)
	if len(items) == 0 || items[0].MatchReason != MemoryMatchTerm {
		t.Fatalf("identifier hit reason = %+v, want term", items)
	}
	items, _ = st.SearchMemories(ctx, card, "钟楼钥匙", 5)
	if len(items) == 0 || items[0].MatchReason != MemoryMatchPhrase {
		t.Fatalf("chinese phrase reason = %+v, want phrase", items)
	}
	items, _ = st.SearchMemories(ctx, card, "仓库钥匙", 5)
	if len(items) == 0 || items[0].MatchReason != MemoryMatchCJKBigram {
		t.Fatalf("bigram-only hit reason = %+v, want cjk_bigram", items)
	}
}

func TestMemoryRankFiltersBeforeScoring(t *testing.T) {
	st, ctx := newMemoryRankStore(t)
	const card = "card_rank_filter"
	sessA, err := st.CreateSession(ctx, "sess_rank_a", card, "A", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession A: %v", err)
	}
	turnA, err := st.AppendTurn(ctx, sessA.ID, "assistant", "floor A", "")
	if err != nil {
		t.Fatalf("AppendTurn A: %v", err)
	}
	sessB, err := st.CreateSession(ctx, "sess_rank_b", card, "B", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession B: %v", err)
	}
	if _, err := st.AppendTurn(ctx, sessB.ID, "assistant", "floor B", ""); err != nil {
		t.Fatalf("AppendTurn B: %v", err)
	}
	owned, err := st.AddMemoryWithMeta(ctx, card, "fact", "钟楼钥匙只属于A会话", sessA.ID, turnA.ID, 100, 0.9)
	if err != nil {
		t.Fatalf("AddMemoryWithMeta owned: %v", err)
	}
	addRankMemory(t, ctx, st, card, "fact", "钟楼钥匙公开事实", 20)

	// Session B must not see A's matching high-importance memory.
	gotB, err := st.SearchMemoriesVisible(ctx, card, sessB.ID, "钟楼钥匙", 10)
	if err != nil {
		t.Fatalf("SearchMemoriesVisible B: %v", err)
	}
	if len(gotB) != 1 || gotB[0].Content != "钟楼钥匙公开事实" {
		t.Fatalf("cross-session filtering failed before ranking: %+v", gotB)
	}
	// Excluding the owning turn hides A's memory even inside session A.
	gotAExcl, err := st.SearchMemoriesVisibleExcludingTurn(ctx, card, sessA.ID, turnA.ID, "钟楼钥匙", 10)
	if err != nil {
		t.Fatalf("SearchMemoriesVisibleExcludingTurn: %v", err)
	}
	for _, it := range gotAExcl {
		if it.ID == owned.ID {
			t.Fatalf("excluded turn memory leaked into recall: %+v", gotAExcl)
		}
	}
	// Inside session A without exclusion both rows are visible, relevance decides.
	gotA, err := st.SearchMemoriesVisible(ctx, card, sessA.ID, "钟楼钥匙", 10)
	if err != nil || len(gotA) != 2 {
		t.Fatalf("SearchMemoriesVisible A: %+v err=%v", gotA, err)
	}
}

func TestMemoryEmptyQueryManagementListUnchanged(t *testing.T) {
	st, ctx := newMemoryRankStore(t)
	const card = "card_rank_list"
	first := addRankMemory(t, ctx, st, card, "event", "普通关键词记录甲", 10)
	second := addRankMemory(t, ctx, st, card, "event", "普通关键词记录乙", 90)

	items, err := st.SearchMemories(ctx, card, "", 10)
	if err != nil {
		t.Fatalf("SearchMemories empty: %v", err)
	}
	if len(items) != 2 || items[0].ID != second.ID || items[1].ID != first.ID {
		t.Fatalf("empty query order changed: %+v", items)
	}
	for _, it := range items {
		if it.MatchReason != "" {
			t.Fatalf("management list should not set matchReason: %+v", it)
		}
	}
	// Whitespace-only query is also the management list.
	items, err = st.SearchMemories(ctx, card, "   ", 10)
	if err != nil || len(items) != 2 || items[0].MatchReason != "" {
		t.Fatalf("blank query should keep management list: %+v err=%v", items, err)
	}
}

func TestMemoryRankAuditNegatives(t *testing.T) {
	rows := []MemoryItem{{ID: 1, Content: "The complicated device"}, {ID: 2, Content: "A black cat waits here"}, {ID: 3, Content: "我们约定去钟楼"}, {ID: 4, Content: "我们明天去港口"}, {ID: 5, Content: "bobcat吗"}}
	for _, q := range []string{"cat", "Is the cat here?", "cat吗"} {
		got := rankMemoryCandidates(rows, q, 5)
		if len(got) != 1 || got[0].ID != 2 {
			t.Errorf("%q: unexpected recall: %v", q, got)
		}
	}
	for _, q := range []string{"我们接下来该做什么", "a", "Is he here?"} {
		if got := rankMemoryCandidates(rows, q, 5); len(got) != 0 {
			t.Errorf("%q: wanted zero, got %v", q, got)
		}
	}
}
