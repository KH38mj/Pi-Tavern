package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestMemoriesDeduplicateProvenanceAndCardScopedDelete(t *testing.T) {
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
	second, err := st.AddMemoryWithSource(ctx, "card_a", "event", "午夜归还怀表", "sess_2", 42)
	if err != nil {
		t.Fatalf("AddMemoryWithSource duplicate: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("duplicate memory created new row: first=%d second=%d", first.ID, second.ID)
	}
	if second.Category != "event" || second.SourceSessionID != "sess_2" || second.SourceTurnID != 42 || second.UpdatedAt == 0 {
		t.Fatalf("duplicate save did not refresh provenance/category: %+v", second)
	}
	items, err := st.SearchMemories(ctx, "card_a", "怀表", 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("expected one deduplicated memory, got %+v err=%v", items, err)
	}

	// Another card must not be able to delete card_a's memory.
	deleted, err := st.DeleteMemory(ctx, "card_b", first.ID)
	if err != nil || deleted {
		t.Fatalf("cross-card delete should fail: deleted=%v err=%v", deleted, err)
	}
	deleted, err = st.DeleteMemory(ctx, "card_a", first.ID)
	if err != nil || !deleted {
		t.Fatalf("owner delete failed: deleted=%v err=%v", deleted, err)
	}
	items, _ = st.SearchMemories(ctx, "card_a", "", 10)
	if len(items) != 0 {
		t.Fatalf("memory not removed: %+v", items)
	}
}
