package activity

import (
	"errors"
	"testing"
)

func TestStoryTargetlessRevokeRejectsLateCommitWithoutMutation(t *testing.T) {
	r := NewReducer()
	stage := storyEv("s1", "r1", "op1", "", 1, ActionStage, ResultStaging)
	stage.TurnID, stage.CandidateID = 0, ""
	mustApply(t, r, stage)
	revoke := storyEv("s1", "r1", "op1", "", 2, ActionRevoke, ResultRevoked)
	revoke.TurnID, revoke.CandidateID = 0, ""
	mustApply(t, r, revoke)

	late := storyEv("s1", "r1", "op1", "", 3, ActionCommit, ResultCommitted)
	late.TurnID, late.CandidateID = 77, "cLate"
	mustErr(t, r, late, ErrInvalidTransition)

	view := runView(t, r.Snapshot(), "r1")
	if len(view.Stories) != 1 {
		t.Fatalf("stories = %+v", view.Stories)
	}
	story := view.Stories[0]
	if story.State != StoryRevoked || story.TurnID != 0 || story.CandidateID != "" {
		t.Fatalf("rejected late commit polluted story target: %+v", story)
	}
}

func TestApplyStoryInvalidActionDoesNotBindTarget(t *testing.T) {
	r := NewReducer()
	rec := &storyRecord{SessionID: "s1", OperationID: "op1", RunID: "r1", State: StoryStaging}
	r.stories[opKey{"s1", "op1"}] = rec
	ev := storyEv("s1", "r1", "op1", "", 1, ActionStart, ResultRunning)
	ev.TurnID, ev.CandidateID = 77, "cLate"
	if err := r.applyStory(ev); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("unexpected action err = %v, want ErrInvalidTransition", err)
	}
	if rec.TurnID != 0 || rec.CandidateID != "" || rec.State != StoryStaging {
		t.Fatalf("invalid action mutated staged record: %+v", rec)
	}
}
