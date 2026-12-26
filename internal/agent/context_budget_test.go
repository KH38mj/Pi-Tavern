package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestBudgetOnlyReducesMarkedTail(t *testing.T) {
	tail := optionalTail{required: "world", full: "world flash recall", noFlash: "world recall", post: "\n\npreset"}
	msgs := []chatMsg{{Role: "system", Content: tail.full}, {Role: "system", Content: tail.full, budgetTail: true}, {Role: "tool", Content: "pair"}, {Role: "user", Content: tail.full}}
	got, dyn, ok := tail.shrink(msgs, tail.noFlash)
	if !ok || dyn != "world recall\n\npreset" || len(got) != 4 || got[0].Content != tail.full || got[1].Content != tail.noFlash || got[2].Content != "pair" || got[3].Content != tail.full || msgs[1].Content != tail.full {
		t.Fatal(got, dyn)
	}
	tail.full = tail.noFlash
	if _, dyn, ok = tail.shrink(got, tail.required); !ok || dyn != "world\n\npreset" {
		t.Fatal(dyn)
	}
	if _, _, ok = tail.shrink(append(got, got[1]), ""); ok {
		t.Fatal("ambiguous tail")
	}
	got[1].Content = "rewritten"
	if _, _, ok = tail.shrink(got, ""); ok {
		t.Fatal("script rewrite")
	}
}

func TestBudgetAuthority(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	e := newLoopbackTestEngine(st)
	ctx := context.Background()
	cfg := store.DefaultAppSettings()
	cfg.DefaultModel = "ptmodel"
	cfg.RuntimeMode = "direct"
	cfg, err = st.SaveSettings(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ContextRetry = true
	cfg.ContextWindow = 8192
	cfg, err = st.SaveSettings(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	provider := contextbudget.ErrProvider
	if !e.canReduce(ctx, cfg, provider, false) || e.canReduce(ctx, cfg, provider, true) || e.canReduce(ctx, cfg, errors.New(provider.Error()), false) {
		t.Fatal("retry bounds")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	revoked := withTurnApprovalCheck(ctx, func() error { return errors.New("revoked") })
	for _, c := range []context.Context{cancelled, revoked} {
		if e.canReduce(c, cfg, provider, false) || e.canReduce(c, cfg, contextbudget.ErrLocal, false) {
			t.Fatal("revoked turn")
		}
	}
	changed := cfg
	scopeBudget(&changed, "other", false)
	if changed.ContextRetry || changed.ContextWindow != 0 {
		t.Fatal("scope carried over")
	}
	if _, err = st.SaveSettings(ctx, changed); err != nil {
		t.Fatal(err)
	}
	if e.canReduce(ctx, cfg, provider, false) {
		t.Fatal("used stale permission")
	}
}

func TestBudgetProtocolPreflight(t *testing.T) {
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests.Add(1); w.WriteHeader(400) }))
	defer s.Close()
	e := newLoopbackTestEngine(nil)
	cfg := store.AppSettings{BaseURL: s.URL, ContextWindow: 8192}
	msgs := []chatMsg{{Role: "user", Content: strings.Repeat("楼", 9000)}}
	for _, fn := range []func(context.Context, store.AppSettings, string, []chatMsg, bool, func(string), []map[string]any) ([]toolCall, int, int, error){e.streamOpenAIOnce, e.streamGeminiOnce, e.streamOpenAIResponsesOnce} {
		if _, _, _, err := fn(context.Background(), cfg, "pt", msgs, true, func(string) {}, nil); !errors.Is(err, contextbudget.ErrLocal) {
			t.Fatal(err)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("request escaped")
	}
	if explicitOverflow(400, []byte(`{"error":{"message":"context_length_exceeded"}}`)) || explicitOverflow(429, []byte(`{"error":{"code":"context_length_exceeded"}}`)) || !explicitOverflow(400, []byte(`{"error":{"code":"context_length_exceeded"}}`)) {
		t.Fatal("provider classification")
	}
}

func TestBudgetRankedReduction(t *testing.T) {
	plan := optionalTail{required: "world", full: "flash123", noFlash: "123", prefixes: []string{"1", "12"}}
	for _, want := range []string{"123", "12", "1", "world"} {
		next, _ := plan.next(true)
		if next != want {
			t.Fatalf("got %q, want %q", next, want)
		}
	}
	plan.noFlash = "123"
	if next, _ := plan.next(false); next != "world" {
		t.Fatal("paid retry should use minimum safe tail")
	}
	a := store.AppSettings{DefaultModel: "pt", BaseURL: "https://example.invalid/v1/", ProviderType: "openai"}
	b := a
	b.BaseURL = "https://EXAMPLE.invalid/v1"
	b.ProviderType = "openai-compatible"
	if !store.SameBudgetScope(a, b) {
		t.Fatal("equivalent scope")
	}
	b.ModelsSource = "upstream"
	if store.SameBudgetScope(a, b) {
		t.Fatal("different source")
	}
}

func TestBudgetTailScriptRoundTrip(t *testing.T) {
	before := []chatMsg{{Role: "system", Content: "world", budgetTail: true}, {Role: "system", Content: "post", budgetTail: true}, {Role: "user", Content: "ask"}}
	after := []chatMsg{{Role: "system", Content: "world"}, {Role: "system", Content: "post"}, {Role: "user", Content: "changed"}}
	if !retainBudgetTail(before, after) || !after[0].budgetTail || !after[1].budgetTail || after[2].budgetTail {
		t.Fatal("tail lost")
	}
	after[0].budgetTail = false
	after[1].budgetTail = false
	after[1].Content = "different"
	if retainBudgetTail(before, after) || after[0].budgetTail || after[1].budgetTail {
		t.Fatal("unexpected partial ownership")
	}
}
