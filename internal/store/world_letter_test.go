package store

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/world"
)

func worldLetterDeliveries(events []world.Event) []world.Effect {
	var out []world.Effect
	for _, ev := range events {
		for _, ef := range ev.Effects {
			if ef.Kind == "letter.delivered" {
				out = append(out, ef)
			}
		}
	}
	return out
}

func assertWorldLetterSettledOnce(t *testing.T, events []world.Event) {
	t.Helper()
	delivered := worldLetterDeliveries(events)
	if len(delivered) != 1 {
		t.Fatalf("expected exactly one delivery, got %+v", delivered)
	}
	if delivered[0].Subject != "mail" || delivered[0].Minute != 2880 {
		t.Fatalf("delivery must record due minute 2880: %+v", delivered[0])
	}
	var settlement world.Event
	count := 0
	for _, ev := range events {
		if len(worldLetterDeliveries([]world.Event{ev})) == 0 {
			continue
		}
		settlement = ev
		count++
	}
	if count != 1 || settlement.Command.Rule != world.AdvanceClock || settlement.Minute != 4320 {
		t.Fatalf("settlement event must be one clock advance at 4320: count=%d ev=%+v", count, settlement)
	}
	if len(settlement.Effects) != 1 || settlement.Effects[0].Minute != 2880 {
		t.Fatalf("settling advance effects wrong: %+v", settlement.Effects)
	}
}

// worldLetterBranch builds three independent turns: leave the letter on turn
// one, advance to 1440 on turn two, then branch on turn three into A (recall)
// and B (stay and settle across the 2880 due point). Both branches reach 4320.
func worldLetterBranch(t *testing.T, db *Store, sid string) (WorldView, WorldView, []world.Event) {
	t.Helper()
	ctx := context.Background()
	v := worldFixture(t, db, sid)
	v = worldApply(t, db, v, world.LeaveLetter, "mail", 0)
	if v.Minute != 0 || v.Jobs["mail"].Status != "pending" || v.Jobs["mail"].DueAt != 2880 {
		t.Fatalf("letter must be pending due 2880 at minute 0: %+v", v)
	}
	if _, err := db.AppendTurn(ctx, sid, "assistant", "留信后的第一轮", "{}"); err != nil {
		t.Fatalf("append second turn: %v", err)
	}
	v = worldApply(t, db, worldRead(t, db, sid), world.AdvanceClock, "", 1440)
	if v.Minute != 1440 || v.Jobs["mail"].Status != "pending" {
		t.Fatalf("letter must stay pending at 1440: %+v", v)
	}
	branchTurn, err := db.AppendTurn(ctx, sid, "assistant", "分叉候选 A：取回", "{}")
	if err != nil {
		t.Fatalf("append third turn: %v", err)
	}
	a := worldApply(t, db, worldRead(t, db, sid), world.RecallLetter, "mail", 0)
	if a.Minute != 1440 || a.Jobs["mail"].Status != "cancelled" {
		t.Fatalf("A recall must cancel at 1440: %+v", a)
	}
	if _, err := db.AppendTurnSwipe(ctx, sid, "分叉候选 B：留店投递", nil); err != nil {
		t.Fatalf("append branch swipe B: %v", err)
	}
	b := worldRead(t, db, sid)
	if b.TurnID != branchTurn.ID || b.Minute != 1440 || b.Jobs["mail"].Status != "pending" || b.Head == a.Head {
		t.Fatalf("B must branch from the pending candidate at 1440: %+v (A=%+v)", b, a)
	}
	b = worldApply(t, db, b, world.AdvanceClock, "", 2880)
	if b.Minute != 4320 || b.Jobs["mail"].Status != "settled" {
		t.Fatalf("B settle across due point wrong: %+v", b)
	}
	if _, err := db.SwitchTurnSwipe(ctx, branchTurn.ID, 0); err != nil {
		t.Fatalf("switch to branch A: %v", err)
	}
	a = worldRead(t, db, sid)
	if a.Minute != 1440 || a.Jobs["mail"].Status != "cancelled" || a.Head == b.Head {
		t.Fatalf("A must restore its recalled head: %+v", a)
	}
	a = worldApply(t, db, a, world.AdvanceClock, "", 2880)
	if a.Minute != 4320 || a.Jobs["mail"].Status != "cancelled" {
		t.Fatalf("A advance after recall wrong: %+v", a)
	}
	return a, b, worldTurnEvents(t, db, sid)
}

