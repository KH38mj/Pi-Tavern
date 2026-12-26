package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestPiParallelUpdateVarsCommitsIndependentFields(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "pi_parallel.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3", "spec_version": "3.0",
		"data": map[string]any{"name": "并行工具卡", "description": "测试用角色", "first_mes": "你好"},
	})
	if err := os.WriteFile(filepath.Join(tmp, "parallelcard.json"), cardBytes, 0644); err != nil {
		t.Fatalf("write card: %v", err)
	}
	summaries, _, err := card.ScanDirectory(ctx, tmp, 2)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}
	if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}
	if _, err := st.SaveSettings(ctx, store.AppSettings{
		RuntimeMode: "pi_rpc", ProviderType: "openai", BaseURL: "http://127.0.0.1:1/v1",
		APIKey: "fixture-only", DefaultModel: "mock-pi", UserName: "玩家", Temperature: 0.7,
	}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	sess, err := st.CreateSession(ctx, "s_pi_parallel_vars", summaries[0].ID, "并行工具", "你好", `{"seed":0}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "同时更新两个字段", ""); err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}

	const workers = 8
	fake := pirpc.NewFakeRuntime()
	fake.RunTurnFn = func(turnCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
		if req.Handlers.OnUpdateVarsCall == nil {
			return pirpc.TurnResult{}, fmt.Errorf("missing OnUpdateVarsCall handler")
		}
		start := make(chan struct{})
		errCh := make(chan error, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				_, err := req.Handlers.OnUpdateVarsCall(fmt.Sprintf("call_vars_%d", i), map[string]any{fmt.Sprintf("field_%d", i): i + 1})
				if err != nil {
					errCh <- err
				}
			}(i)
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			return pirpc.TurnResult{}, err
		}
		return pirpc.TurnResult{FinalText: "并行字段已提交", ActiveModel: "mock-pi"}, nil
	}
	eng := newLoopbackTestEngine(st)
	eng.SetRuntime(fake)
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	got, err := st.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	var vars map[string]any
	if err := json.Unmarshal([]byte(got.VarsJSON), &vars); err != nil {
		t.Fatalf("vars JSON: %v (%s)", err, got.VarsJSON)
	}
	for i := 0; i < workers; i++ {
		key := fmt.Sprintf("field_%d", i)
		if vars[key] == nil {
			t.Fatalf("parallel update_vars lost %s: %s", key, got.VarsJSON)
		}
	}
}
