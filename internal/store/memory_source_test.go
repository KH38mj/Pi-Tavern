package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestMemorySourcesStaySeparateAndDeleteIsolated(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "memory_sources.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	cardID := "card_sources"
	content := "钟楼钥匙由守夜人保管"
	type saved struct {
		sess *Session
		mem  *MemoryItem
	}
	savedRows := make([]saved, 0, 3)
	for _, name := range []string{"A", "B", "C"} {
		sess, err := st.CreateSession(ctx, "sess_"+name, cardID, name, "", `{}`)
		if err != nil {
			t.Fatalf("CreateSession %s: %v", name, err)
		}
		turn, err := st.AppendTurn(ctx, sess.ID, "assistant", "floor "+name, "")
		if err != nil {
			t.Fatalf("AppendTurn %s: %v", name, err)
		}
		mem, err := st.AddMemoryWithMeta(ctx, cardID, "fact", content, sess.ID, turn.ID, 50, 0.8)
		if err != nil {
			t.Fatalf("AddMemoryWithMeta %s: %v", name, err)
		}
		savedRows = append(savedRows, saved{sess: sess, mem: mem})
	}
	ids := map[int64]bool{}
	for i, row := range savedRows {
		if ids[row.mem.ID] {
			t.Fatalf("source %d reused memory id %d", i, row.mem.ID)
		}
		ids[row.mem.ID] = true
		if row.mem.SourceSessionID != row.sess.ID || row.mem.SourceTurnID == 0 {
			t.Fatalf("source %d memory provenance wrong: %+v", i, row.mem)
		}
		visible, err := st.SearchMemoriesVisible(ctx, cardID, row.sess.ID, "", 20)
		if err != nil {
			t.Fatalf("SearchMemoriesVisible %s: %v", row.sess.ID, err)
		}
		if len(visible) != 1 || visible[0].ID != row.mem.ID {
			t.Fatalf("session %s saw cross-session memories: %+v", row.sess.ID, visible)
		}
	}

	// Another session cannot delete A's source-owned memory.
	deleted, err := st.DeleteMemoryForSession(ctx, cardID, savedRows[2].sess.ID, savedRows[0].mem.ID)
	if err != nil || deleted {
		t.Fatalf("cross-session delete should fail: deleted=%v err=%v", deleted, err)
	}
	// Delete B only.
	deleted, err = st.DeleteMemoryForSession(ctx, cardID, savedRows[1].sess.ID, savedRows[1].mem.ID)
	if err != nil || !deleted {
		t.Fatalf("delete B failed: deleted=%v err=%v", deleted, err)
	}
	for i, row := range savedRows {
		visible, err := st.SearchMemoriesVisible(ctx, cardID, row.sess.ID, "", 20)
		if err != nil {
			t.Fatalf("SearchMemoriesVisible after delete %d: %v", i, err)
		}
		if i == 1 {
			if len(visible) != 0 {
				t.Fatalf("deleted B memory still visible: %+v", visible)
			}
			continue
		}
		if len(visible) != 1 || visible[0].ID != row.mem.ID {
			t.Fatalf("deleting B affected source %d: %+v", i, visible)
		}
	}
	all, err := st.SearchMemories(ctx, cardID, "", 20)
	if err != nil || len(all) != 2 {
		t.Fatalf("expected A and C rows after deleting B, got %+v err=%v", all, err)
	}
}