func worldLetterTrajectory(a, b WorldView, events []world.Event) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "A=%d/%s/%d B=%d/%s/%d", a.Minute, a.Jobs["mail"].Status, a.Jobs["mail"].DueAt, b.Minute, b.Jobs["mail"].Status, b.Jobs["mail"].DueAt)
	for _, ev := range events {
		fmt.Fprintf(&sb, "|%s:%s:%d@%d", ev.Command.Rule, ev.Command.Subject, ev.Command.Amount, ev.Minute)
		for _, ef := range ev.Effects {
			fmt.Fprintf(&sb, "+%s:%s@%d", ef.Kind, ef.Subject, ef.Minute)
		}
	}
	return sb.String()
}

func TestWorldLetterBranchSettlementAcrossTurnsAndReopen(t *testing.T) {
	ctx := context.Background()
	var baseline string
	for run := 0; run < 3; run++ {
		run := run
		t.Run(fmt.Sprintf("independent-%d", run+1), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "letter.db")
			db := openWorldJournalStore(t, path)
			sid := fmt.Sprintf("world_letter_run_%d", run)
			a, b, events := worldLetterBranch(t, db, sid)
			recalls := 0
			for _, ev := range events {
				if ev.Command.Rule == world.RecallLetter {
					recalls++
					if ev.Command.Subject != "mail" || ev.Minute != 1440 {
						t.Fatalf("recall must occur at 1440 on mail: %+v", ev)
					}
				}
			}
			if recalls != 1 {
				t.Fatalf("expected one letter.returned event, got %d", recalls)
			}
			assertWorldLetterSettledOnce(t, events)
			traj := worldLetterTrajectory(a, b, events)
			if run == 0 {
				baseline = traj
			} else if traj != baseline {
				t.Fatalf("run %d diverged from baseline:\n%s\n%s", run+1, traj, baseline)
			}
			beforeCloseLen := len(events)
			if _, err := db.SwitchTurnSwipe(ctx, b.TurnID, 1); err != nil {
				t.Fatalf("select B before close: %v", err)
			}
			beforeHead := worldRead(t, db, sid).Head
			if err := db.Close(); err != nil {
				t.Fatalf("close store: %v", err)
			}
			reopened, err := Open(path)
			if err != nil {
				t.Fatalf("reopen store: %v", err)
			}
			defer reopened.Close()
			now := worldRead(t, reopened, sid)
			if now.Head != beforeHead || now.Minute != 4320 || now.Jobs["mail"].Status != "settled" {
				t.Fatalf("reopened B view wrong: %+v", now)
			}
			reopenedEvents := worldTurnEvents(t, reopened, sid)
			if len(reopenedEvents) != beforeCloseLen {
				t.Fatalf("reopen changed event count: %d -> %d", beforeCloseLen, len(reopenedEvents))
			}
			assertWorldLetterSettledOnce(t, reopenedEvents)
			if again := worldRead(t, reopened, sid); again.Head != now.Head || len(worldTurnEvents(t, reopened, sid)) != beforeCloseLen {
				t.Fatalf("reading after reopen settled again: %+v", again)
			}
			later := worldApply(t, reopened, now, world.AdvanceClock, "", 60)
			if later.Minute != 4380 || later.Jobs["mail"].Status != "settled" {
				t.Fatalf("further advance wrong: %+v", later)
			}
			laterEvents := worldTurnEvents(t, reopened, sid)
			if len(laterEvents) != beforeCloseLen+1 {
				t.Fatalf("further advance event count=%d want=%d", len(laterEvents), beforeCloseLen+1)
			}
			assertWorldLetterSettledOnce(t, laterEvents)
			if _, err := reopened.SwitchTurnSwipe(ctx, b.TurnID, 0); err != nil {
				t.Fatalf("switch reopened to A: %v", err)
			}
			backA := worldRead(t, reopened, sid)
			if backA.Minute != 4320 || backA.Jobs["mail"].Status != "cancelled" {
				t.Fatalf("A after reopen wrong: %+v", backA)
			}
		})
	}
}

