package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

type rollupGapEnv struct {
	t         *testing.T
	st        *store.Store
	sessID    string
	turns     []store.Turn
	hotWin    int
	chunk     int
	mu        sync.Mutex
	prompts   []string
	onArchive func(env *rollupGapEnv, call int)
}

func (e *rollupGapEnv) promptCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.prompts)
}

func (e *rollupGapEnv) lastPrompt() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.prompts) == 0 {
		return ""
	}
	return e.prompts[len(e.prompts)-1]
}

func newRollupGapEnv(t *testing.T, turnCount, hotWin, chunk int) *rollupGapEnv {
	t.Helper()
	ctx := context.Background()
	env := &rollupGapEnv{t: t, hotWin: hotWin, chunk: chunk}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		env.mu.Lock()
		env.prompts = append(env.prompts, string(raw))
		call := len(env.prompts)
		env.mu.Unlock()
		if env.onArchive != nil {
			env.onArchive(env, call)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		payload, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"delta": map[string]any{
			"content": `<chapter_card><title>缺口归档</title><summary>补齐的缺口摘要。</summary><state>夜色。</state><hooks>暂无</hooks></chapter_card>`,
		}}}})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(srv.Close)

	st, err := store.Open(filepath.Join(t.TempDir(), "rollup_gap.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg, _ := st.GetSettings(ctx, true)
	cfg.ProviderType = "openai"
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-test"
	cfg.DefaultModel = "test-model"
	cfg.MagicContextEnabled = true
	cfg.HotWindowTurns = hotWin
	cfg.RollupChunkTurns = chunk
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	sess, err := st.CreateSession(ctx, "sess_rollup_gap", store.ScratchCardID, "缺口归档测试", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 1; i <= turnCount; i++ {
		role := "user"
		if i%2 == 0 {
			role = "assistant"
		}
		if _, err := st.AppendTurn(ctx, sess.ID, role, chapterEngineFloorText(i), ""); err != nil {
			t.Fatalf("AppendTurn %d: %v", i, err)
		}
	}
	turns, err := st.ListTurns(ctx, sess.ID)
	if err != nil || len(turns) != turnCount {
		t.Fatalf("ListTurns len=%d err=%v", len(turns), err)
	}
	env.st = st
	env.sessID = sess.ID
	env.turns = turns
	return env
}

func (e *rollupGapEnv) appendChapter(idx, startFloor, endFloor int, pinned bool, summary string) store.SessionChapter {
	e.t.Helper()
	ch := chapterEngineMakeChapter(idx, startFloor, endFloor, e.turns, pinned, summary)
	ch.SessionID = e.sessID
	out, err := e.st.AppendSessionChapter(context.Background(), ch)
	if err != nil {
		e.t.Fatalf("AppendSessionChapter %d: %v", idx, err)
	}
	return *out
}

func (e *rollupGapEnv) chapters() []store.SessionChapter {
	e.t.Helper()
	chs, err := e.st.ListSessionChapters(context.Background(), e.sessID)
	if err != nil {
		e.t.Fatalf("ListSessionChapters: %v", err)
	}
	return chs
}

func (e *rollupGapEnv) floorRanges() []string {
	chs := e.chapters()
	out := make([]string, 0, len(chs))
	for _, c := range chs {
		out = append(out, fmt.Sprintf("%d-%d", c.StartFloor, c.EndFloor))
	}
	return out
}

func TestRollupSessionChapterFillsEarliestGapWithoutOverlappingNextChapter(t *testing.T) {
	ctx := context.Background()
	env := newRollupGapEnv(t, 12, 6, 6)
	env.appendChapter(1, 1, 4, true, "前四楼摘要")
	env.appendChapter(2, 9, 12, true, "后段已有章节摘要")

	ch, err := newLoopbackTestEngine(env.st).RollupSessionChapter(ctx, env.sessID, true)
	if err != nil || ch == nil {
		t.Fatalf("RollupSessionChapter: ch=%+v err=%v", ch, err)
	}
	if env.promptCount() != 1 {
		t.Fatalf("expected exactly one archive request, got %d", env.promptCount())
	}
	prompt := env.lastPrompt()
	if !strings.Contains(prompt, `第 #5 ~ #8 楼`) {
		t.Fatalf("archive request must target earliest gap floors 5-8, got: %s", prompt)
	}
	for _, wantFloor := range []int{5, 6, 7, 8} {
		if !strings.Contains(prompt, chapterEngineFloorText(wantFloor)) {
			t.Fatalf("archive request missing gap floor %d content: %s", wantFloor, prompt)
		}
	}
	for _, omitFloor := range []int{1, 4, 9, 12} {
		if strings.Contains(prompt, chapterEngineFloorText(omitFloor)) {
			t.Fatalf("archive request must not include floor %d outside gap: %s", omitFloor, prompt)
		}
	}
	if ch.StartFloor != 5 || ch.EndFloor != 8 || ch.StartTurnID != env.turns[4].ID || ch.EndTurnID != env.turns[7].ID {
		t.Fatalf("committed gap chapter has wrong source range: %+v", ch)
	}
	if got := strings.Join(env.floorRanges(), ","); got != "1-4,5-8,9-12" || ch.ChapterIndex != 2 {
		t.Fatalf("expected existing chapters preserved plus inserted gap chapter, got %s", got)
	}
}

func TestRollupSessionChapterGapFillSkipsDisabledChapter(t *testing.T) {
	ctx := context.Background()
	env := newRollupGapEnv(t, 18, 6, 4)
	env.appendChapter(1, 1, 4, true, "前四楼摘要")
	env.appendChapter(2, 5, 8, false, "停用章摘要")
	env.appendChapter(3, 13, 18, true, "后段摘要")

	out, err := newLoopbackTestEngine(env.st).RollupSessionChapter(ctx, env.sessID, true)
	if err != nil || out == nil {
		t.Fatalf("RollupSessionChapter: ch=%+v err=%v", out, err)
	}
	prompt := env.lastPrompt()
	if !strings.Contains(prompt, `第 #9 ~ #12 楼`) {
		t.Fatalf("archive request must fill uncovered gap 9-12, got: %s", prompt)
	}
	for _, omitFloor := range []int{5, 8, 13, 18} {
		if strings.Contains(prompt, chapterEngineFloorText(omitFloor)) {
			t.Fatalf("disabled or existing chapter floor %d must not be archived again: %s", omitFloor, prompt)
		}
	}
	for _, ch := range env.chapters() {
		if ch.StartFloor == 5 && ch.EndFloor == 8 {
			if ch.Pinned || ch.Summary != "停用章摘要" {
				t.Fatalf("disabled chapter must not be overwritten: %+v", ch)
			}
		}
	}
	if out.StartFloor != 9 || out.EndFloor != 12 {
		t.Fatalf("expected new chapter 9-12, got %+v", out)
	}
}

func TestRollupSessionChapterAutoRequiresHotPlusChunkBeforeFillingGap(t *testing.T) {
	ctx := context.Background()

	t.Run("below threshold does not call archiver", func(t *testing.T) {
		env := newRollupGapEnv(t, 12, 6, 4)
		env.appendChapter(1, 1, 4, true, "前四楼摘要")
		env.appendChapter(2, 9, 12, true, "后段摘要")
		ch, err := newLoopbackTestEngine(env.st).RollupSessionChapter(ctx, env.sessID, false)
		if err != nil || ch != nil {
			t.Fatalf("expected no auto rollup below hot+chunk threshold, got ch=%+v err=%v", ch, err)
		}
		if env.promptCount() != 0 {
			t.Fatalf("below threshold must not call archiver, got %d requests", env.promptCount())
		}
	})

	t.Run("at threshold fills gap before tail in single call", func(t *testing.T) {
		env := newRollupGapEnv(t, 18, 6, 4)
		env.appendChapter(1, 1, 4, true, "前四楼摘要")
		env.appendChapter(2, 9, 12, true, "中段摘要")
		ch, err := newLoopbackTestEngine(env.st).RollupSessionChapter(ctx, env.sessID, false)
		if err != nil || ch == nil {
			t.Fatalf("expected auto gap rollup at threshold, ch=%+v err=%v", ch, err)
		}
		if env.promptCount() != 1 {
			t.Fatalf("auto gap fill must use a single archive call, got %d", env.promptCount())
		}
		prompt := env.lastPrompt()
		if !strings.Contains(prompt, `第 #5 ~ #8 楼`) {
			t.Fatalf("auto rollup must fill earliest gap 5-8, got: %s", prompt)
		}
		for _, omitFloor := range []int{1, 9, 13, 18} {
			if strings.Contains(prompt, chapterEngineFloorText(omitFloor)) {
				t.Fatalf("auto gap fill must not archive outside gap, floor %d found: %s", omitFloor, prompt)
			}
		}
		if ch.StartFloor != 5 || ch.EndFloor != 8 {
			t.Fatalf("expected auto gap chapter 5-8, got %+v", ch)
		}
	})
}

func TestRollupSessionChapterGapFillRejectsLateChapterChange(t *testing.T) {
	ctx := context.Background()
	env := newRollupGapEnv(t, 12, 6, 4)
	env.appendChapter(1, 1, 4, true, "前四楼摘要")
	env.appendChapter(2, 9, 12, true, "后段摘要")
	env.onArchive = func(e *rollupGapEnv, call int) {
		if call != 1 {
			return
		}
		e.appendChapter(3, 9, 10, true, "迟到插入章节")
	}
	ch, err := newLoopbackTestEngine(env.st).RollupSessionChapter(ctx, env.sessID, true)
	if !errors.Is(err, store.ErrChapterRollupConflict) || ch != nil {
		t.Fatalf("expected ErrChapterRollupConflict and nil chapter, got ch=%+v err=%v", ch, err)
	}
	for _, c := range env.chapters() {
		if c.StartFloor == 5 && c.EndFloor == 8 {
			t.Fatalf("conflicting gap rollup must not persist partial chapter: %+v", c)
		}
	}
}

func TestRollupSessionChapterRejectsOverlappingOrMisalignedChapters(t *testing.T) {
	ctx := context.Background()

	t.Run("overlapping existing chapters fail closed", func(t *testing.T) {
		env := newRollupGapEnv(t, 12, 6, 4)
		env.appendChapter(1, 1, 6, true, "覆盖一到六楼")
		env.appendChapter(2, 5, 10, true, "与第一章重叠")
		ch, err := newLoopbackTestEngine(env.st).RollupSessionChapter(ctx, env.sessID, true)
		if err == nil || ch != nil {
			t.Fatalf("expected overlap rejection, got ch=%+v err=%v", ch, err)
		}
		if env.promptCount() != 0 {
			t.Fatalf("overlapping chapters must fail before calling archiver, got %d requests", env.promptCount())
		}
	})

	t.Run("misaligned turn ids fail closed", func(t *testing.T) {
		env := newRollupGapEnv(t, 12, 6, 4)
		bad := chapterEngineMakeChapter(1, 1, 4, env.turns, true, "错位章节")
		bad.StartTurnID = env.turns[1].ID
		bad.SessionID = env.sessID
		if _, err := env.st.AppendSessionChapter(ctx, bad); err != nil {
			t.Fatalf("AppendSessionChapter: %v", err)
		}
		ch, err := newLoopbackTestEngine(env.st).RollupSessionChapter(ctx, env.sessID, true)
		if err == nil || ch != nil {
			t.Fatalf("expected misalignment rejection, got ch=%+v err=%v", ch, err)
		}
		if env.promptCount() != 0 {
			t.Fatalf("misaligned chapters must fail before calling archiver, got %d requests", env.promptCount())
		}
	})

	t.Run("chapter beyond current turns fails closed", func(t *testing.T) {
		env := newRollupGapEnv(t, 12, 6, 4)
		ghost := store.SessionChapter{
			SessionID: env.sessID, ChapterIndex: 1, StartFloor: 1, EndFloor: 20,
			StartTurnID: env.turns[0].ID, EndTurnID: 999999, Title: "越界章节", Summary: "越界", Pinned: true,
		}
		if _, err := env.st.AppendSessionChapter(ctx, ghost); err != nil {
			t.Fatalf("AppendSessionChapter: %v", err)
		}
		ch, err := newLoopbackTestEngine(env.st).RollupSessionChapter(ctx, env.sessID, true)
		if err == nil || ch != nil {
			t.Fatalf("expected out-of-range rejection, got ch=%+v err=%v", ch, err)
		}
		if env.promptCount() != 0 {
			t.Fatalf("out-of-range chapter must fail before calling archiver, got %d requests", env.promptCount())
		}
	})
}

func TestRollupSessionChapterManualSmallGap(t *testing.T) {
	ctx := context.Background()

	t.Run("one-floor gap counts toward manual threshold and keeps two hot floors", func(t *testing.T) {
		env := newRollupGapEnv(t, 25, 6, 4)
		env.appendChapter(1, 1, 10, true, "一到十楼")
		env.appendChapter(2, 12, 23, true, "十二到二十三楼")
		ch, err := newLoopbackTestEngine(env.st).RollupSessionChapter(ctx, env.sessID, true)
		if err != nil || ch == nil {
			t.Fatalf("manual rollup should fill small gap, ch=%+v err=%v", ch, err)
		}
		prompt := env.lastPrompt()
		if !strings.Contains(prompt, `第 #11 ~ #11 楼`) {
			t.Fatalf("manual rollup must target the single gap floor 11, got: %s", prompt)
		}
		for _, omitFloor := range []int{10, 12, 24, 25} {
			if strings.Contains(prompt, chapterEngineFloorText(omitFloor)) {
				t.Fatalf("manual small gap must not include floor %d: %s", omitFloor, prompt)
			}
		}
		if ch.StartFloor != 11 || ch.EndFloor != 11 || ch.StartTurnID != env.turns[10].ID {
			t.Fatalf("expected gap chapter floor 11, got %+v", ch)
		}
	})

	t.Run("manual rollup still keeps two hot floors", func(t *testing.T) {
		env := newRollupGapEnv(t, 25, 6, 4)
		env.appendChapter(1, 1, 10, true, "一到十楼")
		env.appendChapter(2, 11, 23, true, "十一到二十三楼")
		ch, err := newLoopbackTestEngine(env.st).RollupSessionChapter(ctx, env.sessID, true)
		if err == nil || ch != nil {
			t.Fatalf("manual rollup must refuse when only two unarchived hot floors remain, got ch=%+v err=%v", ch, err)
		}
		if env.promptCount() != 0 {
			t.Fatalf("refused manual rollup must not call archiver, got %d requests", env.promptCount())
		}
	})
}
