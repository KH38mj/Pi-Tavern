package store

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

func TestResolveActiveWorldbookEntries(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "worldbooks.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Seed deterministic updated_at timestamps via SQL after upsert so ordering is deterministic.
	upsert := func(id, name string, global bool, updatedAt int64, uids ...string) {
		t.Helper()
		entries := make([]card.LoreEntrySummary, len(uids))
		for i, u := range uids {
			entries[i] = card.LoreEntrySummary{
				UID:     u,
				Keys:    []string{u},
				Content: "content_" + u,
				Enabled: true,
			}
		}
		if _, err := st.UpsertWorldbook(ctx, id, name, entries, global); err != nil {
			t.Fatalf("UpsertWorldbook %s: %v", id, err)
		}
		if _, err := st.db.ExecContext(ctx, `UPDATE worldbooks SET updated_at = ? WHERE id = ?`, updatedAt, id); err != nil {
			t.Fatalf("update updated_at %s: %v", id, err)
		}
	}

	upsert("wb_global_old", "Global Old", true, 100, "g1")
	upsert("wb_global_new", "Global New", true, 300, "g2", "g3")
	upsert("wb_bound_old", "Bound Old", false, 200, "b1")
	upsert("wb_bound_new", "Bound New", false, 400, "b2")
	upsert("wb_inactive", "Inactive", false, 500, "i1")

	assertBookIDs := func(t *testing.T, books []StandaloneWorldbook, want ...string) {
		t.Helper()
		if len(books) != len(want) {
			t.Fatalf("book count mismatch: got %d (%+v), want %d (%v)", len(books), books, len(want), want)
		}
		for i, w := range want {
			if books[i].ID != w {
				t.Fatalf("book[%d].ID = %q, want %q", i, books[i].ID, w)
			}
			if books[i].Entries != nil {
				t.Fatalf("book[%d].Entries should be nil on metadata, got %d", i, len(books[i].Entries))
			}
		}
	}

	t.Run("nil session returns global only in order", func(t *testing.T) {
		entries, books := st.ResolveActiveWorldbookEntries(ctx, nil)
		assertBookIDs(t, books, "wb_global_new", "wb_global_old")
		wantUIDs := []string{"ext:wb_global_new:0:g2", "ext:wb_global_new:1:g3", "ext:wb_global_old:0:g1"}
		if len(entries) != len(wantUIDs) {
			t.Fatalf("entries len=%d, want %d", len(entries), len(wantUIDs))
		}
		for i, u := range wantUIDs {
			if entries[i].UID != u {
				t.Fatalf("entries[%d].UID = %q, want %q", i, entries[i].UID, u)
			}
		}
		if entries[0].World != "Global New" || entries[2].World != "Global Old" {
			t.Fatalf("unexpected World names: %+v", entries)
		}
	})

	t.Run("empty and whitespace bound IDs return global only", func(t *testing.T) {
		_, books := st.ResolveActiveWorldbookEntries(ctx, &Session{WorldbookIDs: []string{"", "   "}})
		assertBookIDs(t, books, "wb_global_new", "wb_global_old")
	})

	t.Run("combined global, bound, overlapping, duplicate, whitespace, missing", func(t *testing.T) {
		sess := &Session{
			WorldbookIDs: []string{
				"  wb_bound_old ",
				"wb_global_new", // overlaps global: must only appear once
				"wb_bound_new",
				"wb_bound_old", // duplicate
				"wb_missing",   // nonexistent
				"   ",
			},
		}
		entries, books := st.ResolveActiveWorldbookEntries(ctx, sess)
		assertBookIDs(t, books, "wb_global_new", "wb_global_old", "wb_bound_new", "wb_bound_old")
		wantUIDs := []string{
			"ext:wb_global_new:0:g2",
			"ext:wb_global_new:1:g3",
			"ext:wb_global_old:0:g1",
			"ext:wb_bound_new:0:b2",
			"ext:wb_bound_old:0:b1",
		}
		if len(entries) != len(wantUIDs) {
			t.Fatalf("entries len=%d, want %d", len(entries), len(wantUIDs))
		}
		for i, u := range wantUIDs {
			if entries[i].UID != u {
				t.Fatalf("entries[%d].UID = %q, want %q", i, entries[i].UID, u)
			}
		}
	})

	t.Run("large bound ID list chunks safely", func(t *testing.T) {
		ids := make([]string, 0, activeWorldbookIDBatchSize+10)
		for i := 0; i < activeWorldbookIDBatchSize+5; i++ {
			ids = append(ids, fmt.Sprintf("wb_missing_%d", i))
		}
		ids = append(ids, "wb_bound_old", "wb_bound_new", "wb_global_old")
		_, books := st.ResolveActiveWorldbookEntries(ctx, &Session{WorldbookIDs: ids})
		assertBookIDs(t, books, "wb_global_new", "wb_global_old", "wb_bound_new", "wb_bound_old")
	})
}