func TestWorldLetterEphemeralPromotionSettlesOnce(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "letter_promote.db")
	db := openWorldJournalStore(t, path)
	tmp := "tmp_world_letter_promote"
	v := worldFixture(t, db, tmp)
	_ = worldApply(t, db, v, world.LeaveLetter, "mail", 0)
	if _, err := db.AppendTurn(ctx, tmp, "assistant", "第一轮推进", "{}"); err != nil {
		t.Fatalf("append second turn: %v", err)
	}
	_ = worldApply(t, db, worldRead(t, db, tmp), world.AdvanceClock, "", 1440)
	branchTurn, err := db.AppendTurn(ctx, tmp, "assistant", "分叉 A", "{}")
	if err != nil {
		t.Fatalf("append third turn: %v", err)
	}
	_ = worldApply(t, db, worldRead(t, db, tmp), world.RecallLetter, "mail", 0)
	if _, err := db.AppendTurnSwipe(ctx, tmp, "分叉 B", nil); err != nil {
		t.Fatalf("append branch B: %v", err)
	}
	beforePromote := worldRead(t, db, tmp)
	if beforePromote.TurnID != branchTurn.ID || beforePromote.Minute != 1440 || beforePromote.Jobs["mail"].Status != "pending" {
		t.Fatalf("B before promotion wrong: %+v", beforePromote)
	}
	if _, _, err := db.PromoteSession(ctx, tmp, "perm_world_letter", ""); err != nil {
		t.Fatalf("promote session: %v", err)
	}
	promoted := worldRead(t, db, "perm_world_letter")
	if promoted.TurnID == branchTurn.ID || promoted.Head == beforePromote.Head || promoted.Minute != 1440 || promoted.Jobs["mail"].Status != "pending" {
		t.Fatalf("promoted B view wrong: %+v (tmp=%+v)", promoted, beforePromote)
	}
	if _, err := db.SwitchTurnSwipe(ctx, promoted.TurnID, 0); err != nil {
		t.Fatalf("switch promoted to A: %v", err)
	}
	if a := worldRead(t, db, "perm_world_letter"); a.Minute != 1440 || a.Jobs["mail"].Status != "cancelled" {
		t.Fatalf("promoted A recall lost: %+v", a)
	}
	if _, err := db.SwitchTurnSwipe(ctx, promoted.TurnID, 1); err != nil {
		t.Fatalf("switch promoted back to B: %v", err)
	}
	promoted = worldApply(t, db, worldRead(t, db, "perm_world_letter"), world.AdvanceClock, "", 2880)
	if promoted.Minute != 4320 || promoted.Jobs["mail"].Status != "settled" {
		t.Fatalf("promoted B settlement wrong: %+v", promoted)
	}
	assertWorldLetterSettledOnce(t, worldTurnEvents(t, db, "perm_world_letter"))
	if _, err := db.SwitchTurnSwipe(ctx, promoted.TurnID, 0); err != nil {
		t.Fatalf("switch promoted to A after B: %v", err)
	}
	a := worldApply(t, db, worldRead(t, db, "perm_world_letter"), world.AdvanceClock, "", 2880)
	if a.Minute != 4320 || a.Jobs["mail"].Status != "cancelled" {
		t.Fatalf("promoted A advance after recall wrong: %+v", a)
	}
	if _, err := db.SwitchTurnSwipe(ctx, promoted.TurnID, 1); err != nil {
		t.Fatalf("switch promoted back to B after A advance: %v", err)
	}
	assertWorldLetterSettledOnce(t, worldTurnEvents(t, db, "perm_world_letter"))
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer reopened.Close()
	persisted := worldRead(t, reopened, "perm_world_letter")
	if persisted.Head != promoted.Head || persisted.Minute != 4320 || persisted.Jobs["mail"].Status != "settled" {
		t.Fatalf("reopened promoted B wrong: %+v", persisted)
	}
	events := worldTurnEvents(t, reopened, "perm_world_letter")
	assertWorldLetterSettledOnce(t, events)
	if again := worldRead(t, reopened, "perm_world_letter"); again.Head != persisted.Head || len(worldTurnEvents(t, reopened, "perm_world_letter")) != len(events) {
		t.Fatalf("promoted reopen settled again: %+v", again)
	}
}

