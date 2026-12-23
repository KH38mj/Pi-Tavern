package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestMemoriesDeduplicateSameSourceAndCardScopedDelete(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "memories.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	first, err := st.AddMemoryWithSource(ctx, "card_a", "promise", "午夜归还怀表", "sess_1", 41)
	if err != nil {
		t.Fatalf("AddMemoryWithSource first: %v", err)
	}
	second, err := st.AddMemoryWithSource(ctx, "card_a", "event", "午夜归还怀表", "sess_1", 41)
	if err != nil {
		t.Fatalf("AddMemoryWithSource same-source replay: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("same-source replay created new row: first=%d second=%d", first.ID, second.ID)
	}
	if second.Category != "event" || second.SourceSessionID != "sess_1" || second.SourceTurnID != 41 || second.UpdatedAt == 0 {
		t.Fatalf("same-source replay did not refresh category/metadata: %+v", second)
	}
	other, err := st.AddMemoryWithSource(ctx, "card_a", "event", "午夜归还怀表", "sess_2", 42)
	if err != nil {
		t.Fatalf("AddMemoryWithSource other source: %v", err)
	}
	if other.ID == first.ID {
		t.Fatalf("different source reused memory id %d", other.ID)
	}
	if other.SourceSessionID != "sess_2" || other.SourceTurnID != 42 {
		t.Fatalf("other source provenance wrong: %+v", other)
	}
	items, err := st.SearchMemories(ctx, "card_a", "怀表", 10)
	if err != nil || len(items) != 2 {
		t.Fatalf("expected two source-owned memories, got %+v err=%v", items, err)
	}
	for _, m := range items {
		if m.ID == first.ID && (m.SourceSessionID != "sess_1" || m.SourceTurnID != 41 || m.Category != "event") {
			t.Fatalf("different source write overwrote first row: %+v", m)
		}
	}

	// Another card must not be able to delete card_a's memory.
	deleted, err := st.DeleteMemory(ctx, "card_b", first.ID)
	if err != nil || deleted {
		t.Fatalf("cross-card delete should fail: deleted=%v err=%v", deleted, err)
	}
	deleted, err = st.DeleteMemory(ctx, "card_a", first.ID)
	if err != nil || !deleted {
		t.Fatalf("first owner delete failed: deleted=%v err=%v", deleted, err)
	}
	items, _ = st.SearchMemories(ctx, "card_a", "", 10)
	if len(items) != 1 || items[0].ID != other.ID {
		t.Fatalf("deleting first row affected other source: %+v", items)
	}
	deleted, err = st.DeleteMemory(ctx, "card_a", other.ID)
	if err != nil || !deleted {
		t.Fatalf("other owner delete failed: deleted=%v err=%v", deleted, err)
	}
	items, _ = st.SearchMemories(ctx, "card_a", "", 10)
	if len(items) != 0 {
		t.Fatalf("memory not removed: %+v", items)
	}
}

func TestSearchMemoriesRanksMultiKeywordAndChineseBigrams(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "memories_rank.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	_, _ = st.AddMemoryWithSource(ctx, "card_rank", "event", "在钟楼地下发现银色钥匙", "s1", 1)
	_, _ = st.AddMemoryWithSource(ctx, "card_rank", "event", "明天去港口买面包", "s1", 2)
	_, _ = st.AddMemoryWithSource(ctx, "card_rank", "promise", "星港怀表的秘密约定只有船长知道", "s1", 3)

	// Query words are not contiguous in the stored memory, but CJK bigram overlap should recall it first.
	items, err := st.SearchMemories(ctx, "card_rank", "怀表的约定", 5)
	if err != nil || len(items) == 0 {
		t.Fatalf("expected fuzzy memory hit, got %+v err=%v", items, err)
	}
	if items[0].Content != "星港怀表的秘密约定只有船长知道" {
		t.Fatalf("expected exact-topic memory ranked first, got %+v", items)
	}
	// Multi-term whitespace query should rank the memory that contains both terms highest.
	items2, err := st.SearchMemories(ctx, "card_rank", "钟楼 钥匙", 5)
	if err != nil || len(items2) == 0 || items2[0].Content != "在钟楼地下发现银色钥匙" {
		t.Fatalf("expected multi-term hit first, got %+v err=%v", items2, err)
	}
}

func TestMemoryMetaPersistsAndDuplicateUpdatesMeta(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "memmeta.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	item, err := st.AddMemoryWithMeta(ctx, "card_meta", "fact", "钥匙藏在钟楼地下", "s1", 7, 88, 0.45)
	if err != nil {
		t.Fatalf("AddMemoryWithMeta: %v", err)
	}
	if item.Importance != 88 || item.Confidence != 0.45 {
		t.Fatalf("importance/confidence not saved: %+v", item)
	}
	// Default writer on same-source duplicate must preserve existing importance/confidence.
	dup, err := st.AddMemoryWithSource(ctx, "card_meta", "promise", "钥匙藏在钟楼地下", "s1", 7)
	if err != nil {
		t.Fatalf("AddMemoryWithSource duplicate: %v", err)
	}
	if dup.ID != item.ID || dup.Importance != 88 || dup.Confidence != 0.45 || dup.Category != "promise" {
		t.Fatalf("duplicate update lost metadata: %+v", dup)
	}
	mems, err := st.SearchMemories(ctx, "card_meta", "钟楼钥匙", 5)
	if err != nil || len(mems) != 1 || mems[0].Importance != 88 {
		t.Fatalf("SearchMemories meta missing: %+v err=%v", mems, err)
	}
}