func TestWorldbooksActiveQueryPlan(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "worldbooks_plan.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	for i := 0; i < 20; i++ {
		_, err := st.UpsertWorldbook(ctx, fmt.Sprintf("wb_%02d", i), fmt.Sprintf("WB %d", i), []card.LoreEntrySummary{{UID: "1", Content: "x"}}, i == 0)
		if err != nil {
			t.Fatalf("UpsertWorldbook %d: %v", i, err)
		}
	}

	globalOnlyPlan := explainQueryPlan(t, st.db, `
		SELECT id, name, entry_count, global_enabled, created_at, updated_at, entries_json
		FROM worldbooks
		WHERE global_enabled < 0 OR global_enabled > 0
		ORDER BY global_enabled DESC, updated_at DESC
	`)
	if !strings.Contains(globalOnlyPlan, "USING INDEX idx_worldbooks_global_updated") {
		t.Fatalf("expected global-only query to use idx_worldbooks_global_updated, got:\n%s", globalOnlyPlan)
	}
	for _, line := range strings.Split(globalOnlyPlan, "\n") {
		if strings.Contains(line, "SCAN worldbooks") && !strings.Contains(line, "USING INDEX") {
			t.Fatalf("expected global-only query to avoid bare table scan, got:\n%s", globalOnlyPlan)
		}
	}

	combinedPlan := explainQueryPlan(t, st.db, `
		SELECT id, name, entry_count, global_enabled, created_at, updated_at, entries_json
		FROM worldbooks
		WHERE global_enabled < 0 OR global_enabled > 0 OR id IN (?, ?)
		ORDER BY global_enabled DESC, updated_at DESC
	`, "wb_01", "wb_02")
	if !strings.Contains(combinedPlan, "USING INDEX idx_worldbooks_global_updated") {
		t.Fatalf("expected combined query to use idx_worldbooks_global_updated, got:\n%s", combinedPlan)
	}
	for _, line := range strings.Split(combinedPlan, "\n") {
		if strings.Contains(line, "SCAN worldbooks") && !strings.Contains(line, "USING INDEX") {
			t.Fatalf("expected combined query to avoid bare table scan, got:\n%s", combinedPlan)
		}
	}
}

func BenchmarkResolveActiveWorldbookEntries(b *testing.B) {
	ctx := context.Background()
	st, err := Open(filepath.Join(b.TempDir(), "worldbooks_bench.db"))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer st.Close()

	makeEntries := func(prefix string, n int) []card.LoreEntrySummary {
		entries := make([]card.LoreEntrySummary, n)
		for i := range entries {
			entries[i] = card.LoreEntrySummary{
				UID:     fmt.Sprintf("%s_%d", prefix, i),
				Keys:    []string{fmt.Sprintf("key_%s_%d", prefix, i), "tavern", "lore"},
				Comment: fmt.Sprintf("Entry %s #%d", prefix, i),
				Content: fmt.Sprintf("Detailed worldbook lore content for %s entry %d with enough text to represent realistic JSON decoding cost.", prefix, i),
				Enabled: true,
			}
		}
		return entries
	}

	// 100 inactive worldbooks with 50 entries each.
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("wb_inactive_%03d", i)
		if _, err := st.UpsertWorldbook(ctx, id, "Inactive "+id, makeEntries(id, 50), false); err != nil {
			b.Fatalf("UpsertWorldbook inactive %d: %v", i, err)
		}
	}
	// 2 globally enabled worldbooks.
	for i := 0; i < 2; i++ {
		id := fmt.Sprintf("wb_global_%02d", i)
		if _, err := st.UpsertWorldbook(ctx, id, "Global "+id, makeEntries(id, 20), true); err != nil {
			b.Fatalf("UpsertWorldbook global %d: %v", i, err)
		}
	}
	// 2 session-bound worldbooks.
	boundIDs := make([]string, 0, 2)
	for i := 0; i < 2; i++ {
		id := fmt.Sprintf("wb_bound_%02d", i)
		if _, err := st.UpsertWorldbook(ctx, id, "Bound "+id, makeEntries(id, 20), false); err != nil {
			b.Fatalf("UpsertWorldbook bound %d: %v", i, err)
		}
		boundIDs = append(boundIDs, id)
	}

	sess := &Session{
		ID:           "sess_bench",
		WorldbookIDs: boundIDs,
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		entries, books := st.ResolveActiveWorldbookEntries(ctx, sess)
		if len(books) != 4 || len(entries) != 80 {
			b.Fatalf("unexpected active worldbooks: books=%d entries=%d", len(books), len(entries))
		}
	}
}