func TestOrdinaryMemoryWriteResolvesCurrentCandidateWithoutRevivingInactive(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "memory_candidates.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	cardID := "card_candidates"
	content := "双候选同文记忆"
	sess, err := st.CreateSession(ctx, "sess_candidates", cardID, "C", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	tx0, err := st.BeginTurnTransaction(ctx, sess.ID, "regenerate", nil)
	if err != nil {
		t.Fatalf("BeginTurnTransaction candidate0: %v", err)
	}
	if err := st.StageTurnOperation(ctx, tx0, "save0", "memory_save", StagedMemoryPayload{Category: "fact", Content: content, Importance: 40, Confidence: 0.4}); err != nil {
		t.Fatalf("Stage candidate0: %v", err)
	}
	turn, err := st.CommitTurnTransaction(ctx, tx0, TurnCommitPayload{Content: "cand0", Regenerate: true})
	if err != nil {
		t.Fatalf("Commit candidate0: %v", err)
	}
	tx1, err := st.BeginTurnTransaction(ctx, sess.ID, "regenerate", nil)
	if err != nil {
		t.Fatalf("BeginTurnTransaction candidate1: %v", err)
	}
	if err := st.StageTurnOperation(ctx, tx1, "save1", "memory_save", StagedMemoryPayload{Category: "fact", Content: content, Importance: 70, Confidence: 0.7}); err != nil {
		t.Fatalf("Stage candidate1: %v", err)
	}
	if _, err := st.CommitTurnTransaction(ctx, tx1, TurnCommitPayload{Content: "cand1", Regenerate: true}); err != nil {
		t.Fatalf("Commit candidate1: %v", err)
	}

	type rawMemory struct {
		id         int64
		swipe      int
		active     int
		importance int
	}
	readRows := func() map[int]rawMemory {
		rows, err := st.db.QueryContext(ctx, `SELECT id, COALESCE(source_swipe_index,0), active, importance FROM memories WHERE card_id=? AND content=? ORDER BY COALESCE(source_swipe_index,0) ASC`, cardID, content)
		if err != nil {
			t.Fatalf("query raw memories: %v", err)
		}
		defer rows.Close()
		out := map[int]rawMemory{}
		for rows.Next() {
			var m rawMemory
			if err := rows.Scan(&m.id, &m.swipe, &m.active, &m.importance); err != nil {
				t.Fatalf("scan raw memory: %v", err)
			}
			out[m.swipe] = m
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("raw memory rows: %v", err)
		}
		return out
	}
	rowsBySwipe := readRows()
	if len(rowsBySwipe) != 2 || rowsBySwipe[0].active != 0 || rowsBySwipe[0].importance != 40 || rowsBySwipe[1].active != 1 || rowsBySwipe[1].importance != 70 {
		t.Fatalf("unexpected candidate rows before ordinary write: %+v", rowsBySwipe)
	}

	// Ordinary entry with a real floor must resolve the current candidate (1),
	// not overwrite or reactivate candidate 0.
	updated, err := st.AddMemoryWithMeta(ctx, cardID, "fact", content, sess.ID, turn.ID, 77, 0.33)
	if err != nil {
		t.Fatalf("AddMemoryWithMeta current candidate1: %v", err)
	}
	if updated.ID != rowsBySwipe[1].id || updated.SourceSwipeIdx != 1 || updated.Importance != 77 {
		t.Fatalf("ordinary write did not target current candidate1: %+v rows=%+v", updated, rowsBySwipe)
	}
	rowsBySwipe = readRows()
	if rowsBySwipe[0].active != 0 || rowsBySwipe[0].importance != 40 || rowsBySwipe[1].active != 1 || rowsBySwipe[1].importance != 77 {
		t.Fatalf("ordinary write revived or changed inactive candidate0: %+v", rowsBySwipe)
	}

	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, turn.ID, 0); err != nil {
		t.Fatalf("switch to candidate0: %v", err)
	}
	updated0, err := st.AddMemoryWithMeta(ctx, cardID, "fact", content, sess.ID, turn.ID, 55, 0.55)
	if err != nil {
		t.Fatalf("AddMemoryWithMeta current candidate0: %v", err)
	}
	if updated0.ID != rowsBySwipe[0].id || updated0.SourceSwipeIdx != 0 || updated0.Importance != 55 {
		t.Fatalf("ordinary write did not target current candidate0: %+v rows=%+v", updated0, rowsBySwipe)
	}
	rowsBySwipe = readRows()
	if rowsBySwipe[0].active != 1 || rowsBySwipe[0].importance != 55 || rowsBySwipe[1].active != 0 || rowsBySwipe[1].importance != 77 {
		t.Fatalf("ordinary write changed inactive candidate1: %+v", rowsBySwipe)
	}
	if _, _, err := st.SwitchTurnSwipeWithSession(ctx, turn.ID, 1); err != nil {
		t.Fatalf("switch back to candidate1: %v", err)
	}
	visible, err := st.SearchMemoriesVisible(ctx, cardID, sess.ID, "", 20)
	if err != nil || len(visible) != 1 || visible[0].ID != rowsBySwipe[1].id || visible[0].Importance != 77 {
		t.Fatalf("candidate1 memory not restored after switch: %+v err=%v", visible, err)
	}
}

