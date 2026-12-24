package store

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Exit without Close, after the synthetic external receiver accepts the action
// but before a receipt or stream acknowledgement can reach the caller.
func TestCrashAfterExternalDispatch(t *testing.T) {
	ctx := context.Background()
	const sid = "s_crash"
	const child = "PT_TEST_CRASH_AT_DISPATCH"
	args := map[string]any{"item": "synthetic"}
	if os.Getenv(child) == "1" {
		db, err := Open("fixture.db")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.CreateSession(ctx, sid, "card_test", "fixture", "", "{}"); err != nil {
			t.Fatal(err)
		}
		extAppendTurn(t, ctx, db, sid, "user")
		first := extStageRun(t, ctx, db, sid)
		if _, err = db.CommitTurnTransaction(ctx, first, TurnCommitPayload{Content: "saved", StateJSON: "{}", VarsJSON: "{}"}); err != nil {
			t.Fatal(err)
		}
		extAppendTurn(t, ctx, db, sid, "user")
		next := extStageRun(t, ctx, db, sid)
		if _, err = db.BeginExternalEffect(ctx, sid, next.RunID, "call_1", "fixture_tool", args); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile("receiver", []byte("accepted"), 0600); err != nil {
			t.Fatal(err)
		}
		os.Exit(71)
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashAfterExternalDispatch$")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), child+"=1")
	var exit *exec.ExitError
	if out, err := cmd.CombinedOutput(); !errors.As(err, &exit) || exit.ExitCode() != 71 {
		t.Fatalf("child: %v %s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "receiver")); err != nil || string(b) != "accepted" {
		t.Fatal("missing dispatch witness")
	}
	for restart := range 2 {
		db, err := Open(filepath.Join(dir, "fixture.db"))
		if err != nil {
			t.Fatal(err)
		}
		views, err := db.ListRunActivity(ctx, sid)
		if err != nil || len(views) != 2 || views[0].Story != "revoked" || views[0].ExternalUnknown != 1 || views[0].ExternalPending != 0 || views[1].Story != "committed" {
			t.Fatalf("restart %d: %+v %v", restart, views, err)
		}
		turns, err := db.ListTurns(ctx, sid)
		if err != nil || len(turns) != 3 || turns[1].Content != "saved" {
			t.Fatalf("story changed after restart %d: %v", restart, err)
		}
		if restart == 1 {
			tx := extStageRun(t, ctx, db, sid)
			if _, err := db.BeginExternalEffect(ctx, sid, tx.RunID, "changed_id", "fixture_tool", args); !errors.Is(err, ErrExternalEffectReplay) {
				t.Fatalf("replayed: %v", err)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
