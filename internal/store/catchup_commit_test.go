package store

import (
	"context"
	"errors"
	"testing"
)

func TestCatchupOneChargeOneResult(t *testing.T) {
	ctx := context.Background()
	for _, tier := range []int{1, 2} {
		st := openRollupTestStore(t)
		const sid = "charged"
		turns := newDigestTurns(t, st, sid, 5)
		g := testCatchupGrant("grant", sid)
		if err := st.PutCatchupGrant(ctx, g); err != nil {
			t.Fatal(err)
		}
		c := testCatchupCharge(g, "op", "run", 1, tier, 32, 10)
		if err := st.ReserveCatchup(ctx, c); err != nil {
			t.Fatal(err)
		}
		d := ChapterDigest{SessionID: sid, Summary: "short", View: "v", Policy: "p"}
		if tier == 2 {
			d.Sources = []SessionChapter{addDigestChapter(t, st, sid, turns, 1, 2), addDigestChapter(t, st, sid, turns, 3, 4)}
		}
		commit := func(c CatchupCharge, start int) error {
			if tier == 2 {
				return st.CommitCatchupDigest(ctx, d, c)
			}
			chs, err := st.ListSessionChapters(ctx, sid)
			if err != nil {
				return err
			}
			_, err = st.CommitCatchupChapter(ctx, ChapterRollupCommit{SessionID: sid, Snapshot: CaptureChapterRollupSnapshot(turns[start:start+2], start+1, chs), Chapter: SessionChapter{Pinned: true, Summary: "first"}}, c)
			return err
		}
		if err := commit(c, 0); !errors.Is(err, ErrCatchupDenied) {
			t.Fatalf("pending %d: %v", tier, err)
		}
		recordCatchupSuccess(t, st, c)
		bad := c
		bad.Protocol = "chat"
		if err := commit(bad, 0); !errors.Is(err, ErrCatchupDenied) {
			t.Fatalf("protocol: %v", err)
		}
		bad = c
		bad.Tier = 3 - tier
		if err := commit(bad, 0); !errors.Is(err, ErrCatchupDenied) {
			t.Fatalf("tier: %v", err)
		}
		if tier == 2 {
			badD := d
			badD.Sources = append([]SessionChapter(nil), d.Sources...)
			badD.Sources[1].Summary = "stale"
			if err := st.CommitCatchupDigest(ctx, badD, c); !errors.Is(err, ErrChapterDigestConflict) {
				t.Fatalf("stale %v", err)
			}
		}
		if err := commit(c, 0); err != nil {
			t.Fatalf("commit tier %d: %v", tier, err)
		}
		d.View = "other"
		if err := commit(c, 2); !errors.Is(err, ErrCatchupDenied) {
			t.Fatalf("reuse %d: %v", tier, err)
		}
		if err := st.DeleteSession(ctx, sid); err != nil {
			t.Fatal(err)
		}
		if n := catchupScalar(t, st, "SELECT count(*) FROM catchup_results"); n != 0 {
			t.Fatalf("orphan %d", n)
		}
	}
}
