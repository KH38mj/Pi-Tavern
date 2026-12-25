package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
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

func explainQueryPlan(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN %q: %v", query, err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		lines = append(lines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("query plan rows err: %v", err)
	}
	return strings.Join(lines, "\n")
}

func TestMemoriesSourceTurnIndexQueryPlan(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "memories_plan.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if _, err := st.AddMemoryWithSource(ctx, "card_a", "fact", "fact 1", "sess_1", 10); err != nil {
		t.Fatalf("AddMemoryWithSource: %v", err)
	}

	cases := []struct {
		name  string
		query string
		args  []any
	}{
		{
			name:  "syncMemoriesActiveForTurnTx",
			query: `UPDATE memories SET active = CASE WHEN COALESCE(source_swipe_index,0) = ? THEN 1 ELSE 0 END WHERE source_session_id = ? AND source_turn_id = ?`,
			args:  []any{0, "sess_1", int64(10)},
		},
		{
			name:  "turnSwipeSideStateTx",
			query: `SELECT COUNT(1) FROM memories WHERE source_session_id = ? AND source_turn_id = ?`,
			args:  []any{"sess_1", int64(10)},
		},
		{
			name:  "swipeReplacementDelete",
			query: `DELETE FROM memories WHERE source_session_id = ? AND source_turn_id = ? AND COALESCE(source_swipe_index,0) >= ?`,
			args:  []any{"sess_1", int64(10), 1},
		},
		{
			name:  "deleteSession",
			query: `DELETE FROM memories WHERE source_session_id = ?`,
			args:  []any{"sess_1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := explainQueryPlan(t, st.db, tc.query, tc.args...)
			if !strings.Contains(plan, "idx_memories_source_turn") {
				t.Fatalf("expected plan to use idx_memories_source_turn, got:\n%s", plan)
			}
			if strings.Contains(plan, "SCAN memories") {
				t.Fatalf("expected indexed search instead of full table scan, got:\n%s", plan)
			}
		})
	}
}

func TestMemoriesSourceTurnIndexLegacyMigration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy_memories.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open legacy: %v", err)
	}
	// Legacy schema without source_session_id or source_turn_id columns.
	_, err = rawDB.Exec(`
		CREATE TABLE memories (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			card_id TEXT NOT NULL,
			category TEXT NOT NULL,
			content TEXT NOT NULL,
			created_at INTEGER NOT NULL
		);
		INSERT INTO memories (card_id, category, content, created_at)
		VALUES ('card_legacy', 'fact', 'legacy memory', 1000);
	`)
	if err != nil {
		rawDB.Close()
		t.Fatalf("seed legacy memories table: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open on legacy db: %v", err)
	}
	defer st.Close()

	var idxName string
	if err := st.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'idx_memories_source_turn'`).Scan(&idxName); err != nil {
		t.Fatalf("idx_memories_source_turn missing after legacy migration: %v", err)
	}
	plan := explainQueryPlan(t, st.db, `SELECT COUNT(1) FROM memories WHERE source_session_id = ? AND source_turn_id = ?`, "sess_1", int64(1))
	if !strings.Contains(plan, "idx_memories_source_turn") {
		t.Fatalf("expected migrated db to use idx_memories_source_turn, got:\n%s", plan)
	}
}

func BenchmarkSyncMemoriesActiveForTurn10k(b *testing.B) {
	ctx := context.Background()
	st, err := Open(filepath.Join(b.TempDir(), "memories_bench.db"))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer st.Close()

	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		b.Fatalf("BeginTx seed: %v", err)
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO memories (card_id, category, content, source_session_id, source_turn_id, source_swipe_index, active, created_at, updated_at)
		VALUES (?, 'fact', ?, ?, ?, ?, 1, 1000, 1000)
	`)
	if err != nil {
		tx.Rollback()
		b.Fatalf("Prepare seed: %v", err)
	}
	for i := 0; i < 10000; i++ {
		cardID := fmt.Sprintf("card_%02d", i%10)
		sessID := fmt.Sprintf("sess_%03d", i%100)
		turnID := int64(i/100 + 1)
		swipeIdx := i % 3
		if _, err := stmt.ExecContext(ctx, cardID, fmt.Sprintf("memory content %d", i), sessID, turnID, swipeIdx); err != nil {
			stmt.Close()
			tx.Rollback()
			b.Fatalf("seed row %d: %v", i, err)
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		b.Fatalf("Commit seed: %v", err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		tx, err := st.db.BeginTx(ctx, nil)
		if err != nil {
			b.Fatalf("BeginTx: %v", err)
		}
		if err := syncMemoriesActiveForTurnTx(ctx, tx, "sess_042", 50, i%3); err != nil {
			tx.Rollback()
			b.Fatalf("syncMemoriesActiveForTurnTx: %v", err)
		}
		if err := tx.Rollback(); err != nil {
			b.Fatalf("Rollback: %v", err)
		}
	}
}

