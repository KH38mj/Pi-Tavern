package webui

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestUsageActivitySeparateAndReadOnly(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "activity.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, sid := range []string{"first", "other", "draft"} {
		card := "card"
		if sid == "draft" {
			card = store.ScratchCardID
		}
		if _, err := db.CreateSession(ctx, sid, card, sid, "", "{}"); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := db.BeginTurnTransaction(ctx, "first", "send", []string{"card_lore"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AuthorizeTurnToolCall(ctx, tx, "private-id", "card_lore", `{"query":"private-query"}`); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteTurnToolCall(ctx, tx, "private-id", "private-result", "completed"); err != nil {
		t.Fatal(err)
	}
	if err := db.RevokeTurnTransaction(ctx, tx.RunID, "private-stop"); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(db)
	for _, sid := range []string{"first", "other", "draft", "first"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/api/usage?sessionId="+sid, nil))
		var got struct {
			Attempts []store.UsageAttempt
			Activity []store.RunActivity
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Attempts == nil || len(got.Attempts) != 0 || got.Activity == nil || strings.Contains(w.Body.String(), "private-") {
			t.Fatalf("invalid ledger response for %s", sid)
		}
		if sid != "first" {
			if len(got.Activity) != 0 {
				t.Fatal("cross-session activity")
			}
			continue
		}
		if len(got.Activity) != 1 || got.Activity[0].RunID != tx.RunID || got.Activity[0].Story != "revoked" || len(got.Activity[0].Tools) != 1 || got.Activity[0].Tools[0].Status != "returned" {
			t.Fatal("tool and story statuses conflated")
		}
	}
}