func assertWorldHeadStable(t *testing.T, db *Store, sid string, want WorldView, wantEvents int) {
	t.Helper()
	now := worldRead(t, db, sid)
	if now.Head != want.Head || now.Version != want.Version || now.Minute != want.Minute || now.CandidateID != want.CandidateID || now.SelectionEpoch != want.SelectionEpoch || now.Jobs["mail"].Status != "settled" {
		t.Fatalf("variable rollback moved world head: got %+v want %+v", now, want)
	}
	if events := worldTurnEvents(t, db, sid); len(events) != wantEvents {
		t.Fatalf("variable rollback changed world event count: %d want %d", len(events), wantEvents)
	}
}

func assertVariableRollbackCycle(t *testing.T, db *Store, sid string) {
	t.Helper()
	ctx := context.Background()
	before := worldRead(t, db, sid)
	if before.Minute != 4320 || before.Jobs["mail"].Status != "settled" {
		t.Fatalf("rollback fixture not settled: %+v", before)
	}
	wantEvents := len(worldTurnEvents(t, db, sid))
	ev, err := db.RecordVariableEvent(ctx, VariableEvent{SessionID: sid, Source: "agent_tool", Reason: "letter gold", BeforeJSON: "{}", AfterJSON: `{"gold":3}`})
	if err != nil || ev == nil {
		t.Fatalf("record variable event: ev=%+v err=%v", ev, err)
	}
	if err := db.UpdateSessionVars(ctx, sid, `{"gold":3}`); err != nil {
		t.Fatalf("update vars: %v", err)
	}
	undo, vars, err := db.RollbackVariableEvent(ctx, sid, ev.ID, false)
	if err != nil || undo == nil || undo.Source != "ledger_rollback" || vars != "{}" {
		t.Fatalf("first rollback wrong: undo=%+v vars=%s err=%v", undo, vars, err)
	}
	assertWorldHeadStable(t, db, sid, before, wantEvents)
	redo, vars2, err := db.RollbackVariableEvent(ctx, sid, undo.ID, false)
	if err != nil || redo == nil || redo.Source != "ledger_rollback" || !strings.Contains(vars2, `"gold":3`) {
		t.Fatalf("rollback of rollback wrong: redo=%+v vars=%s err=%v", redo, vars2, err)
	}
	assertWorldHeadStable(t, db, sid, before, wantEvents)
	events, err := db.ListVariableEvents(ctx, sid, 20)
	if err != nil || len(events) != 3 || events[0].Source != "ledger_rollback" || events[1].Source != "ledger_rollback" || events[2].Source != "agent_tool" {
		t.Fatalf("variable ledger audit wrong: %+v err=%v", events, err)
	}
	sess, err := db.GetSession(ctx, sid)
	if err != nil || sess.VarsJSON != `{"gold":3}` {
		t.Fatalf("final vars wrong: sess=%+v err=%v", sess, err)
	}
}

func TestVariableRollbackOfRollbackDoesNotOverrideWorldHead(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"formal", "promoted"} {
		t.Run(mode, func(t *testing.T) {
			db := openWorldJournalStore(t, filepath.Join(t.TempDir(), "letter_vars.db"))
			sid := "world_letter_vars_formal"
			if mode == "promoted" {
				sid = "tmp_world_letter_vars"
			}
			_, b, _ := worldLetterBranch(t, db, sid)
			if _, err := db.SwitchTurnSwipe(ctx, b.TurnID, 1); err != nil {
				t.Fatalf("select branch B: %v", err)
			}
			if mode == "promoted" {
				if _, _, err := db.PromoteSession(ctx, sid, "perm_world_letter_vars", ""); err != nil {
					t.Fatalf("promote: %v", err)
				}
				sid = "perm_world_letter_vars"
			}
			assertVariableRollbackCycle(t, db, sid)
		})
	}
}
