package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestPresetOutputProcessorStreamingHoldAndConsole(t *testing.T) {
	script := `({ buffer, final, state = {} }) => {
		console.log("debug");
		let text = (state.tail || "") + buffer;
		let out = "";
		if (!state.started) {
			const nl = text.indexOf("\n");
			if (nl < 0 && !final) return { output: "", hold: "", state };
			if (text.startsWith("finishReason:")) text = nl >= 0 ? text.slice(nl + 1) : "";
			state = { ...state, started: true };
		}
		let hold = "";
		if (!final) {
			const idx = text.lastIndexOf("<");
			if (idx !== -1 && text.indexOf(">", idx) === -1) { hold = text.slice(idx); text = text.slice(0, idx); }
		}
		out = text.replace(/<[^>]*>/g, "");
		return { output: out, hold, state };
	}`
	ctx := context.Background()
	p, err := newPresetOutputProcessor(ctx, script)
	if err != nil {
		t.Fatalf("newPresetOutputProcessor: %v", err)
	}
	var got strings.Builder
	chunks := []string{"finishReason: STOP\n你", "好<ga", "me>世界"}
	for _, c := range chunks {
		got.WriteString(p.Feed(ctx, c, false))
	}
	got.WriteString(p.Feed(ctx, "", true))
	if got.String() != "你好世界" {
		t.Fatalf("unexpected processed stream: %q", got.String())
	}
}

func TestOutputPreprocessingExecutesInEngineAndPersistsAcrossStore(t *testing.T) {
	tmp := t.TempDir()
	cardBytes, _ := json.Marshal(map[string]any{
		"spec": "chara_card_v3",
		"data": map[string]any{"name": "回声", "description": "回声测试角色。", "first_mes": "测试开始。"},
	})
	_ = os.WriteFile(filepath.Join(tmp, "echo.json"), cardBytes, 0644)
	summaries, _, err := card.ScanDirectory(context.Background(), tmp, 1)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("scan card: %v count=%d", err, len(summaries))
	}

	var gotReq string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		gotReq = string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, txt := range []string{"hello ", "world"} {
			payload, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"delta": map[string]any{"content": txt}}}})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(tmp, "script.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	_ = st.UpsertCardSummaries(ctx, summaries)

	presetRaw, _ := json.Marshal(map[string]any{
		"temperature": 0.8,
		"prompts": []map[string]any{
			{"identifier": "chatHistory", "marker": true},
			{"identifier": "style", "role": "system", "content": "测试预设"},
		},
		"extensions": map[string]any{
			"SPreset": map[string]any{
				"FinalRequestProcessing": map[string]any{
					"enabled": true,
					"script":  `({ request }) => { request.messages.push({ role: "system", content: "REQ_INJECTED" }); return request; }`,
				},
				"OutputPreprocessing": map[string]any{
					"enabled": true,
					"script":  `({ buffer, final, state = {} }) => ({ output: buffer.toUpperCase(), hold: "", state })`,
				},
			},
		},
	})
	parsed, err := card.ParsePresetBytes(presetRaw, "输出脚本预设")
	if err != nil {
		t.Fatalf("ParsePresetBytes: %v", err)
	}
	if parsed.Scripts.OutputPreprocessing == "" || parsed.Scripts.FinalRequestProcessing == "" {
		t.Fatalf("preset scripts did not survive parsing: %+v", parsed.Scripts)
	}
	if _, err := st.UpsertParsedPreset(ctx, parsed); err != nil {
		t.Fatalf("UpsertParsedPreset: %v", err)
	}
	loaded, err := st.GetPreset(ctx, parsed.Name)
	if err != nil || loaded == nil || loaded.Scripts.OutputPreprocessing == "" {
		t.Fatalf("saved preset lost script body: %+v err=%v", loaded, err)
	}

	cfg, _ := st.GetSettings(ctx, true)
	cfg.RuntimeMode = "direct"
	cfg.ProviderType = "openai"
	cfg.BaseURL = srv.URL + "/v1"
	cfg.APIKey = "sk-test"
	cfg.DefaultModel = "test-model"
	cfg.ActivePresetName = parsed.Name
	cfg.MagicContextEnabled = false
	_, _ = st.SaveSettings(ctx, cfg)

	sess, err := st.CreateSession(ctx, "sess_script", summaries[0].ID, "脚本测试", "测试开始。", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	_, _ = st.AppendTurn(ctx, sess.ID, "assistant", "测试开始。", "")
	_, _ = st.AppendTurn(ctx, sess.ID, "user", "请回应", "")

	var deltaText strings.Builder
	if err := newLoopbackTestEngine(st).RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "delta" {
			deltaText.WriteString(ev.Delta)
		}
	}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if gotReq == "" {
		t.Fatalf("mock upstream never received request")
	}
	if !strings.Contains(gotReq, "REQ_INJECTED") {
		t.Fatalf("FinalRequestProcessing script did not rewrite upstream request: %s", gotReq)
	}
	if deltaText.String() != "HELLO WORLD" {
		t.Fatalf("expected preset output preprocessing applied to stream, got %q", deltaText.String())
	}
	turns, _ := st.ListTurns(ctx, sess.ID)
	if len(turns) == 0 || !strings.Contains(turns[len(turns)-1].Content, "HELLO WORLD") {
		t.Fatalf("persisted turn did not get processed text: %+v", turns)
	}
}

