package store

import (
	"context"
	"errors"
	"github.com/pi-tavern/pi-tavern/internal/world"
	"path/filepath"
	"testing"
)

func TestWorldSystemTail(t *testing.T) {
	ctx := context.Background()
	for _, sid := range []string{"story", "tmp_story"} {
		t.Run(sid, func(t *testing.T) {
			db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "story.db"))
			v := worldApply(t, db, worldFixture(t, db, sid), world.AdvanceClock, "", 60)
			if _, err := db.AppendTurn(ctx, sid, "system", "notice", "{}"); err != nil {
				t.Fatal(err)
			}
			for _, i := range []int{1, 0} {
				if _, err := db.SwitchTurnSwipe(ctx, v.TurnID, i); err != nil {
					t.Fatal(err)
				}
				if worldRead(t, db, sid).Minute != int64(60*(1-i)) {
					t.Fatal("wrong clock")
				}
			}
			if _, err := db.AppendTurn(ctx, sid, "user", "a later turn", "{}"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.SwitchTurnSwipe(ctx, v.TurnID, 1); !errors.Is(err, ErrHistoricalSwipeNeedsFork) {
				t.Fatal(err)
			}
		})
	}
}
func TestWorldDiscardChapterHandles(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"promote", "delete", "reset"} {
		t.Run(mode, func(t *testing.T) {
			db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "story.db"))
			v := worldFixture(t, db, "tmp_story")
			sid := v.SessionID
			ch, err := db.AppendSessionChapter(ctx, SessionChapter{SessionID: sid, StartFloor: 1, EndFloor: 1, StartTurnID: v.TurnID, EndTurnID: v.TurnID, Summary: "summary"})
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "promote":
				_, _, err = db.PromoteSession(ctx, sid, "story", "")
			case "delete":
				err = db.DeleteSession(ctx, sid)
			case "reset":
				_, _, err = db.ResetEphemeralSessionWithSwipes(ctx, sid, []string{"new"}, 0, "{}")
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []int64{v.TurnID, ch.ID} {
				if _, ok := db.ephTurnToSess[id]; ok {
					t.Fatal("retired handle retained")
				}
			}
		})
	}
}
