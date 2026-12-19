package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestUpsertPersonaGeneratesUniqueIDs(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "persona_ids.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	seen := make(map[string]bool, 100)
	for i := 0; i < 100; i++ {
		p, err := st.UpsertPersona(ctx, Persona{Name: "同名测试"})
		if err != nil {
			t.Fatalf("UpsertPersona %d: %v", i, err)
		}
		if p.ID == "" || seen[p.ID] {
			t.Fatalf("duplicate or empty persona id at %d: %q", i, p.ID)
		}
		seen[p.ID] = true
	}
}