func TestPresetRequestProcessorRewritesAndFallsBackOnHostError(t *testing.T) {
	msgs := []chatMsg{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "hello"},
	}
	ctx := context.Background()
	proc, err := newPresetRequestProcessor(ctx, `({ request }) => {
		const ctx = window.SillyTavern.getContext();
		request.messages.push({ role: "system", content: "INJECTED:" + ctx.name2 });
		return request;
	}`)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	next, changed, err := proc.Process(ctx, msgs, "m", "user", "char", "sess", nil)
	if err != nil || !changed || len(next) != 3 {
		t.Fatalf("request script did not rewrite: err=%v changed=%v next=%+v", err, changed, next)
	}
	if next[2].Role != "system" || next[2].Content != "INJECTED:char" {
		t.Fatalf("unexpected rewritten message: %+v", next[2])
	}

	bad, err := newPresetRequestProcessor(ctx, `({ request }) => { return SillyTavern.getContext().missing.deep.value; }`)
	if err != nil {
		t.Fatalf("compile bad: %v", err)
	}
	orig := append([]chatMsg(nil), msgs...)
	unchanged, changed, err := bad.Process(ctx, orig, "m", "user", "char", "sess", nil)
	if err == nil {
		t.Fatalf("expected host-dependent script to return an error so caller falls back")
	}
	if changed || len(unchanged) != len(orig) || unchanged[1].Content != "hello" {
		t.Fatalf("fallback must keep original request intact: changed=%v msgs=%+v", changed, unchanged)
	}
}

func TestPresetOutputProcessorTimeoutCancelAndSizeGuard(t *testing.T) {
	ctx := context.Background()

	// Oversized script rejected before compile
	oversized := "({ buffer }) => ({ output: buffer, hold: '' }) // " + strings.Repeat("a", presetScriptMaxBytes)
	if _, err := newPresetOutputProcessor(ctx, oversized); err == nil {
		t.Fatalf("expected oversized output script to be rejected")
	}

	// Infinite loop at compile time terminates promptly
	start := time.Now()
	if _, err := newPresetOutputProcessor(ctx, `(() => { while (true) {} })()`); err == nil {
		t.Fatalf("expected compile-time infinite loop to error")
	} else if time.Since(start) > 2*time.Second {
		t.Fatalf("compile-time infinite loop took too long: %v", time.Since(start))
	}

	// Infinite loop in Feed times out, marks broken=true, and falls back to raw text
	p, err := newPresetOutputProcessor(ctx, `({ buffer }) => { while (true) {} }`)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	start = time.Now()
	out := p.Feed(ctx, "raw-chunk", false)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Feed infinite loop took too long: %v", elapsed)
	}
	if out != "raw-chunk" {
		t.Fatalf("expected raw fallback on Feed timeout, got %q", out)
	}
	if !p.broken {
		t.Fatalf("expected p.broken=true after Feed timeout")
	}
	// Subsequent Feed should immediately bypass broken VM
	start = time.Now()
	if out2 := p.Feed(ctx, "next-chunk", true); out2 != "next-chunk" || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("expected immediate raw fallback when broken, got %q in %v", out2, time.Since(start))
	}

	// Canceled context terminates Feed promptly
	p2, err := newPresetOutputProcessor(ctx, `({ buffer }) => { while (true) {} }`)
	if err != nil {
		t.Fatalf("compile p2: %v", err)
	}
	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	start = time.Now()
	out3 := p2.Feed(cctx, "cancel-chunk", false)
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("canceled Feed took too long: %v", elapsed)
	}
	if out3 != "cancel-chunk" || !p2.broken {
		t.Fatalf("expected raw fallback and broken=true on canceled Feed, got %q broken=%v", out3, p2.broken)
	}
}

func TestPresetRequestProcessorTimeoutCancelAndSizeGuard(t *testing.T) {
	ctx := context.Background()
	msgs := []chatMsg{{Role: "user", Content: "hi"}}

	// Oversized script rejected
	oversized := "({ request }) => request // " + strings.Repeat("b", presetScriptMaxBytes)
	if _, err := newPresetRequestProcessor(ctx, oversized); err == nil {
		t.Fatalf("expected oversized request script to be rejected")
	}

	// Infinite loop during Process terminates promptly
	proc, err := newPresetRequestProcessor(ctx, `({ request }) => { while (true) {} }`)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	start := time.Now()
	_, changed, err := proc.Process(ctx, msgs, "m", "u", "c", "s", nil)
	if err == nil {
		t.Fatalf("expected timeout error from infinite loop")
	}
	if changed {
		t.Fatalf("expected changed=false on timeout")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("request processor infinite loop took too long: %v", elapsed)
	}

	// Context cancellation terminates promptly
	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	start = time.Now()
	_, _, err = proc.Process(cctx, msgs, "m", "u", "c", "s", nil)
	if err == nil {
		t.Fatalf("expected cancellation error")
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("canceled request processor took too long: %v", elapsed)
	}
}