func TestLegacyMemoryDatabaseReopensWithSharedRule(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy_memories.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw sql.Open: %v", err)
	}
	if _, err := raw.ExecContext(ctx, `
		CREATE TABLE memories (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			card_id TEXT NOT NULL,
			category TEXT NOT NULL,
			content TEXT NOT NULL,
			created_at INTEGER NOT NULL
		);
		INSERT INTO memories(card_id, category, content, created_at) VALUES ('card_legacy', 'fact', '旧库钟楼钥匙在喷泉下', 12345);
	`); err != nil {
		t.Fatalf("create legacy schema: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open legacy db: %v", err)
	}
	legacy, err := st.SearchMemoriesVisible(ctx, "card_legacy", "sess_new", "钟楼钥匙", 10)
	if err != nil || len(legacy) != 1 {
		t.Fatalf("legacy shared memory unreadable: %+v err=%v", legacy, err)
	}
	if legacy[0].ID != 1 || legacy[0].SourceSessionID != "" || legacy[0].SourceTurnID != 0 || legacy[0].Importance != 50 || legacy[0].Confidence != 0.8 {
		t.Fatalf("legacy defaults not preserved: %+v", legacy[0])
	}
	shared, err := st.AddMemoryWithSource(ctx, "card_legacy", "promise", "旧库钟楼钥匙在喷泉下", "", 0)
	if err != nil {
		t.Fatalf("explicit shared replay: %v", err)
	}
	if shared.ID != legacy[0].ID || shared.Category != "promise" || shared.Importance != 50 || shared.Confidence != 0.8 {
		t.Fatalf("explicit shared replay did not update legacy row: %+v", shared)
	}

	sess, err := st.CreateSession(ctx, "sess_legacy", "card_legacy", "L", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	turn, err := st.AppendTurn(ctx, sess.ID, "assistant", "legacy floor", "")
	if err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	scoped, err := st.AddMemoryWithMeta(ctx, "card_legacy", "fact", "旧库钟楼钥匙在喷泉下", sess.ID, turn.ID, 88, 0.66)
	if err != nil {
		t.Fatalf("session-scoped write: %v", err)
	}
	if scoped.ID == legacy[0].ID || scoped.SourceSessionID != sess.ID || scoped.SourceTurnID != turn.ID {
		t.Fatalf("session-scoped write took over shared legacy row: %+v", scoped)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close before reopen: %v", err)
	}

	st, err = Open(dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer st.Close()
	visible, err := st.SearchMemoriesVisible(ctx, "card_legacy", sess.ID, "", 10)
	if err != nil || len(visible) != 2 {
		t.Fatalf("session should see shared + own after reopen: %+v err=%v", visible, err)
	}
	other, err := st.SearchMemoriesVisible(ctx, "card_legacy", "sess_other", "", 10)
	if err != nil || len(other) != 1 || other[0].ID != legacy[0].ID || other[0].Category != "promise" {
		t.Fatalf("other session should see only shared legacy after reopen: %+v err=%v", other, err)
	}
	replay, err := st.AddMemoryWithMeta(ctx, "card_legacy", "fact", "旧库钟楼钥匙在喷泉下", sess.ID, turn.ID, 10, 0.1)
	if err != nil {
		t.Fatalf("same-source replay after reopen: %v", err)
	}
	if replay.ID != scoped.ID || replay.Importance != 10 || replay.Confidence != 0.1 {
		t.Fatalf("same-source replay after reopen failed: %+v", replay)
	}
}

func TestMemoryWriteSurfacesDatabaseErrors(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "memory_errors.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	cardID := "card_errors"
	sess, err := st.CreateSession(ctx, "sess_errors", cardID, "E", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	turn, err := st.AppendTurn(ctx, sess.ID, "assistant", "error floor", "")
	if err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	if _, err := st.AddMemoryWithMeta(ctx, cardID, "fact", "故障演练记忆", sess.ID, turn.ID, 60, 0.6); err != nil {
		t.Fatalf("seed memory: %v", err)
	}

	if _, err := st.db.ExecContext(ctx, `CREATE TRIGGER fail_memory_update BEFORE UPDATE ON memories BEGIN SELECT RAISE(ABORT, 'blocked memory update'); END;`); err != nil {
		t.Fatalf("create update failure trigger: %v", err)
	}
	if _, err := st.AddMemoryWithSource(ctx, cardID, "promise", "故障演练记忆", sess.ID, turn.ID); err == nil || !strings.Contains(err.Error(), "blocked memory update") {
		t.Fatalf("update failure was swallowed: %v", err)
	}
	items, err := st.SearchMemoriesVisible(ctx, cardID, sess.ID, "", 10)
	if err != nil || len(items) != 1 || items[0].Category != "fact" || items[0].Importance != 60 {
		t.Fatalf("failed update still changed memory: %+v err=%v", items, err)
	}

	if _, err := st.db.ExecContext(ctx, `DROP TRIGGER fail_memory_update`); err != nil {
		t.Fatalf("drop update trigger: %v", err)
	}
	if _, err := st.db.ExecContext(ctx, `CREATE TRIGGER fail_memory_insert BEFORE INSERT ON memories BEGIN SELECT RAISE(ABORT, 'blocked memory insert'); END;`); err != nil {
		t.Fatalf("create insert failure trigger: %v", err)
	}
	if _, err := st.AddMemoryWithSource(ctx, cardID, "fact", "另一条故障演练记忆", sess.ID, turn.ID); err == nil || !strings.Contains(err.Error(), "blocked memory insert") {
		t.Fatalf("insert failure was swallowed: %v", err)
	}
	items, err = st.SearchMemoriesVisible(ctx, cardID, sess.ID, "", 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("failed insert still changed memories: %+v err=%v", items, err)
	}
}

func TestMemorySameSourceConcurrentReplayDeduplicates(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "memory_concurrent.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	cardID := "card_concurrent"
	content := "并发重放记忆"
	sess, err := st.CreateSession(ctx, "sess_concurrent", cardID, "P", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	turn, err := st.AppendTurn(ctx, sess.ID, "assistant", "concurrent floor", "")
	if err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}

	const workers = 16
	ids := make(chan int64, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			item, err := st.AddMemoryWithSource(ctx, cardID, "fact", content, sess.ID, turn.ID)
			if err != nil {
				errs <- err
				return
			}
			ids <- item.ID
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent replay error: %v", err)
	}
	var firstID int64
	count := 0
	for id := range ids {
		if firstID == 0 {
			firstID = id
		} else if id != firstID {
			t.Fatalf("concurrent replay returned different ids: first=%d got=%d", firstID, id)
		}
		count++
	}
	if count != workers {
		t.Fatalf("expected %d replay results, got %d", workers, count)
	}
	var rows int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM memories WHERE card_id=? AND content=?`, cardID, content).Scan(&rows); err != nil {
		t.Fatalf("count memories: %v", err)
	}
	if rows != 1 {
		t.Fatalf("concurrent replay created %d rows", rows)
	}
}
