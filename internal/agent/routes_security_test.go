package agent

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func newAgentRouteTestEnv(t *testing.T) (*store.Store, *Engine, *store.Session) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "agent_routes.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cardPath := filepath.Join(dir, "p1_card.json")
	cardJSON := `{"spec":"chara_card_v2","spec_version":"2.0","data":{"name":"P1 Tester","description":"Synthetic test card","first_mes":"Hello traveler"}}`
	if err := os.WriteFile(cardPath, []byte(cardJSON), 0o600); err != nil {
		t.Fatalf("write synthetic card: %v", err)
	}

	eng := NewEngine(st)
	eng.SetAllowLoopbackUpstream(true)

	ctx := context.Background()
	if err := st.UpsertCardSummaries(ctx, []card.CardSummary{{
		ID:       "p1-card",
		Name:     "P1 Tester",
		FilePath: cardPath,
	}}); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}

	sess, err := st.CreateSession(ctx, "sess-p1", "p1-card", "P1 Route Test Session", "Hello traveler", `{"hp":10}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.AppendTurn(ctx, sess.ID, "user", "hello traveler", ""); err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	return st, eng, sess
}

// TestAuthP1AnonymousLoopbackTwoStepToolContinuation verifies AUTH-P1:
// Direct mode with custom loopback auth_mode='none' executes a 2-step tool continuation
// with 0 Authorization / x-goog-api-key headers on both attempts and commits normally.
func TestAuthP1AnonymousLoopbackTwoStepToolContinuation(t *testing.T) {
	ctx := context.Background()
	st, eng, sess := newAgentRouteTestEnv(t)

	var hits atomic.Int32
	var sawAuthHeader atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("x-goog-api-key") != "" {
			sawAuthHeader.Store(true)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			// Step 1: request a tool call (update_vars)
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"update_vars\",\"arguments\":\"{\\\"ops\\\":[{\\\"op\\\":\\\"set\\\",\\\"path\\\":\\\"hp\\\",\\\"value\\\":20}]}\"}}]},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		// Step 2: final narrative reply
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"You feel restored!\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "direct"
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	state, err := st.GetRoutesState(ctx)
	if err != nil {
		t.Fatalf("GetRoutesState: %v", err)
	}
	rLocal, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Local Anonymous",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srv.URL + "/v1",
		AuthMode:      store.AuthModeNone,
		DefaultModel:  "local-model",
	})
	if err != nil {
		t.Fatalf("CreateRoute: %v", err)
	}
	if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rLocal.RouteID,
		ModelID:       "local-model",
	}); err != nil {
		t.Fatalf("SelectRoute: %v", err)
	}

	var reply strings.Builder
	err = eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "delta" {
			reply.WriteString(ev.Delta)
		}
	})
	if err != nil {
		t.Fatalf("RunTurn AUTH-P1 failed: %v", err)
	}
	if hits.Load() < 2 {
		t.Fatalf("expected 2-step tool continuation (>=2 upstream calls), got %d", hits.Load())
	}
	if sawAuthHeader.Load() {
		t.Fatalf("auth_mode='none' leaked Authorization or x-goog-api-key header")
	}
	if !strings.Contains(reply.String(), "You feel restored!") {
		t.Fatalf("unexpected reply: %q", reply.String())
	}
}

// TestAuthNegativeFailClosedZeroOutbound verifies AUTH-N1, AUTH-N2, AUTH-N3 (mid-turn revocation),
// and AUTH-N4 (direct mode rejects Pi-only protocols).
func TestAuthNegativeFailClosedZeroOutbound(t *testing.T) {
	ctx := context.Background()

	t.Run("AUTH-N1_missing_credential_zero_outbound", func(t *testing.T) {
		st, eng, sess := newAgentRouteTestEnv(t)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.Error(w, "should not be called", http.StatusInternalServerError)
		}))
		defer srv.Close()

		cfg := store.DefaultAppSettings()
		cfg.RuntimeMode = "direct"
		_, _ = st.SaveSettings(ctx, cfg)

		state, _ := st.GetRoutesState(ctx)
		r, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: state.ConfigVersion,
			DisplayName:   "Missing Cred",
			Kind:          "custom",
			API:           "openai-completions",
			BaseURL:       srv.URL + "/v1",
			AuthMode:      store.AuthModeRequired,
			DefaultModel:  "m1",
		})
		if err != nil {
			t.Fatalf("CreateRoute: %v", err)
		}
		_, err = st.SelectRoute(ctx, store.SelectRouteInput{
			ConfigVersion: cfgVer,
			RouteID:       r.RouteID,
			ModelID:       "m1",
		})
		if err != nil {
			t.Fatalf("SelectRoute: %v", err)
		}

		err = eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {})
		if !errors.Is(err, store.ErrCredentialMissing) {
			t.Fatalf("RunTurn(missing cred) = %v, want ErrCredentialMissing", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 outbound requests, got %d", hits.Load())
		}
	})

	t.Run("AUTH-N2_revoked_credential_zero_outbound", func(t *testing.T) {
		st, eng, sess := newAgentRouteTestEnv(t)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.Error(w, "should not be called", http.StatusInternalServerError)
		}))
		defer srv.Close()

		cfg := store.DefaultAppSettings()
		cfg.RuntimeMode = "direct"
		_, _ = st.SaveSettings(ctx, cfg)

		state, _ := st.GetRoutesState(ctx)
		r, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: state.ConfigVersion,
			DisplayName:   "Revoked Cred",
			Kind:          "custom",
			API:           "openai-completions",
			BaseURL:       srv.URL + "/v1",
			AuthMode:      store.AuthModeRequired,
			DefaultModel:  "m1",
			APIKey:        "sk-temp",
		})
		if err != nil {
			t.Fatalf("CreateRoute: %v", err)
		}
		_, err = st.SelectRoute(ctx, store.SelectRouteInput{
			ConfigVersion: cfgVer,
			RouteID:       r.RouteID,
			ModelID:       "m1",
		})
		if err != nil {
			t.Fatalf("SelectRoute: %v", err)
		}
		if _, err := st.RevokeRouteCredential(ctx, r.RouteID, r.Version); err != nil {
			t.Fatalf("RevokeRouteCredential: %v", err)
		}

		err = eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {})
		if !errors.Is(err, store.ErrCredentialRevoked) {
			t.Fatalf("RunTurn(revoked cred) = %v, want ErrCredentialRevoked", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 outbound requests, got %d", hits.Load())
		}
	})

	t.Run("AUTH-N3_mid_turn_revoke_blocks_second_attempt", func(t *testing.T) {
		st, eng, sess := newAgentRouteTestEnv(t)
		var hits atomic.Int32
		var targetRouteID string
		var targetRouteVer int64

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				// Revoke the route credential while step 1 is in flight!
				if _, err := st.RevokeRouteCredential(ctx, targetRouteID, targetRouteVer); err != nil {
					t.Errorf("mid-turn RevokeRouteCredential: %v", err)
				}
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"update_vars\",\"arguments\":\"{\\\"ops\\\":[{\\\"op\\\":\\\"set\\\",\\\"path\\\":\\\"hp\\\",\\\"value\\\":25}]}\"}}]},\"finish_reason\":null}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			// Step 2 must NEVER be reached!
			http.Error(w, "step 2 should have been blocked", http.StatusInternalServerError)
		}))
		defer srv.Close()

		cfg := store.DefaultAppSettings()
		cfg.RuntimeMode = "direct"
		_, _ = st.SaveSettings(ctx, cfg)

		state, _ := st.GetRoutesState(ctx)
		r, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: state.ConfigVersion,
			DisplayName:   "Mid-Turn Revoke",
			Kind:          "custom",
			API:           "openai-completions",
			BaseURL:       srv.URL + "/v1",
			AuthMode:      store.AuthModeRequired,
			DefaultModel:  "m1",
			APIKey:        "sk-step1-valid",
		})
		if err != nil {
			t.Fatalf("CreateRoute: %v", err)
		}
		targetRouteID = r.RouteID
		targetRouteVer = r.Version
		_, err = st.SelectRoute(ctx, store.SelectRouteInput{
			ConfigVersion: cfgVer,
			RouteID:       r.RouteID,
			ModelID:       "m1",
		})
		if err != nil {
			t.Fatalf("SelectRoute: %v", err)
		}

		err = eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {})
		if !errors.Is(err, store.ErrCredentialRevoked) {
			t.Fatalf("RunTurn(mid-turn revoke) = %v, want ErrCredentialRevoked", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("expected exactly 1 outbound request before step 2 fail-closed, got %d", hits.Load())
		}
	})

	t.Run("AUTH-N4_direct_mode_rejects_pi_only_protocol", func(t *testing.T) {
		st, eng, sess := newAgentRouteTestEnv(t)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.Error(w, "should not be called", http.StatusInternalServerError)
		}))
		defer srv.Close()

		cfg := store.DefaultAppSettings()
		cfg.RuntimeMode = "direct"
		_, _ = st.SaveSettings(ctx, cfg)

		state, _ := st.GetRoutesState(ctx)
		r, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: state.ConfigVersion,
			DisplayName:   "Anthropic Pi Only",
			Kind:          "custom",
			API:           "anthropic-messages",
			BaseURL:       srv.URL,
			AuthMode:      store.AuthModeRequired,
			DefaultModel:  "claude-3-5-sonnet",
			APIKey:        "sk-ant-test",
		})
		if err != nil {
			t.Fatalf("CreateRoute: %v", err)
		}
		_, err = st.SelectRoute(ctx, store.SelectRouteInput{
			ConfigVersion: cfgVer,
			RouteID:       r.RouteID,
			ModelID:       "claude-3-5-sonnet",
		})
		if err != nil {
			t.Fatalf("SelectRoute: %v", err)
		}

		err = eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {})
		if !errors.Is(err, store.ErrUnsupportedProtocol) {
			t.Fatalf("RunTurn(direct anthropic-messages) = %v, want ErrUnsupportedProtocol", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 outbound requests, got %d", hits.Load())
		}
	})
}

// TestSummaryTargetFailClosedMatrix verifies SUM-P1, SUM-N1, and SUM-N2.
func TestSummaryTargetFailClosedMatrix(t *testing.T) {
	ctx := context.Background()
	st, eng, sess := newAgentRouteTestEnv(t)

	// Add enough turns so RollupOldestChunk would normally run.
	for i := 0; i < 10; i++ {
		_, _ = st.AppendTurn(ctx, sess.ID, "user", fmt.Sprintf("user turn %d", i), "")
		_, _ = st.AppendTurn(ctx, sess.ID, "assistant", fmt.Sprintf("assistant turn %d", i), "")
	}

	var chatHits atomic.Int32
	var summaryHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if tools, ok := body["tools"].([]any); ok && len(tools) > 0 {
			chatHits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"main chat ok\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		summaryHits.Add(1)
		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"title\\\":\\\"Ch1\\\",\\\"summary\\\":\\\"Short summary\\\",\\\"stateNote\\\":\\\"\\\",\\\"hooks\\\":\\\"\\\"}\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"title\":\"Ch1\",\"summary\":\"Short summary\",\"stateNote\":\"\",\"hooks\":\"\"}"}}]}`))
	}))
	defer srv.Close()

	cfg := store.DefaultAppSettings()
	cfg.RuntimeMode = "direct"
	cfg.MagicContextEnabled = true
	cfg.HotWindowTurns = 4
	cfg.RollupChunkTurns = 4
	if _, err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	state, _ := st.GetRoutesState(ctx)
	rMain, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: state.ConfigVersion,
		DisplayName:   "Main Route",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srv.URL + "/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "main-model",
		APIKey:        "sk-main",
	})
	if err != nil {
		t.Fatalf("CreateRoute main: %v", err)
	}
	rSum, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
		ConfigVersion: cfgVer,
		DisplayName:   "Summary Route",
		Kind:          "custom",
		API:           "openai-completions",
		BaseURL:       srv.URL + "/v1",
		AuthMode:      store.AuthModeRequired,
		DefaultModel:  "sum-model",
		APIKey:        "sk-sum",
	})
	if err != nil {
		t.Fatalf("CreateRoute sum: %v", err)
	}

	// SUM-P1: follow_active summary works.
	selRes, err := st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rMain.RouteID,
		ModelID:       "main-model",
		SummaryMode:   store.SummaryStatusFollowActive,
	})
	if err != nil {
		t.Fatalf("SelectRoute follow_active: %v", err)
	}
	cfgVer = selRes.ConfigVersion

	if _, err := eng.RollupSessionChapter(ctx, sess.ID, true); err != nil {
		t.Fatalf("SUM-P1 RollupSessionChapter failed: %v", err)
	}
	if summaryHits.Load() != 1 {
		t.Fatalf("SUM-P1 expected 1 summary hit, got %d", summaryHits.Load())
	}

	// SUM-N2: Configure explicit summary route, then delete it -> summary_status becomes unresolved,
	// main chat still works, summary fails closed with ErrSummaryRouteUnresolved & 0 outbound.
	selRes, err = st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion:  cfgVer,
		RouteID:        rMain.RouteID,
		ModelID:        "main-model",
		SummaryMode:    store.SummaryStatusExplicit,
		SummaryRouteID: rSum.RouteID,
		SummaryModelID: "sum-model",
	})
	if err != nil {
		t.Fatalf("SelectRoute explicit: %v", err)
	}
	cfgVer = selRes.ConfigVersion

	delRes, err := st.DeleteRoute(ctx, rSum.RouteID, rSum.Version)
	if err != nil {
		t.Fatalf("DeleteRoute rSum: %v", err)
	}
	cfgVer = delRes.ConfigVersion
	if delRes.ActiveSelection.SummaryStatus != store.SummaryStatusUnresolved {
		t.Fatalf("after deleting explicit summary route, status = %q, want unresolved", delRes.ActiveSelection.SummaryStatus)
	}
	if !strings.HasPrefix(delRes.ActiveSelection.SummaryUnresolvedRaw, "deleted:"+rSum.RouteID) {
		t.Fatalf("summaryUnresolvedRaw = %q, want deleted:%s/...", delRes.ActiveSelection.SummaryUnresolvedRaw, rSum.RouteID)
	}

	// Main chat MUST still succeed.
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
		t.Fatalf("SUM-N2 main chat should remain unaffected, got: %v", err)
	}
	if chatHits.Load() != 1 {
		t.Fatalf("expected 1 main chat hit, got %d", chatHits.Load())
	}

	// Summary rollup MUST fail closed with ErrSummaryRouteUnresolved and 0 additional summary hits.
	beforeSumHits := summaryHits.Load()
	if _, err := eng.RollupSessionChapter(ctx, sess.ID, true); !errors.Is(err, store.ErrSummaryRouteUnresolved) {
		t.Fatalf("SUM-N2 RollupSessionChapter = %v, want ErrSummaryRouteUnresolved", err)
	}
	if summaryHits.Load() != beforeSumHits {
		t.Fatalf("SUM-N2 unresolved summary sent outbound request!")
	}

	// Switching main route without explicit summaryMode must NOT clear unresolved.
	selRes, err = st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rMain.RouteID,
		ModelID:       "main-model",
	})
	if err != nil {
		t.Fatalf("SelectRoute main only: %v", err)
	}
	cfgVer = selRes.ConfigVersion
	if selRes.ActiveSelection.SummaryStatus != store.SummaryStatusUnresolved {
		t.Fatalf("switching main route cleared unresolved summary status!")
	}

	// Explicit summaryMode=follow_active unblocks summary.
	selRes, err = st.SelectRoute(ctx, store.SelectRouteInput{
		ConfigVersion: cfgVer,
		RouteID:       rMain.RouteID,
		ModelID:       "main-model",
		SummaryMode:   store.SummaryStatusFollowActive,
	})
	if err != nil {
		t.Fatalf("SelectRoute follow_active unblock: %v", err)
	}
	if selRes.ActiveSelection.SummaryStatus != store.SummaryStatusFollowActive {
		t.Fatalf("explicit follow_active did not unblock summary: %+v", selRes.ActiveSelection)
	}
}

// TestSummaryTargetSUMN1LegacyUnresolved verifies SUM-N1:
// A legacy DB migrated with SummaryModel="other/sum" lands in summary_status="unresolved"
// with summary_unresolved_raw="other/sum". Both manual summary and auto-archive rollup
// fail closed with ErrSummaryRouteUnresolved, 0 outbound requests, and 0 catchup consumed,
// while main chat on active_route_id continues to work normally.
func TestSummaryTargetSUMN1LegacyUnresolved(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy_sum_n1.db")

	var chatHits atomic.Int32
	var summaryHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if tools, ok := body["tools"].([]any); ok && len(tools) > 0 {
			chatHits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"legacy main chat ok\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		summaryHits.Add(1)
		http.Error(w, "unresolved summary must never send outbound request", http.StatusInternalServerError)
	}))
	defer srv.Close()

	// Seed pre-P1 app_settings['main'] with an unresolvable legacy SummaryModel="other/sum".
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := rawDB.Exec(`CREATE TABLE app_settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create app_settings: %v", err)
	}
	legacy := store.DefaultAppSettings()
	legacy.RuntimeMode = "pi_rpc"
	legacy.ProviderType = "openai"
	legacy.BaseURL = srv.URL + "/v1"
	legacy.APIKey = "sk-legacy-sum-n1"
	legacy.ModelsSource = ""
	legacy.DefaultModel = "org/model"
	legacy.Models = []string{"org/model"}
	legacy.SummaryModel = "other/sum"
	legacy.MagicContextEnabled = true
	legacy.IdleRollupEnabled = true
	legacy.ContextWindow = 32768
	legacy.HotWindowTurns = 4
	legacy.RollupChunkTurns = 4
	payload, err := json.Marshal(legacy)
	if err != nil {
		_ = rawDB.Close()
		t.Fatalf("marshal legacy settings: %v", err)
	}
	if _, err := rawDB.Exec(`INSERT INTO app_settings(key, value) VALUES ('main', ?)`, string(payload)); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert app_settings: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close rawDB: %v", err)
	}

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	state, err := st.GetRoutesState(ctx)
	if err != nil {
		t.Fatalf("GetRoutesState: %v", err)
	}
	if state.ActiveSelection.SummaryStatus != store.SummaryStatusUnresolved ||
		state.ActiveSelection.SummaryUnresolvedRaw != "other/sum" {
		t.Fatalf("migrated selection = %+v, want summaryStatus=unresolved raw=other/sum", state.ActiveSelection)
	}

	cardPath := filepath.Join(dir, "sum_n1_card.json")
	cardJSON := `{"spec":"chara_card_v2","spec_version":"2.0","data":{"name":"SUM-N1 Tester","description":"Synthetic test card","first_mes":"Hello"}}`
	if err := os.WriteFile(cardPath, []byte(cardJSON), 0o600); err != nil {
		t.Fatalf("write card: %v", err)
	}
	if err := st.UpsertCardSummaries(ctx, []card.CardSummary{{
		ID:       "sum-n1-card",
		Name:     "SUM-N1 Tester",
		FilePath: cardPath,
	}}); err != nil {
		t.Fatalf("UpsertCardSummaries: %v", err)
	}
	sess, err := st.CreateSession(ctx, "sess-sum-n1", "sum-n1-card", "SUM-N1 Session", "Hello", `{"hp":10}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < 6; i++ {
		_, _ = st.AppendTurn(ctx, sess.ID, "user", fmt.Sprintf("user turn %d", i), "")
		_, _ = st.AppendTurn(ctx, sess.ID, "assistant", fmt.Sprintf("assistant turn %d", i), "")
	}

	// Engine without piClient uses Direct HTTP against loopback httptest.NewServer
	// without mutating the migrated route_selection.
	eng := NewEngine(st)
	eng.SetAllowLoopbackUpstream(true)

	// CatchupScope must also fail closed (empty scope) while summary_status == "unresolved".
	if _, _, scope := eng.CatchupScope(ctx, sess.ID); scope != "" {
		t.Fatalf("SUM-N1 expected empty CatchupScope while summary_status=unresolved, got %q", scope)
	}
	grant := store.CatchupGrant{
		ID:          "grant-sum-n1",
		SessionID:   sess.ID,
		Scope:       "preexisting-scope-sum-n1",
		Epoch:       1,
		ExpiresAt:   time.Now().Add(10 * time.Minute).UnixMilli(),
		Calls:       4,
		TotalInput:  100000,
		BatchInput:  50000,
		BatchOutput: 1024,
	}
	if err := st.PutCatchupGrant(ctx, grant); err != nil {
		t.Fatalf("PutCatchupGrant: %v", err)
	}

	// 1. Manual summary must fail closed with ErrSummaryRouteUnresolved and 0 outbound.
	if _, err := eng.RollupSessionChapter(ctx, sess.ID, true); !errors.Is(err, store.ErrSummaryRouteUnresolved) {
		t.Fatalf("SUM-N1 manual RollupSessionChapter = %v, want ErrSummaryRouteUnresolved", err)
	}
	// 2. Auto-archive rollup (requireGrant=true) must fail closed before consuming any catchup quota.
	if _, err := eng.rollupSessionChapterLimited(ctx, sess.ID, false, 0, true); !errors.Is(err, store.ErrSummaryRouteUnresolved) {
		t.Fatalf("SUM-N1 auto-archive rollup = %v, want ErrSummaryRouteUnresolved", err)
	}
	if summaryHits.Load() != 0 {
		t.Fatalf("SUM-N1 sent %d summary outbound requests, want 0", summaryHits.Load())
	}
	remCalls, remInput, err := st.CatchupBalance(ctx, grant)
	if err != nil {
		t.Fatalf("CatchupBalance: %v", err)
	}
	if remCalls != grant.Calls || remInput != grant.TotalInput {
		t.Fatalf("SUM-N1 consumed catchup quota: remaining=(%d calls, %d input), want (%d, %d)",
			remCalls, remInput, grant.Calls, grant.TotalInput)
	}

	// 3. Main chat on active_route_id must still succeed.
	var reply strings.Builder
	if err := eng.RunTurn(ctx, sess.ID, "", false, func(ev StreamEvent) {
		if ev.Type == "delta" {
			reply.WriteString(ev.Delta)
		}
	}); err != nil {
		t.Fatalf("SUM-N1 main chat failed: %v", err)
	}
	if chatHits.Load() != 1 || !strings.Contains(reply.String(), "legacy main chat ok") {
		t.Fatalf("SUM-N1 main chat hits=%d reply=%q, want 1 / legacy main chat ok", chatHits.Load(), reply.String())
	}
}

// TestPiRPCMidTurnRevokeAndRotateBlocksContinuationAndRollsBack verifies Review Item #2:
// During a Pi RPC turn with a tool continuation:
// 1. Revoking or rotating the route's credential after packet 1 causes PreSendBudget
//    (invoked by Pi's before_provider_request -> /budget gate) to abort BEFORE packet 2
//    with 0 continuation packets, 0 assistant commits, and full rollback of staged state.
// 2. Re-authorizing the route does NOT resurrect the invalidated old turn (sticky latch).
// 3. Positive controls: normal tool continuation succeeds (2 packets, 1 commit), and
//    another route (Route B) remains usable while Route A is revoked.
func TestPiRPCMidTurnRevokeAndRotateBlocksContinuationAndRollsBack(t *testing.T) {
	ctx := context.Background()

	runScenario := func(t *testing.T, mode string) {
		st, eng, sess := newAgentRouteTestEnv(t)
		rs0, err := st.GetRoutesState(ctx)
		if err != nil {
			t.Fatalf("GetRoutesState: %v", err)
		}
		rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: rs0.ConfigVersion,
			DisplayName:   "Pi Route A",
			Kind:          "custom",
			API:           "openai-completions",
			BaseURL:       "http://127.0.0.1:19201/v1",
			AuthMode:      store.AuthModeRequired,
			DefaultModel:  "shared-model",
			APIKey:        "sk-pi-route-a-v1",
		})
		if err != nil {
			t.Fatalf("CreateRoute A: %v", err)
		}
		rB, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: cfgVer,
			DisplayName:   "Pi Route B",
			Kind:          "custom",
			API:           "openai-completions",
			BaseURL:       "http://127.0.0.1:19202/v1",
			AuthMode:      store.AuthModeRequired,
			DefaultModel:  "shared-model",
			APIKey:        "sk-pi-route-b-v1",
		})
		if err != nil {
			t.Fatalf("CreateRoute B: %v", err)
		}
		selRes, err := st.SelectRoute(ctx, store.SelectRouteInput{
			ConfigVersion: cfgVer,
			RouteID:       rA.RouteID,
			ModelID:       "shared-model",
		})
		if err != nil {
			t.Fatalf("SelectRoute A: %v", err)
		}
		cfgVer = selRes.ConfigVersion

		cfg := store.DefaultAppSettings()
		cfg.RuntimeMode = "pi_rpc"
		cfg.BaseURL = "http://127.0.0.1:19201/v1"
		cfg.APIKey = "sk-pi-route-a-v1"
		cfg.DefaultModel = "shared-model"
		if _, err := st.SaveSettings(ctx, cfg); err != nil {
			t.Fatalf("SaveSettings: %v", err)
		}

		var packetsSent atomic.Int32
		fake := pirpc.NewFakeRuntime()
		fake.RunTurnFn = func(runCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
			if req.Callbacks.PreSendBudget == nil {
				return pirpc.TurnResult{}, errors.New("expected PreSendBudget gate to be wired for Pi RPC turn")
			}
			// Packet 1 (initial request)
			if err := req.Callbacks.PreSendBudget(pirpc.PreSendBudgetInfo{Turn: 1, Attempt: 1, Bytes: 120, Reply: 64}); err != nil {
				return pirpc.TurnResult{}, err
			}
			packetsSent.Add(1)

			// Simulate mid-turn mutation before tool continuation packet 2.
			switch mode {
			case "revoke":
				if _, err := st.RevokeRouteCredential(ctx, rA.RouteID, rA.Version); err != nil {
					return pirpc.TurnResult{}, err
				}
			case "rotate":
				if _, err := st.SetRouteCredential(ctx, rA.RouteID, rA.Version, "sk-pi-route-a-v2"); err != nil {
					return pirpc.TurnResult{}, err
				}
			}

			// Packet 2 (tool continuation) MUST be blocked by PreSendBudget before sending.
			if err := req.Callbacks.PreSendBudget(pirpc.PreSendBudgetInfo{Turn: 1, Attempt: 2, Bytes: 240, Reply: 64, Tools: true}); err != nil {
				// Even if the route is re-authorized right now, the old turn MUST NOT resurrect!
				if mode == "revoke" {
					rvNow, _ := st.GetRouteView(ctx, rA.RouteID)
					_, _ = st.SetRouteCredential(ctx, rA.RouteID, rvNow.Version, "sk-pi-route-a-reauth")
					if retryErr := req.Callbacks.PreSendBudget(pirpc.PreSendBudgetInfo{Turn: 1, Attempt: 3, Bytes: 260, Reply: 64}); retryErr == nil {
						return pirpc.TurnResult{}, errors.New("old turn unexpectedly resurrected after re-authorization")
					}
				}
				return pirpc.TurnResult{}, err
			}
			packetsSent.Add(1)
			if req.Callbacks.OnTextDelta != nil {
				req.Callbacks.OnTextDelta("pi continuation ok")
			}
			return pirpc.TurnResult{FinalText: "pi continuation ok", ActiveModel: req.Model}, nil
		}
		eng.SetRuntime(fake)

		beforeTurns, _ := st.ListTurns(ctx, sess.ID)
		err = eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {})
		afterTurns, _ := st.ListTurns(ctx, sess.ID)

		switch mode {
		case "revoke":
			if !errors.Is(err, store.ErrCredentialRevoked) {
				t.Fatalf("mid-turn revoke err = %v, want ErrCredentialRevoked", err)
			}
			if packetsSent.Load() != 1 {
				t.Fatalf("mid-turn revoke sent %d packets, want 1 (0 continuation)", packetsSent.Load())
			}
			if len(afterTurns) != len(beforeTurns) {
				t.Fatalf("mid-turn revoke committed assistant turn: before=%d after=%d", len(beforeTurns), len(afterTurns))
			}
			// Positive control: Route B remains immediately usable!
			if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
				ConfigVersion: cfgVer + 2, // revoke + reauth bumped config_version by 2
				RouteID:       rB.RouteID,
				ModelID:       "shared-model",
			}); err != nil {
				stNow, _ := st.GetRoutesState(ctx)
				if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
					ConfigVersion: stNow.ConfigVersion,
					RouteID:       rB.RouteID,
					ModelID:       "shared-model",
				}); err != nil {
					t.Fatalf("SelectRoute B: %v", err)
				}
			}
			mode = "normal"
			packetsSent.Store(0)
			if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); err != nil {
				t.Fatalf("Route B positive control failed: %v", err)
			}
			if packetsSent.Load() != 2 {
				t.Fatalf("Route B positive control packets = %d, want 2", packetsSent.Load())
			}

		case "rotate":
			if !errors.Is(err, store.ErrCredentialScopeMismatch) {
				t.Fatalf("mid-turn rotate err = %v, want ErrCredentialScopeMismatch", err)
			}
			if packetsSent.Load() != 1 {
				t.Fatalf("mid-turn rotate sent %d packets, want 1 (0 continuation)", packetsSent.Load())
			}
			if len(afterTurns) != len(beforeTurns) {
				t.Fatalf("mid-turn rotate committed assistant turn: before=%d after=%d", len(beforeTurns), len(afterTurns))
			}

		case "normal":
			if err != nil {
				t.Fatalf("normal continuation err = %v, want nil", err)
			}
			if packetsSent.Load() != 2 {
				t.Fatalf("normal continuation sent %d packets, want 2", packetsSent.Load())
			}
			if len(afterTurns) != len(beforeTurns)+1 {
				t.Fatalf("normal continuation turns before=%d after=%d, want +1", len(beforeTurns), len(afterTurns))
			}
		}
	}

	t.Run("revoke_blocks_continuation_and_other_route_works", func(t *testing.T) { runScenario(t, "revoke") })
	t.Run("rotate_blocks_continuation_and_rolls_back", func(t *testing.T) { runScenario(t, "rotate") })
	t.Run("normal_continuation_succeeds", func(t *testing.T) { runScenario(t, "normal") })

	t.Run("manual_models_json_midturn_revoke_and_rotate", func(t *testing.T) {
		for _, action := range []string{"revoke", "rotate"} {
			t.Run(action, func(t *testing.T) {
				st, eng, sess := newAgentRouteTestEnv(t)
				dataDir := t.TempDir()
				eng.SetDataDir(dataDir)
				piDir := filepath.Join(dataDir, "pi")
				if err := os.MkdirAll(piDir, 0o755); err != nil {
					t.Fatalf("mkdir pi: %v", err)
				}
				rs0, err := st.GetRoutesState(ctx)
				if err != nil {
					t.Fatalf("GetRoutesState: %v", err)
				}
				rMan, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
					ConfigVersion: rs0.ConfigVersion,
					DisplayName:   "Manual Mirror Route",
					Kind:          "custom",
					API:           "openai-completions",
					BaseURL:       "http://127.0.0.1:19211/v1",
					AuthMode:      store.AuthModeRequired,
					DefaultModel:  "hand-1",
					APIKey:        "sk-manual-legacy-v1",
				})
				if err != nil {
					t.Fatalf("CreateRoute: %v", err)
				}
				manualPath := filepath.Join(piDir, "models.json")
				manualBytes := []byte(fmt.Sprintf(`{"providers":{"pt-rt-%s":{"api":"openai-completions","baseUrl":"http://127.0.0.1:19211/v1","apiKey":"sk-manual-legacy-v1","models":[{"id":"hand-1"}]}}}`+"\n", rMan.RouteID))
				if err := os.WriteFile(manualPath, manualBytes, 0o600); err != nil {
					t.Fatalf("write manual models.json: %v", err)
				}
				if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
					ConfigVersion: cfgVer,
					RouteID:       rMan.RouteID,
					ModelID:       "hand-1",
				}); err != nil {
					t.Fatalf("SelectRoute: %v", err)
				}
				cfg := store.DefaultAppSettings()
				cfg.RuntimeMode = "pi_rpc"
				cfg.BaseURL = "http://127.0.0.1:19211/v1"
				cfg.APIKey = "sk-manual-legacy-v1"
				cfg.DefaultModel = "hand-1"
				if _, err := st.SaveSettings(ctx, cfg); err != nil {
					t.Fatalf("SaveSettings: %v", err)
				}

				var packetsSent atomic.Int32
				fake := pirpc.NewFakeRuntime()
				fake.RunTurnFn = func(runCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
					if err := req.Callbacks.PreSendBudget(pirpc.PreSendBudgetInfo{Turn: 1, Attempt: 1, Bytes: 120, Reply: 64}); err != nil {
						return pirpc.TurnResult{}, err
					}
					packetsSent.Add(1)
					if action == "revoke" {
						if _, err := st.RevokeRouteCredential(ctx, rMan.RouteID, rMan.Version); err != nil {
							return pirpc.TurnResult{}, err
						}
					} else {
						if _, err := st.SetRouteCredential(ctx, rMan.RouteID, rMan.Version, "sk-manual-legacy-v2"); err != nil {
							return pirpc.TurnResult{}, err
						}
					}
					if err := req.Callbacks.PreSendBudget(pirpc.PreSendBudgetInfo{Turn: 1, Attempt: 2, Bytes: 240, Reply: 64, Tools: true}); err != nil {
						return pirpc.TurnResult{}, err
					}
					packetsSent.Add(1)
					return pirpc.TurnResult{FinalText: "must not send", ActiveModel: req.Model}, nil
				}
				eng.SetRuntime(fake)

				beforeTurns, _ := st.ListTurns(ctx, sess.ID)
				err = eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {})
				afterTurns, _ := st.ListTurns(ctx, sess.ID)

				if action == "revoke" && !errors.Is(err, store.ErrCredentialRevoked) {
					t.Fatalf("manual revoke err = %v, want ErrCredentialRevoked", err)
				}
				if action == "rotate" && !errors.Is(err, store.ErrCredentialScopeMismatch) {
					t.Fatalf("manual rotate err = %v, want ErrCredentialScopeMismatch", err)
				}
				if packetsSent.Load() != 1 {
					t.Fatalf("manual %s packets = %d, want 1", action, packetsSent.Load())
				}
				if len(afterTurns) != len(beforeTurns) {
					t.Fatalf("manual %s committed turn: before=%d after=%d", action, len(beforeTurns), len(afterTurns))
				}
				afterManualBytes, err := os.ReadFile(manualPath)
				if err != nil || string(afterManualBytes) != string(manualBytes) {
					t.Fatalf("manual models.json was modified or unreadable: err=%v", err)
				}
			})
		}
	})

	t.Run("revoke_before_commit_blocks_commit_and_rolls_back", func(t *testing.T) {
		st, eng, sess := newAgentRouteTestEnv(t)
		rs0, _ := st.GetRoutesState(ctx)
		rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: rs0.ConfigVersion,
			DisplayName:   "PreCommit Route",
			Kind:          "custom",
			API:           "openai-completions",
			BaseURL:       "http://127.0.0.1:19212/v1",
			AuthMode:      store.AuthModeRequired,
			DefaultModel:  "m-precommit",
			APIKey:        "sk-precommit-v1",
		})
		if err != nil {
			t.Fatalf("CreateRoute: %v", err)
		}
		if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
			ConfigVersion: cfgVer,
			RouteID:       rA.RouteID,
			ModelID:       "m-precommit",
		}); err != nil {
			t.Fatalf("SelectRoute: %v", err)
		}
		cfg := store.DefaultAppSettings()
		cfg.RuntimeMode = "pi_rpc"
		cfg.BaseURL = "http://127.0.0.1:19212/v1"
		cfg.APIKey = "sk-precommit-v1"
		cfg.DefaultModel = "m-precommit"
		if _, err := st.SaveSettings(ctx, cfg); err != nil {
			t.Fatalf("SaveSettings: %v", err)
		}

		fake := pirpc.NewFakeRuntime()
		fake.RunTurnFn = func(runCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
			if err := req.Callbacks.PreSendBudget(pirpc.PreSendBudgetInfo{Turn: 1, Attempt: 1, Bytes: 100, Reply: 64}); err != nil {
				return pirpc.TurnResult{}, err
			}
			// Revoke right AFTER generation completes, right before CommitTurnTransaction.
			if _, err := st.RevokeRouteCredential(ctx, rA.RouteID, rA.Version); err != nil {
				return pirpc.TurnResult{}, err
			}
			return pirpc.TurnResult{FinalText: "generated before revoke", ActiveModel: req.Model}, nil
		}
		eng.SetRuntime(fake)

		beforeTurns, _ := st.ListTurns(ctx, sess.ID)
		err = eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {})
		afterTurns, _ := st.ListTurns(ctx, sess.ID)
		if !errors.Is(err, store.ErrCredentialRevoked) {
			t.Fatalf("pre-commit revoke err = %v, want ErrCredentialRevoked", err)
		}
		if len(afterTurns) != len(beforeTurns) {
			t.Fatalf("pre-commit revoke committed turn: before=%d after=%d", len(beforeTurns), len(afterTurns))
		}
	})
}

func TestPiRPCCrossRouteOverrideOutboundIdentityBinding(t *testing.T) {
	ctx := context.Background()

	type caseSpec struct {
		name           string
		activeRoute    string // "A" or "B"
		overrideRoute  string // "A", "B", "malformed", "deleted"
		preRevoke      string // "", "A", "B"
		midAction      string // "", "revoke_A", "rotate_A", "revoke_B", "rotate_B"
		wantErr        error
		wantPacketsA   int32
		wantPacketsB   int32
		wantCommitDiff int
	}

	cases := []caseSpec{
		{
			name:           "active_B_override_A_midturn_revoke_A_blocks_continuation",
			activeRoute:    "B",
			overrideRoute:  "A",
			midAction:      "revoke_A",
			wantErr:        store.ErrCredentialRevoked,
			wantPacketsA:   1,
			wantPacketsB:   0,
			wantCommitDiff: 0,
		},
		{
			name:           "active_B_override_A_midturn_rotate_A_blocks_continuation",
			activeRoute:    "B",
			overrideRoute:  "A",
			midAction:      "rotate_A",
			wantErr:        store.ErrCredentialScopeMismatch,
			wantPacketsA:   1,
			wantPacketsB:   0,
			wantCommitDiff: 0,
		},
		{
			name:           "active_B_override_A_midturn_revoke_B_does_not_hurt_A",
			activeRoute:    "B",
			overrideRoute:  "A",
			midAction:      "revoke_B",
			wantErr:        nil,
			wantPacketsA:   2,
			wantPacketsB:   0,
			wantCommitDiff: 1,
		},
		{
			name:           "bidirectional_active_A_override_B_midturn_revoke_B_blocks",
			activeRoute:    "A",
			overrideRoute:  "B",
			midAction:      "revoke_B",
			wantErr:        store.ErrCredentialRevoked,
			wantPacketsA:   0,
			wantPacketsB:   1,
			wantCommitDiff: 0,
		},
		{
			name:           "bidirectional_active_A_override_B_midturn_revoke_A_does_not_hurt_B",
			activeRoute:    "A",
			overrideRoute:  "B",
			midAction:      "revoke_A",
			wantErr:        nil,
			wantPacketsA:   0,
			wantPacketsB:   2,
			wantCommitDiff: 1,
		},
		{
			name:           "control_active_A_override_A_midturn_revoke_A",
			activeRoute:    "A",
			overrideRoute:  "A",
			midAction:      "revoke_A",
			wantErr:        store.ErrCredentialRevoked,
			wantPacketsA:   1,
			wantPacketsB:   0,
			wantCommitDiff: 0,
		},
		{
			name:           "control_active_B_override_B_midturn_revoke_A",
			activeRoute:    "B",
			overrideRoute:  "B",
			midAction:      "revoke_A",
			wantErr:        nil,
			wantPacketsA:   0,
			wantPacketsB:   2,
			wantCommitDiff: 1,
		},
		{
			name:           "prerevoked_A_override_under_active_B_zero_packets",
			activeRoute:    "B",
			overrideRoute:  "A",
			preRevoke:      "A",
			wantErr:        store.ErrCredentialRevoked,
			wantPacketsA:   0,
			wantPacketsB:   0,
			wantCommitDiff: 0,
		},
		{
			name:           "malformed_pt_rt_override_zero_packets",
			activeRoute:    "B",
			overrideRoute:  "malformed",
			wantErr:        store.ErrInvalidRouteShape,
			wantPacketsA:   0,
			wantPacketsB:   0,
			wantCommitDiff: 0,
		},
		{
			name:           "deleted_pt_rt_override_zero_packets",
			activeRoute:    "B",
			overrideRoute:  "deleted",
			wantErr:        store.ErrRouteNotFound,
			wantPacketsA:   0,
			wantPacketsB:   0,
			wantCommitDiff: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, eng, sess := newAgentRouteTestEnv(t)
			rs0, err := st.GetRoutesState(ctx)
			if err != nil {
				t.Fatalf("GetRoutesState: %v", err)
			}
			rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
				ConfigVersion: rs0.ConfigVersion,
				DisplayName:   "Route A SameModel",
				Kind:          "custom",
				API:           "openai-completions",
				BaseURL:       "http://127.0.0.1:19301/v1",
				AuthMode:      store.AuthModeRequired,
				DefaultModel:  "shared-model",
				APIKey:        "sk-cross-a-v1",
			})
			if err != nil {
				t.Fatalf("CreateRoute A: %v", err)
			}
			rB, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
				ConfigVersion: cfgVer,
				DisplayName:   "Route B SameModel",
				Kind:          "custom",
				API:           "openai-completions",
				BaseURL:       "http://127.0.0.1:19302/v1",
				AuthMode:      store.AuthModeRequired,
				DefaultModel:  "shared-model",
				APIKey:        "sk-cross-b-v1",
			})
			if err != nil {
				t.Fatalf("CreateRoute B: %v", err)
			}
			activeID := rA.RouteID
			if tc.activeRoute == "B" {
				activeID = rB.RouteID
			}
			if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
				ConfigVersion: cfgVer,
				RouteID:       activeID,
				ModelID:       "shared-model",
			}); err != nil {
				t.Fatalf("SelectRoute: %v", err)
			}
			cfg := store.DefaultAppSettings()
			cfg.RuntimeMode = "pi_rpc"
			cfg.BaseURL = "http://127.0.0.1:19302/v1"
			cfg.APIKey = "sk-cross-b-v1"
			cfg.DefaultModel = "shared-model"
			if _, err := st.SaveSettings(ctx, cfg); err != nil {
				t.Fatalf("SaveSettings: %v", err)
			}

			if tc.preRevoke == "A" {
				if _, err := st.RevokeRouteCredential(ctx, rA.RouteID, rA.Version); err != nil {
					t.Fatalf("preRevoke A: %v", err)
				}
			} else if tc.preRevoke == "B" {
				if _, err := st.RevokeRouteCredential(ctx, rB.RouteID, rB.Version); err != nil {
					t.Fatalf("preRevoke B: %v", err)
				}
			}

			var packetsA, packetsB atomic.Int32
			fake := pirpc.NewFakeRuntime()
			fake.RunTurnFn = func(runCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
				target := ""
				switch req.Model {
				case "pt-rt-" + rA.RouteID + "/shared-model":
					target = "A"
				case "pt-rt-" + rB.RouteID + "/shared-model":
					target = "B"
				default:
					return pirpc.TurnResult{}, fmt.Errorf("unexpected pi model: %s", req.Model)
				}
				if err := req.Callbacks.PreSendBudget(pirpc.PreSendBudgetInfo{Turn: 1, Attempt: 1, Bytes: 120, Reply: 64}); err != nil {
					return pirpc.TurnResult{}, err
				}
				if target == "A" {
					packetsA.Add(1)
				} else {
					packetsB.Add(1)
				}
				switch tc.midAction {
				case "revoke_A":
					if _, err := st.RevokeRouteCredential(ctx, rA.RouteID, rA.Version); err != nil {
						return pirpc.TurnResult{}, err
					}
				case "rotate_A":
					if _, err := st.SetRouteCredential(ctx, rA.RouteID, rA.Version, "sk-cross-a-v2"); err != nil {
						return pirpc.TurnResult{}, err
					}
				case "revoke_B":
					if _, err := st.RevokeRouteCredential(ctx, rB.RouteID, rB.Version); err != nil {
						return pirpc.TurnResult{}, err
					}
				case "rotate_B":
					if _, err := st.SetRouteCredential(ctx, rB.RouteID, rB.Version, "sk-cross-b-v2"); err != nil {
						return pirpc.TurnResult{}, err
					}
				}
				if err := req.Callbacks.PreSendBudget(pirpc.PreSendBudgetInfo{Turn: 1, Attempt: 2, Bytes: 240, Reply: 64, Tools: true}); err != nil {
					return pirpc.TurnResult{}, err
				}
				if target == "A" {
					packetsA.Add(1)
				} else {
					packetsB.Add(1)
				}
				return pirpc.TurnResult{FinalText: "ok-" + target, ActiveModel: req.Model}, nil
			}
			eng.SetRuntime(fake)

			override := ""
			switch tc.overrideRoute {
			case "A":
				override = "pt-rt-" + rA.RouteID + "/shared-model"
			case "B":
				override = "pt-rt-" + rB.RouteID + "/shared-model"
			case "malformed":
				override = "pt-rt-missing-slash"
			case "deleted":
				override = "pt-rt-rt_nonexistent_999/shared-model"
			}

			beforeTurns, _ := st.ListTurns(ctx, sess.ID)
			err = eng.RunTurn(ctx, sess.ID, override, false, func(StreamEvent) {})
			afterTurns, _ := st.ListTurns(ctx, sess.ID)

			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatalf("unexpected err = %v", err)
			}
			if packetsA.Load() != tc.wantPacketsA || packetsB.Load() != tc.wantPacketsB {
				t.Fatalf("packets A/B = %d/%d, want %d/%d", packetsA.Load(), packetsB.Load(), tc.wantPacketsA, tc.wantPacketsB)
			}
			if gotDiff := len(afterTurns) - len(beforeTurns); gotDiff != tc.wantCommitDiff {
				t.Fatalf("turn diff = %d, want %d", gotDiff, tc.wantCommitDiff)
			}
		})
	}
}

func TestPiRPCManualAuthJsonRotationBlocksStaleCredential(t *testing.T) {
	ctx := context.Background()

	writeManagedV2 := func(t *testing.T, dataDir string, cfgVer int64, rA, rB store.ProviderRouteView, keyA, keyB string) (string, string) {
		t.Helper()
		piDir := filepath.Join(dataDir, "pi")
		if err := os.MkdirAll(piDir, 0o755); err != nil {
			t.Fatalf("mkdir pi: %v", err)
		}
		modelsRaw := []byte(fmt.Sprintf(`{"providers":{"pt-rt-%s":{"api":"openai-completions","baseUrl":"%s","apiKey":"%s","models":[{"id":"same-model"}]},"pt-rt-%s":{"api":"openai-completions","baseUrl":"%s","apiKey":"%s","models":[{"id":"same-model"}]}}}`,
			rA.RouteID, rA.BaseURL, keyA, rB.RouteID, rB.BaseURL, keyB))
		authRaw := []byte(fmt.Sprintf(`{"pt-rt-%s":{"type":"api_key","key":"%s"},"pt-rt-%s":{"type":"api_key","key":"%s"}}`,
			rA.RouteID, keyA, rB.RouteID, keyB))
		modelsPath := filepath.Join(piDir, "models.json")
		authPath := filepath.Join(piDir, "auth.json")
		if err := os.WriteFile(modelsPath, modelsRaw, 0o600); err != nil {
			t.Fatalf("write models.json: %v", err)
		}
		if err := os.WriteFile(authPath, authRaw, 0o600); err != nil {
			t.Fatalf("write auth.json: %v", err)
		}
		mSum := sha256.Sum256(modelsRaw)
		aSum := sha256.Sum256(authRaw)
		markerRaw := []byte(fmt.Sprintf(`{"version":2,"managed":true,"configVersion":%d,"sha256":"%x","modelsSha256":"%x","credentialProjectionSha256":"%x"}`,
			cfgVer, mSum, mSum, aSum))
		if err := os.WriteFile(filepath.Join(dataDir, "pi-models-managed.json"), markerRaw, 0o600); err != nil {
			t.Fatalf("write marker: %v", err)
		}
		return modelsPath, authPath
	}

	variants := []struct {
		name      string
		editMode  string // "reindent", "add_unrelated", "unedited_control"
		wantBlock bool
	}{
		{name: "reindent_auth_json_then_rotate_blocks_before_send", editMode: "reindent", wantBlock: true},
		{name: "unrelated_entry_auth_json_then_rotate_blocks_before_send", editMode: "add_unrelated", wantBlock: true},
		{name: "unedited_managed_control_uses_new_credential", editMode: "unedited_control", wantBlock: false},
	}

	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			st, eng, sess := newAgentRouteTestEnv(t)
			dataDir := t.TempDir()
			eng.SetDataDir(dataDir)

			rs0, _ := st.GetRoutesState(ctx)
			rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
				ConfigVersion: rs0.ConfigVersion,
				DisplayName:   "ManualAuth A",
				Kind:          "custom",
				API:           "openai-completions",
				BaseURL:       "http://127.0.0.1:19401/v1",
				AuthMode:      store.AuthModeRequired,
				DefaultModel:  "same-model",
				APIKey:        "sk-manual-auth-a-v1",
			})
			if err != nil {
				t.Fatalf("CreateRoute A: %v", err)
			}
			rB, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
				ConfigVersion: cfgVer,
				DisplayName:   "ManualAuth B",
				Kind:          "custom",
				API:           "openai-completions",
				BaseURL:       "http://127.0.0.1:19402/v1",
				AuthMode:      store.AuthModeRequired,
				DefaultModel:  "same-model",
				APIKey:        "sk-manual-auth-b-v1",
			})
			if err != nil {
				t.Fatalf("CreateRoute B: %v", err)
			}
			selRes, err := st.SelectRoute(ctx, store.SelectRouteInput{
				ConfigVersion: cfgVer,
				RouteID:       rA.RouteID,
				ModelID:       "same-model",
			})
			if err != nil {
				t.Fatalf("SelectRoute A: %v", err)
			}
			cfg := store.DefaultAppSettings()
			cfg.RuntimeMode = "pi_rpc"
			cfg.BaseURL = rA.BaseURL
			cfg.APIKey = "sk-manual-auth-a-v1"
			cfg.DefaultModel = "same-model"
			if _, err := st.SaveSettings(ctx, cfg); err != nil {
				t.Fatalf("SaveSettings: %v", err)
			}

			_, authPath := writeManagedV2(t, dataDir, selRes.ConfigVersion, rA, rB, "sk-manual-auth-a-v1", "sk-manual-auth-b-v1")

			var expectedAuthBytes []byte
			switch tc.editMode {
			case "reindent":
				// Same JSON semantics, different whitespace/indentation.
				expectedAuthBytes = []byte(fmt.Sprintf("{\n  \"pt-rt-%s\": {\n    \"type\": \"api_key\",\n    \"key\": \"sk-manual-auth-a-v1\"\n  },\n  \"pt-rt-%s\": {\n    \"type\": \"api_key\",\n    \"key\": \"sk-manual-auth-b-v1\"\n  }\n}\n", rA.RouteID, rB.RouteID))
				if err := os.WriteFile(authPath, expectedAuthBytes, 0o600); err != nil {
					t.Fatalf("write reindented auth.json: %v", err)
				}
			case "add_unrelated":
				expectedAuthBytes = []byte(fmt.Sprintf(`{"pt-rt-%s":{"type":"api_key","key":"sk-manual-auth-a-v1"},"pt-rt-%s":{"type":"api_key","key":"sk-manual-auth-b-v1"},"unrelated-synth":{"type":"api_key","key":"sk-synth-unrelated"}}`+"\n", rA.RouteID, rB.RouteID))
				if err := os.WriteFile(authPath, expectedAuthBytes, 0o600); err != nil {
					t.Fatalf("write unrelated auth.json: %v", err)
				}
			}

			// Rotate A to v2 in SQLite.
			rotRes, err := st.SetRouteCredential(ctx, rA.RouteID, rA.Version, "sk-manual-auth-a-v2")
			if err != nil {
				t.Fatalf("SetRouteCredential A v2: %v", err)
			}
			if tc.editMode == "unedited_control" {
				// Simulate managed projection update after rotation.
				writeManagedV2(t, dataDir, rotRes.ConfigVersion, rA, rB, "sk-manual-auth-a-v2", "sk-manual-auth-b-v1")
			}

			var packetsSent atomic.Int32
			fake := pirpc.NewFakeRuntime()
			fake.RunTurnFn = func(runCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
				if err := req.Callbacks.PreSendBudget(pirpc.PreSendBudgetInfo{Turn: 1, Attempt: 1, Bytes: 100, Reply: 64}); err != nil {
					return pirpc.TurnResult{}, err
				}
				packetsSent.Add(1)
				return pirpc.TurnResult{FinalText: "ok-v2", ActiveModel: req.Model}, nil
			}
			eng.SetRuntime(fake)

			beforeTurns, _ := st.ListTurns(ctx, sess.ID)
			err = eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {})
			afterTurns, _ := st.ListTurns(ctx, sess.ID)

			if tc.wantBlock {
				if !errors.Is(err, store.ErrManualPiConfigOutOfSync) {
					t.Fatalf("err = %v, want ErrManualPiConfigOutOfSync", err)
				}
				if packetsSent.Load() != 0 {
					t.Fatalf("packetsSent = %d, want 0", packetsSent.Load())
				}
				if len(afterTurns) != len(beforeTurns) {
					t.Fatalf("committed turn on blocked manual config: before=%d after=%d", len(beforeTurns), len(afterTurns))
				}
				afterAuthBytes, rErr := os.ReadFile(authPath)
				if rErr != nil || string(afterAuthBytes) != string(expectedAuthBytes) {
					t.Fatalf("manual auth.json bytes were altered or unreadable: err=%v", rErr)
				}
			} else {
				if err != nil {
					t.Fatalf("unedited control err = %v", err)
				}
				if packetsSent.Load() != 1 {
					t.Fatalf("unedited control packetsSent = %d, want 1", packetsSent.Load())
				}
				if len(afterTurns) != len(beforeTurns)+1 {
					t.Fatalf("unedited control turns = %d, want %d", len(afterTurns), len(beforeTurns)+1)
				}
			}
		})
	}
}

func TestEmptySelectionBlocksOldWindowModelOverrideAcrossPaths(t *testing.T) {
	ctx := context.Background()

	writeManagedV2 := func(t *testing.T, dataDir string, cfgVer int64, routes []store.ProviderRouteView, secrets map[string]string) {
		t.Helper()
		piDir := filepath.Join(dataDir, "pi")
		if err := os.MkdirAll(piDir, 0o700); err != nil {
			t.Fatalf("mkdir pi: %v", err)
		}
		providers := map[string]any{}
		authDoc := map[string]any{}
		for _, r := range routes {
			pKey := "pt-rt-" + r.RouteID
			sec := secrets[r.RouteID]
			providers[pKey] = map[string]any{
				"api":     r.API,
				"baseUrl": r.BaseURL,
				"apiKey":  sec,
				"models":  []map[string]any{{"id": r.DefaultModel}},
			}
			authDoc[pKey] = map[string]any{"type": "api_key", "key": sec}
		}
		modelsRaw, _ := json.Marshal(map[string]any{"providers": providers})
		authRaw, _ := json.Marshal(authDoc)
		if err := os.WriteFile(filepath.Join(piDir, "models.json"), modelsRaw, 0o600); err != nil {
			t.Fatalf("write models.json: %v", err)
		}
		if err := os.WriteFile(filepath.Join(piDir, "auth.json"), authRaw, 0o600); err != nil {
			t.Fatalf("write auth.json: %v", err)
		}
		mSum := sha256.Sum256(modelsRaw)
		aSum := sha256.Sum256(authRaw)
		markerRaw := []byte(fmt.Sprintf(`{"version":2,"managed":true,"configVersion":%d,"sha256":"%x","modelsSha256":"%x","credentialProjectionSha256":"%x"}`,
			cfgVer, mSum, mSum, aSum))
		if err := os.WriteFile(filepath.Join(dataDir, "pi-models-managed.json"), markerRaw, 0o600); err != nil {
			t.Fatalf("write marker: %v", err)
		}
	}

	for _, runtimeMode := range []string{"direct", "pi_rpc"} {
		t.Run(runtimeMode, func(t *testing.T) {
			var packetsA, packetsB atomic.Int32
			var lastAuthA atomic.Value
			srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				packetsA.Add(1)
				lastAuthA.Store(r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"reply-from-A\"}}]}\n\ndata: [DONE]\n\n")
			}))
			defer srvA.Close()
			srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				packetsB.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"reply-from-B\"}}]}\n\ndata: [DONE]\n\n")
			}))
			defer srvB.Close()

			st, eng, sess := newAgentRouteTestEnv(t)
			dataDir := t.TempDir()
			eng.SetDataDir(dataDir)

			// Seed enough turns so both manual and idle RollupSessionChapter reach ResolveSummaryTarget.
			for i := 0; i < 12; i++ {
				role := "user"
				if i%2 == 1 {
					role = "assistant"
				}
				if _, err := st.AppendTurn(ctx, sess.ID, role, fmt.Sprintf("turn-%d archive content", i), "{}"); err != nil {
					t.Fatalf("AppendTurn: %v", err)
				}
			}

			rs0, _ := st.GetRoutesState(ctx)
			rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
				ConfigVersion: rs0.ConfigVersion,
				DisplayName:   "EmptySel A",
				Kind:          "custom",
				API:           "openai-completions",
				BaseURL:       srvA.URL + "/v1",
				AuthMode:      store.AuthModeRequired,
				DefaultModel:  "same-model",
				APIKey:        "sk-empty-sel-a",
			})
			if err != nil {
				t.Fatalf("CreateRoute A: %v", err)
			}
			rB, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
				ConfigVersion: cfgVer,
				DisplayName:   "EmptySel B",
				Kind:          "custom",
				API:           "openai-completions",
				BaseURL:       srvB.URL + "/v1",
				AuthMode:      store.AuthModeRequired,
				DefaultModel:  "same-model",
				APIKey:        "sk-empty-sel-b",
			})
			if err != nil {
				t.Fatalf("CreateRoute B: %v", err)
			}
			// Select A first (retaining old-window full model ID), then select B, then delete B.
			selA, err := st.SelectRoute(ctx, store.SelectRouteInput{
				ConfigVersion: cfgVer,
				RouteID:       rA.RouteID,
				ModelID:       "same-model",
			})
			if err != nil {
				t.Fatalf("SelectRoute A: %v", err)
			}
			oldWindowModelA := "pt-rt-" + rA.RouteID + "/same-model"

			selB, err := st.SelectRoute(ctx, store.SelectRouteInput{
				ConfigVersion: selA.ConfigVersion,
				RouteID:       rB.RouteID,
				ModelID:       "same-model",
			})
			if err != nil {
				t.Fatalf("SelectRoute B: %v", err)
			}
			delB, err := st.DeleteRoute(ctx, rB.RouteID, rB.Version)
			if err != nil {
				t.Fatalf("DeleteRoute B: %v", err)
			}
			if delB.ActiveSelection.RouteID != "" || delB.ActiveSelection.ModelID != "" {
				t.Fatalf("expected empty active selection after deleting B, got %+v", delB.ActiveSelection)
			}
			_ = selB

			cfg := store.DefaultAppSettings()
			cfg.RuntimeMode = runtimeMode
			cfg.DefaultModel = "same-model"
			cfg.BaseURL = srvA.URL + "/v1"
			cfg.APIKey = "sk-legacy-unused"
			cfg.MagicContextEnabled = true
			cfg.IdleRollupEnabled = true
			cfg.HotWindowTurns = 6
			cfg.RollupChunkTurns = 4
			cfg.ContextWindow = 32768
			if _, err := st.SaveSettings(ctx, cfg); err != nil {
				t.Fatalf("SaveSettings: %v", err)
			}

			var piPackets atomic.Int32
			if runtimeMode == "pi_rpc" {
				writeManagedV2(t, dataDir, delB.ConfigVersion, []store.ProviderRouteView{rA}, map[string]string{rA.RouteID: "sk-empty-sel-a"})
				fake := pirpc.NewFakeRuntime()
				fake.RunTurnFn = func(runCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
					if req.Callbacks.PreSendBudget != nil {
						if err := req.Callbacks.PreSendBudget(pirpc.PreSendBudgetInfo{Turn: 1, Attempt: 1, Bytes: 64, Reply: 32}); err != nil {
							return pirpc.TurnResult{}, err
						}
					}
					piPackets.Add(1)
					return pirpc.TurnResult{FinalText: "pi-reply-from-A", ActiveModel: req.Model}, nil
				}
				eng.SetRuntime(fake)
			}

			beforeTurns, _ := st.ListTurns(ctx, sess.ID)

			// 1. RunTurn without model override -> ErrNoActiveRoute, 0 packets, 0 commits.
			if err := eng.RunTurn(ctx, sess.ID, "", false, func(StreamEvent) {}); !errors.Is(err, store.ErrNoActiveRoute) {
				t.Fatalf("RunTurn(empty model) err = %v, want ErrNoActiveRoute", err)
			}
			// 2. RunTurn WITH old-window full model ID -> MUST ALSO fail closed with ErrNoActiveRoute!
			if err := eng.RunTurn(ctx, sess.ID, oldWindowModelA, false, func(StreamEvent) {}); !errors.Is(err, store.ErrNoActiveRoute) {
				t.Fatalf("RunTurn(oldWindowModelA) err = %v, want ErrNoActiveRoute", err)
			}
			// 3. GenerateRaw WITH old-window full model ID -> MUST fail closed with ErrNoActiveRoute!
			if _, err := eng.GenerateRaw(ctx, GenerateRawRequest{
				SessionID: sess.ID,
				Model:     oldWindowModelA,
				UserInput: "sidecar test",
			}); !errors.Is(err, store.ErrNoActiveRoute) {
				t.Fatalf("GenerateRaw(oldWindowModelA) err = %v, want ErrNoActiveRoute", err)
			}
			// 4. Manual & idle RollupSessionChapter -> MUST fail closed with ErrNoActiveRoute!
			if _, err := eng.RollupSessionChapter(ctx, sess.ID, true); !errors.Is(err, store.ErrNoActiveRoute) {
				t.Fatalf("RollupSessionChapter(manual) err = %v, want ErrNoActiveRoute", err)
			}
			if _, err := eng.rollupSessionChapterLimited(ctx, sess.ID, false, len(beforeTurns), true); !errors.Is(err, store.ErrNoActiveRoute) {
				t.Fatalf("rollupSessionChapterLimited(idle) err = %v, want ErrNoActiveRoute", err)
			}
			// 5. CatchupScope -> MUST be empty under empty active selection!
			if _, _, scope := eng.CatchupScope(ctx, sess.ID); scope != "" {
				t.Fatalf("CatchupScope under empty selection = %q, want empty", scope)
			}

			afterBlockedTurns, _ := st.ListTurns(ctx, sess.ID)
			if len(afterBlockedTurns) != len(beforeTurns) {
				t.Fatalf("turns mutated under empty selection: before=%d after=%d", len(beforeTurns), len(afterBlockedTurns))
			}
			if packetsA.Load() != 0 || packetsB.Load() != 0 || piPackets.Load() != 0 {
				t.Fatalf("unexpected outbound packets under empty selection: A=%d B=%d pi=%d", packetsA.Load(), packetsB.Load(), piPackets.Load())
			}

			// 6. Operator explicitly re-selects A -> outbound send succeeds (1 pkt to A, +1 commit).
			selA2, err := st.SelectRoute(ctx, store.SelectRouteInput{
				ConfigVersion: delB.ConfigVersion,
				RouteID:       rA.RouteID,
				ModelID:       "same-model",
			})
			if err != nil {
				t.Fatalf("re-select A: %v", err)
			}
			if runtimeMode == "pi_rpc" {
				writeManagedV2(t, dataDir, selA2.ConfigVersion, []store.ProviderRouteView{rA}, map[string]string{rA.RouteID: "sk-empty-sel-a"})
			}
			if err := eng.RunTurn(ctx, sess.ID, oldWindowModelA, false, func(StreamEvent) {}); err != nil {
				t.Fatalf("RunTurn after re-selecting A failed: %v", err)
			}
			afterRecoverTurns, _ := st.ListTurns(ctx, sess.ID)
			if len(afterRecoverTurns) != len(beforeTurns)+1 {
				t.Fatalf("turns after re-select A = %d, want %d", len(afterRecoverTurns), len(beforeTurns)+1)
			}
			if runtimeMode == "direct" {
				if packetsA.Load() != 1 || packetsB.Load() != 0 {
					t.Fatalf("direct recovery packets A=%d B=%d, want 1/0", packetsA.Load(), packetsB.Load())
				}
				if got, _ := lastAuthA.Load().(string); got != "Bearer sk-empty-sel-a" {
					t.Fatalf("direct recovery auth = %q, want Bearer sk-empty-sel-a", got)
				}
			} else {
				if piPackets.Load() != 1 || packetsB.Load() != 0 {
					t.Fatalf("pi_rpc recovery packets pi=%d B=%d, want 1/0", piPackets.Load(), packetsB.Load())
				}
			}
		})
	}
}

// TestEmptySelectionBlocksExplicitSummaryAcrossPaths verifies §2.2.1 (lines 165, 170):
// When primary selection is empty (activeSelection.routeId == "") after deleting primary
// route B, an explicit independent summary route (summary_status == "explicit" -> A) MUST:
//  1. Work normally in the control case (primary B != explicit summary A) hitting A (not B).
//  2. Fail closed with ErrNoActiveRoute, 0 outbound packets, and 0 new chapters across manual
//     rollup, idle rollup, dispatchArchive, and CatchupScope — both immediately after delete
//     AND after restart (fresh store + engine).
//  3. Preserve summary_status == "explicit" and its target (A, sum-model-a) intact without
//     clearing or mutating to follow_active.
//  4. Recover immediately once a primary route is explicitly re-selected.
func TestEmptySelectionBlocksExplicitSummaryAcrossPaths(t *testing.T) {
	ctx := context.Background()

	writeManagedV2 := func(t *testing.T, dataDir string, cfgVer int64, routes []store.ProviderRouteView, secrets map[string]string) {
		t.Helper()
		piDir := filepath.Join(dataDir, "pi")
		if err := os.MkdirAll(piDir, 0o755); err != nil {
			t.Fatalf("mkdir pi: %v", err)
		}
		providers := map[string]any{}
		authDoc := map[string]any{}
		for _, r := range routes {
			pKey := "pt-rt-" + r.RouteID
			sec := secrets[r.RouteID]
			providers[pKey] = map[string]any{
				"api":     r.API,
				"baseUrl": r.BaseURL,
				"apiKey":  sec,
				"models":  []map[string]any{{"id": r.DefaultModel}},
			}
			authDoc[pKey] = map[string]any{"type": "api_key", "key": sec}
		}
		modelsRaw, _ := json.Marshal(map[string]any{"providers": providers})
		authRaw, _ := json.Marshal(authDoc)
		if err := os.WriteFile(filepath.Join(piDir, "models.json"), modelsRaw, 0o600); err != nil {
			t.Fatalf("write models.json: %v", err)
		}
		if err := os.WriteFile(filepath.Join(piDir, "auth.json"), authRaw, 0o600); err != nil {
			t.Fatalf("write auth.json: %v", err)
		}
		mSum := sha256.Sum256(modelsRaw)
		aSum := sha256.Sum256(authRaw)
		markerRaw := []byte(fmt.Sprintf(`{"version":2,"managed":true,"configVersion":%d,"sha256":"%x","modelsSha256":"%x","credentialProjectionSha256":"%x"}`,
			cfgVer, mSum, mSum, aSum))
		if err := os.WriteFile(filepath.Join(dataDir, "pi-models-managed.json"), markerRaw, 0o600); err != nil {
			t.Fatalf("write marker: %v", err)
		}
	}

	for _, runtimeMode := range []string{"direct", "pi_rpc"} {
		t.Run(runtimeMode, func(t *testing.T) {
			var packetsA, packetsB atomic.Int32
			var lastAuthA atomic.Value
			srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				packetsA.Add(1)
				lastAuthA.Store(r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"<chapter_card><title>Summary A</title><summary>Rolled up by A</summary><state>ok</state><hooks>none</hooks></chapter_card>\"}}]}\n\ndata: [DONE]\n\n")
			}))
			defer srvA.Close()
			srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				packetsB.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"<chapter_card><title>Summary B</title><summary>Rolled up by B</summary><state>ok</state><hooks>none</hooks></chapter_card>\"}}]}\n\ndata: [DONE]\n\n")
			}))
			defer srvB.Close()

			dir := t.TempDir()
			dbPath := filepath.Join(dir, "explicit_summary_empty_sel.db")
			dataDir := filepath.Join(dir, "data")
			if err := os.MkdirAll(dataDir, 0o755); err != nil {
				t.Fatalf("mkdir dataDir: %v", err)
			}
			cardPath := filepath.Join(dir, "p1_card.json")
			cardJSON := `{"spec":"chara_card_v2","spec_version":"2.0","data":{"name":"P1 Tester","description":"Synthetic test card","first_mes":"Hello traveler"}}`
			if err := os.WriteFile(cardPath, []byte(cardJSON), 0o600); err != nil {
				t.Fatalf("write synthetic card: %v", err)
			}

			openEnv := func(piPackets *atomic.Int32, lastPiModel *atomic.Value) (*store.Store, *Engine) {
				st, err := store.Open(dbPath)
				if err != nil {
					t.Fatalf("store.Open: %v", err)
				}
				eng := NewEngine(st)
				eng.SetAllowLoopbackUpstream(true)
				eng.SetDataDir(dataDir)
				if runtimeMode == "pi_rpc" {
					fake := pirpc.NewFakeRuntime()
					fake.RunTurnFn = func(runCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
						if req.Callbacks.PreSendBudget != nil {
							if err := req.Callbacks.PreSendBudget(pirpc.PreSendBudgetInfo{Turn: 1, Attempt: 1, Bytes: 64, Reply: 32}); err != nil {
								return pirpc.TurnResult{}, err
							}
						}
						piPackets.Add(1)
						lastPiModel.Store(req.Model)
						return pirpc.TurnResult{
							FinalText:   "<chapter_card><title>Pi Summary A</title><summary>Pi rolled up by A</summary><state>ok</state><hooks>none</hooks></chapter_card>",
							ActiveModel: req.Model,
						}, nil
					}
					eng.SetRuntime(fake)
				}
				return st, eng
			}

			var piPackets atomic.Int32
			var lastPiModel atomic.Value
			st, eng := openEnv(&piPackets, &lastPiModel)

			if err := st.UpsertCardSummaries(ctx, []card.CardSummary{{
				ID:       "p1-card",
				Name:     "P1 Tester",
				FilePath: cardPath,
			}}); err != nil {
				t.Fatalf("UpsertCardSummaries: %v", err)
			}
			sess, err := st.CreateSession(ctx, "sess-p1-expsum", "p1-card", "Explicit Summary Session", "Hello traveler", `{"hp":10}`)
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			// Seed 16 turns so control rollup + post-recovery rollup can each archive a 4-turn chunk.
			for i := 0; i < 16; i++ {
				role := "user"
				if i%2 == 1 {
					role = "assistant"
				}
				if _, err := st.AppendTurn(ctx, sess.ID, role, fmt.Sprintf("turn-%d story event for summary", i), "{}"); err != nil {
					t.Fatalf("AppendTurn: %v", err)
				}
			}

			rs0, _ := st.GetRoutesState(ctx)
			rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
				ConfigVersion: rs0.ConfigVersion,
				DisplayName:   "ExplicitSummary A",
				Kind:          "custom",
				API:           "openai-completions",
				BaseURL:       srvA.URL + "/v1",
				AuthMode:      store.AuthModeRequired,
				DefaultModel:  "sum-model-a",
				APIKey:        "sk-exp-sum-a",
			})
			if err != nil {
				t.Fatalf("CreateRoute A: %v", err)
			}
			rB, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
				ConfigVersion: cfgVer,
				DisplayName:   "ExplicitSummary B",
				Kind:          "custom",
				API:           "openai-completions",
				BaseURL:       srvB.URL + "/v1",
				AuthMode:      store.AuthModeRequired,
				DefaultModel:  "main-model-b",
				APIKey:        "sk-exp-sum-b",
			})
			if err != nil {
				t.Fatalf("CreateRoute B: %v", err)
			}

			// Select B as primary and explicitly configure A as summary route.
			selState, err := st.SelectRoute(ctx, store.SelectRouteInput{
				ConfigVersion:  cfgVer,
				RouteID:        rB.RouteID,
				ModelID:        "main-model-b",
				SummaryMode:    store.SummaryStatusExplicit,
				SummaryRouteID: rA.RouteID,
				SummaryModelID: "sum-model-a",
			})
			if err != nil {
				t.Fatalf("SelectRoute B + explicit summary A: %v", err)
			}

			cfg := store.DefaultAppSettings()
			cfg.RuntimeMode = runtimeMode
			cfg.DefaultModel = "main-model-b"
			cfg.BaseURL = srvB.URL + "/v1"
			cfg.APIKey = "sk-legacy-unused"
			cfg.MagicContextEnabled = true
			cfg.IdleRollupEnabled = true
			cfg.HotWindowTurns = 6
			cfg.RollupChunkTurns = 4
			cfg.ContextWindow = 32768
			if _, err := st.SaveSettings(ctx, cfg); err != nil {
				t.Fatalf("SaveSettings: %v", err)
			}
			if runtimeMode == "pi_rpc" {
				writeManagedV2(t, dataDir, selState.ConfigVersion, []store.ProviderRouteView{rA, rB}, map[string]string{
					rA.RouteID: "sk-exp-sum-a",
					rB.RouteID: "sk-exp-sum-b",
				})
			}

			// 1. Normal control: primary B != explicit summary A -> rollup hits A (not B) and inserts +1 chapter.
			chCtrl, err := eng.RollupSessionChapter(ctx, sess.ID, true)
			if err != nil || chCtrl == nil {
				t.Fatalf("control RollupSessionChapter failed: ch=%v err=%v", chCtrl, err)
			}
			chaptersAfterCtrl, _ := st.ListSessionChapters(ctx, sess.ID)
			if len(chaptersAfterCtrl) != 1 {
				t.Fatalf("chapters after control = %d, want 1", len(chaptersAfterCtrl))
			}
			if runtimeMode == "direct" {
				if packetsA.Load() != 1 || packetsB.Load() != 0 {
					t.Fatalf("control direct packets A=%d B=%d, want 1/0", packetsA.Load(), packetsB.Load())
				}
				if got, _ := lastAuthA.Load().(string); got != "Bearer sk-exp-sum-a" {
					t.Fatalf("control direct auth = %q, want Bearer sk-exp-sum-a", got)
				}
			} else {
				if piPackets.Load() != 1 || packetsB.Load() != 0 {
					t.Fatalf("control pi_rpc packets pi=%d B=%d, want 1/0", piPackets.Load(), packetsB.Load())
				}
				wantModel := "pt-rt-" + rA.RouteID + "/sum-model-a"
				if got, _ := lastPiModel.Load().(string); got != wantModel {
					t.Fatalf("control pi_rpc model = %q, want %q", got, wantModel)
				}
			}

			// 2. Delete primary B -> activeSelection becomes empty while explicit summary A MUST remain intact.
			delB, err := st.DeleteRoute(ctx, rB.RouteID, rB.Version)
			if err != nil {
				t.Fatalf("DeleteRoute B: %v", err)
			}
			if delB.ActiveSelection.RouteID != "" || delB.ActiveSelection.ModelID != "" {
				t.Fatalf("expected empty activeSelection after deleting B, got %+v", delB.ActiveSelection)
			}
			if delB.ActiveSelection.SummaryStatus != store.SummaryStatusExplicit ||
				delB.ActiveSelection.SummaryRouteID != rA.RouteID ||
				delB.ActiveSelection.SummaryModelID != "sum-model-a" {
				t.Fatalf("explicit summary config mutated on deleting B: %+v", delB.ActiveSelection)
			}
			if runtimeMode == "pi_rpc" {
				writeManagedV2(t, dataDir, delB.ConfigVersion, []store.ProviderRouteView{rA}, map[string]string{
					rA.RouteID: "sk-exp-sum-a",
				})
			}

			assertBlocked := func(phase string, curStore *store.Store, curEng *Engine) {
				t.Helper()
				baseA, baseB, basePi := packetsA.Load(), packetsB.Load(), piPackets.Load()
				allTurns, _ := curStore.ListTurns(ctx, sess.ID)
				if _, err := curStore.ResolveSummaryTarget(ctx); !errors.Is(err, store.ErrNoActiveRoute) {
					t.Fatalf("%s: ResolveSummaryTarget err = %v, want ErrNoActiveRoute", phase, err)
				}
				if _, err := curEng.RollupSessionChapter(ctx, sess.ID, true); !errors.Is(err, store.ErrNoActiveRoute) {
					t.Fatalf("%s: RollupSessionChapter(manual) err = %v, want ErrNoActiveRoute", phase, err)
				}
				if _, err := curEng.rollupSessionChapterLimited(ctx, sess.ID, false, len(allTurns), true); !errors.Is(err, store.ErrNoActiveRoute) {
					t.Fatalf("%s: rollupSessionChapterLimited(idle) err = %v, want ErrNoActiveRoute", phase, err)
				}
				if _, err := curEng.dispatchArchive(ctx, store.CatchupCharge{SessionID: sess.ID}, "sys", "user"); !errors.Is(err, store.ErrNoActiveRoute) {
					t.Fatalf("%s: dispatchArchive err = %v, want ErrNoActiveRoute", phase, err)
				}
				if _, _, scope := curEng.CatchupScope(ctx, sess.ID); scope != "" {
					t.Fatalf("%s: CatchupScope = %q, want empty", phase, scope)
				}
				if packetsA.Load() != baseA || packetsB.Load() != baseB || piPackets.Load() != basePi {
					t.Fatalf("%s: unexpected outbound packets delta A=%d B=%d pi=%d",
						phase, packetsA.Load()-baseA, packetsB.Load()-baseB, piPackets.Load()-basePi)
				}
				chs, _ := curStore.ListSessionChapters(ctx, sess.ID)
				if len(chs) != 1 {
					t.Fatalf("%s: chapters = %d, want 1 (0 new chapters)", phase, len(chs))
				}
				rsNow, err := curStore.GetRoutesState(ctx)
				if err != nil {
					t.Fatalf("%s: GetRoutesState: %v", phase, err)
				}
				if rsNow.ActiveSelection.RouteID != "" ||
					rsNow.ActiveSelection.SummaryStatus != store.SummaryStatusExplicit ||
					rsNow.ActiveSelection.SummaryRouteID != rA.RouteID ||
					rsNow.ActiveSelection.SummaryModelID != "sum-model-a" {
					t.Fatalf("%s: selection/explicit summary unexpectedly changed: %+v", phase, rsNow.ActiveSelection)
				}
			}

			// 3. Immediately after delete -> all summary/archive paths fail closed.
			assertBlocked("after-delete", st, eng)

			// 4. Simulated restart (reopen DB + fresh Engine) -> still fails closed with explicit summary intact.
			if err := st.Close(); err != nil {
				t.Fatalf("close store before restart: %v", err)
			}
			st2, eng2 := openEnv(&piPackets, &lastPiModel)
			defer func() { _ = st2.Close() }()
			assertBlocked("after-restart", st2, eng2)

			// 5. Operator explicitly re-selects A as primary (omitting SummaryMode) ->
			//    explicit summary config remains intact and rollup immediately recovers.
			rsBeforeRec, _ := st2.GetRoutesState(ctx)
			selRec, err := st2.SelectRoute(ctx, store.SelectRouteInput{
				ConfigVersion: rsBeforeRec.ConfigVersion,
				RouteID:       rA.RouteID,
				ModelID:       "sum-model-a",
			})
			if err != nil {
				t.Fatalf("re-select A: %v", err)
			}
			if selRec.ActiveSelection.SummaryStatus != store.SummaryStatusExplicit ||
				selRec.ActiveSelection.SummaryRouteID != rA.RouteID ||
				selRec.ActiveSelection.SummaryModelID != "sum-model-a" {
				t.Fatalf("explicit summary config lost on re-selecting primary: %+v", selRec.ActiveSelection)
			}
			if runtimeMode == "pi_rpc" {
				writeManagedV2(t, dataDir, selRec.ConfigVersion, []store.ProviderRouteView{rA}, map[string]string{
					rA.RouteID: "sk-exp-sum-a",
				})
			}

			baseA, baseB, basePi := packetsA.Load(), packetsB.Load(), piPackets.Load()
			chRec, err := eng2.RollupSessionChapter(ctx, sess.ID, true)
			if err != nil || chRec == nil {
				t.Fatalf("post-recovery RollupSessionChapter failed: ch=%v err=%v", chRec, err)
			}
			chsFinal, _ := st2.ListSessionChapters(ctx, sess.ID)
			if len(chsFinal) != 2 {
				t.Fatalf("chapters after recovery = %d, want 2 (+1)", len(chsFinal))
			}
			if runtimeMode == "direct" {
				if packetsA.Load()-baseA != 1 || packetsB.Load()-baseB != 0 {
					t.Fatalf("recovery direct packets delta A=%d B=%d, want 1/0", packetsA.Load()-baseA, packetsB.Load()-baseB)
				}
			} else {
				if piPackets.Load()-basePi != 1 || packetsB.Load()-baseB != 0 {
					t.Fatalf("recovery pi_rpc packets delta pi=%d B=%d, want 1/0", piPackets.Load()-basePi, packetsB.Load()-baseB)
				}
			}
		})
	}
}

// TestMidTurnEmptyPrimarySelectionBlocksCrossRouteContinuationAcrossPaths verifies the
// §2.2.1 + §4.3 per-packet shared outbound gate across BOTH Direct and Pi RPC:
//   1. delete_primary_b: B active, old window calls A -> A receives pkt 1 -> DELETE B
//      clears activeSelection -> release tool call -> 0 continuation pkts (A=1, B=0),
//      ErrNoActiveRoute, +0 assistant turns, uncommitted state rolled back, and
//      re-selecting A does NOT resurrect the invalidated turn.
//   2. control_no_delete: B active, old window calls A -> no delete -> A=2 (pkt 2 has
//      tool result), B=0, +1 assistant turn (cross-route target stays A, not forced to B).
//   3. control_delete_target_a: B active, old window calls A -> DELETE A mid-turn ->
//      A=1, B=0, +0 assistant turns, ErrRouteNotFound.
//   4. control_delete_unrelated_b: A active, call A -> DELETE unrelated B mid-turn ->
//      A=2, B=0, +1 assistant turn.
//   5. direct_protocol_retry: B active, old window calls A -> pkt 1 returns /v1/responses
//      hint while DELETE B clears activeSelection -> protocol retry blocked with
//      ErrNoActiveRoute, A=1, B=0, +0 assistant turns.
func TestMidTurnEmptyPrimarySelectionBlocksCrossRouteContinuationAcrossPaths(t *testing.T) {
	ctx := context.Background()

	scenarios := []string{
		"delete_primary_b",
		"control_no_delete",
		"control_delete_target_a",
		"control_delete_unrelated_b",
	}

	for _, runtimeMode := range []string{"direct", "pi_rpc"} {
		for _, scenario := range scenarios {
			t.Run(runtimeMode+"/"+scenario, func(t *testing.T) {
				st, eng, sess := newAgentRouteTestEnv(t)

				var packetsA, packetsB atomic.Int32
				var pkt2HasToolResult atomic.Bool
				var pktsAtDelete atomic.Int32
				var midTurnHook func()

				srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					n := packetsA.Add(1)
					if r.Header.Get("Authorization") != "Bearer sk-midturn-empty-a" {
						http.Error(w, "wrong key on A", http.StatusUnauthorized)
						return
					}
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					hasTool := false
					if rawMsgs, ok := body["messages"].([]any); ok {
						for _, m := range rawMsgs {
							if mm, ok := m.(map[string]any); ok && mm["role"] == "tool" {
								hasTool = true
								break
							}
						}
					}
					if n >= 2 && hasTool {
						pkt2HasToolResult.Store(true)
					}
					w.Header().Set("Content-Type", "text/event-stream")
					if n == 1 {
						if midTurnHook != nil {
							midTurnHook()
						}
						fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_mid_1\",\"type\":\"function\",\"function\":{\"name\":\"update_vars\",\"arguments\":\"{\\\"ops\\\":[{\\\"op\\\":\\\"set\\\",\\\"path\\\":\\\"hp\\\",\\\"value\\\":99}]}\"}}]},\"finish_reason\":null}]}\n\n")
						fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
						fmt.Fprint(w, "data: [DONE]\n\n")
						return
					}
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"route A final reply\"},\"finish_reason\":null}]}\n\n")
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
					fmt.Fprint(w, "data: [DONE]\n\n")
				}))
				defer srvA.Close()

				srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					packetsB.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"route B reply\"},\"finish_reason\":null}]}\n\n")
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
					fmt.Fprint(w, "data: [DONE]\n\n")
				}))
				defer srvB.Close()

				rs0, err := st.GetRoutesState(ctx)
				if err != nil {
					t.Fatalf("GetRoutesState: %v", err)
				}
				rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
					ConfigVersion: rs0.ConfigVersion,
					DisplayName:   "SameModel A",
					Kind:          "custom",
					API:           "openai-completions",
					BaseURL:       srvA.URL + "/v1",
					AuthMode:      store.AuthModeRequired,
					DefaultModel:  "shared-model",
					APIKey:        "sk-midturn-empty-a",
				})
				if err != nil {
					t.Fatalf("CreateRoute A: %v", err)
				}
				rB, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
					ConfigVersion: cfgVer,
					DisplayName:   "SameModel B",
					Kind:          "custom",
					API:           "openai-completions",
					BaseURL:       srvB.URL + "/v1",
					AuthMode:      store.AuthModeRequired,
					DefaultModel:  "shared-model",
					APIKey:        "sk-midturn-empty-b",
				})
				if err != nil {
					t.Fatalf("CreateRoute B: %v", err)
				}

				primaryRouteID := rB.RouteID
				if scenario == "control_delete_unrelated_b" {
					primaryRouteID = rA.RouteID
				}
				selRes, err := st.SelectRoute(ctx, store.SelectRouteInput{
					ConfigVersion: cfgVer,
					RouteID:       primaryRouteID,
					ModelID:       "shared-model",
				})
				if err != nil {
					t.Fatalf("SelectRoute: %v", err)
				}
				_ = selRes

				cfg := store.DefaultAppSettings()
				cfg.RuntimeMode = runtimeMode
				cfg.BaseURL = srvB.URL + "/v1"
				cfg.APIKey = "sk-midturn-empty-b"
				cfg.DefaultModel = "shared-model"
				if _, err := st.SaveSettings(ctx, cfg); err != nil {
					t.Fatalf("SaveSettings: %v", err)
				}

				oldWindowModelA := formatManagedPiRouteModel(rA.RouteID, "shared-model")

				midTurnHook = func() {
					switch scenario {
					case "delete_primary_b":
						del, dErr := st.DeleteRoute(ctx, rB.RouteID, rB.Version)
						if dErr != nil {
							t.Errorf("DeleteRoute B: %v", dErr)
							return
						}
						if del.ActiveSelection.RouteID != "" {
							t.Errorf("expected empty activeSelection after deleting B, got %+v", del.ActiveSelection)
						}
						pktsAtDelete.Store(packetsA.Load())
					case "control_delete_target_a":
						if _, dErr := st.DeleteRoute(ctx, rA.RouteID, rA.Version); dErr != nil {
							t.Errorf("DeleteRoute A: %v", dErr)
							return
						}
						pktsAtDelete.Store(packetsA.Load())
					case "control_delete_unrelated_b":
						if _, dErr := st.DeleteRoute(ctx, rB.RouteID, rB.Version); dErr != nil {
							t.Errorf("DeleteRoute unrelated B: %v", dErr)
							return
						}
						pktsAtDelete.Store(packetsA.Load())
					}
				}

				if runtimeMode == "pi_rpc" {
					fake := pirpc.NewFakeRuntime()
					fake.RunTurnFn = func(runCtx context.Context, req pirpc.TurnRequest) (pirpc.TurnResult, error) {
						if req.Model != oldWindowModelA {
							return pirpc.TurnResult{}, fmt.Errorf("unexpected Pi model %q, want %q", req.Model, oldWindowModelA)
						}
						if req.Callbacks.PreSendBudget == nil {
							return pirpc.TurnResult{}, errors.New("expected PreSendBudget gate")
						}
						// Packet 1
						if err := req.Callbacks.PreSendBudget(pirpc.PreSendBudgetInfo{Turn: 1, Attempt: 1, Bytes: 120, Reply: 64}); err != nil {
							return pirpc.TurnResult{}, err
						}
						packetsA.Add(1)
						// Perform mid-turn delete BEFORE returning tool call
						if midTurnHook != nil {
							midTurnHook()
						}
						// Tool continuation Packet 2 MUST re-verify via PreSendBudget
						if err := req.Callbacks.PreSendBudget(pirpc.PreSendBudgetInfo{Turn: 1, Attempt: 2, Bytes: 240, Reply: 64, Tools: true}); err != nil {
							if scenario == "delete_primary_b" {
								// Re-selecting A MUST NOT resurrect the invalidated old turn!
								rsNow, _ := st.GetRoutesState(ctx)
								_, _ = st.SelectRoute(ctx, store.SelectRouteInput{
									ConfigVersion: rsNow.ConfigVersion,
									RouteID:       rA.RouteID,
									ModelID:       "shared-model",
								})
								if retryErr := req.Callbacks.PreSendBudget(pirpc.PreSendBudgetInfo{Turn: 1, Attempt: 3, Bytes: 260, Reply: 64}); !errors.Is(retryErr, store.ErrNoActiveRoute) {
									return pirpc.TurnResult{}, fmt.Errorf("old turn resurrected after re-selecting A: retryErr=%v", retryErr)
								}
							}
							return pirpc.TurnResult{}, err
						}
						packetsA.Add(1)
						pkt2HasToolResult.Store(true)
						if req.Callbacks.OnTextDelta != nil {
							req.Callbacks.OnTextDelta("pi route A final reply")
						}
						return pirpc.TurnResult{FinalText: "pi route A final reply", ActiveModel: req.Model}, nil
					}
					eng.SetRuntime(fake)
				}

				beforeTurns, _ := st.ListTurns(ctx, sess.ID)
				beforeSess, _ := st.GetSession(ctx, sess.ID)
				runErr := eng.RunTurn(ctx, sess.ID, oldWindowModelA, false, func(StreamEvent) {})
				afterTurns, _ := st.ListTurns(ctx, sess.ID)
				afterSess, _ := st.GetSession(ctx, sess.ID)

				switch scenario {
				case "delete_primary_b":
					if !errors.Is(runErr, store.ErrNoActiveRoute) {
						t.Fatalf("delete_primary_b err = %v, want ErrNoActiveRoute", runErr)
					}
					if pktsAtDelete.Load() != 1 || packetsA.Load() != 1 || packetsB.Load() != 0 {
						t.Fatalf("delete_primary_b packets: atDelete=%d A=%d B=%d, want 1/1/0", pktsAtDelete.Load(), packetsA.Load(), packetsB.Load())
					}
					if pkt2HasToolResult.Load() {
						t.Fatalf("delete_primary_b unexpectedly sent packet 2 with tool result")
					}
					if len(afterTurns) != len(beforeTurns) {
						t.Fatalf("delete_primary_b committed assistant turn: before=%d after=%d", len(beforeTurns), len(afterTurns))
					}
					if afterSess.VarsJSON != beforeSess.VarsJSON {
						t.Fatalf("delete_primary_b leaked uncommitted vars: before=%s after=%s", beforeSess.VarsJSON, afterSess.VarsJSON)
					}
					// For Direct mode, verify sticky turnOutboundGuard cannot be resurrected by re-selecting A.
					if runtimeMode == "direct" {
						snapA := &store.OutboundRouteSnapshot{
							RouteID:           rA.RouteID,
							CredentialRef:     rA.CredentialRef,
							CredentialVersion: rA.CredentialVersion,
						}
						g := newTurnOutboundGuard(eng, snapA, oldWindowModelA, true)
						if gErr := g.Verify(ctx, &cfg); !errors.Is(gErr, store.ErrNoActiveRoute) {
							t.Fatalf("guard under empty selection = %v, want ErrNoActiveRoute", gErr)
						}
						rsNow, _ := st.GetRoutesState(ctx)
						if _, sErr := st.SelectRoute(ctx, store.SelectRouteInput{
							ConfigVersion: rsNow.ConfigVersion,
							RouteID:       rA.RouteID,
							ModelID:       "shared-model",
						}); sErr != nil {
							t.Fatalf("re-select A: %v", sErr)
						}
						if gErr2 := g.Verify(ctx, &cfg); !errors.Is(gErr2, store.ErrNoActiveRoute) {
							t.Fatalf("latched guard resurrected after re-selecting A: err=%v, want ErrNoActiveRoute", gErr2)
						}
					}
				case "control_no_delete":
					if runErr != nil {
						t.Fatalf("control_no_delete err = %v, want nil", runErr)
					}
					if packetsA.Load() != 2 || packetsB.Load() != 0 || !pkt2HasToolResult.Load() {
						t.Fatalf("control_no_delete packets A=%d B=%d toolResult=%v, want 2/0/true", packetsA.Load(), packetsB.Load(), pkt2HasToolResult.Load())
					}
					if len(afterTurns)-len(beforeTurns) != 1 {
						t.Fatalf("control_no_delete assistant delta = %d, want 1", len(afterTurns)-len(beforeTurns))
					}
				case "control_delete_target_a":
					if !errors.Is(runErr, store.ErrRouteNotFound) {
						t.Fatalf("control_delete_target_a err = %v, want ErrRouteNotFound", runErr)
					}
					if pktsAtDelete.Load() != 1 || packetsA.Load() != 1 || packetsB.Load() != 0 {
						t.Fatalf("control_delete_target_a packets: atDelete=%d A=%d B=%d, want 1/1/0", pktsAtDelete.Load(), packetsA.Load(), packetsB.Load())
					}
					if len(afterTurns) != len(beforeTurns) {
						t.Fatalf("control_delete_target_a committed assistant turn: before=%d after=%d", len(beforeTurns), len(afterTurns))
					}
				case "control_delete_unrelated_b":
					if runErr != nil {
						t.Fatalf("control_delete_unrelated_b err = %v, want nil", runErr)
					}
					if pktsAtDelete.Load() != 1 || packetsA.Load() != 2 || packetsB.Load() != 0 {
						t.Fatalf("control_delete_unrelated_b packets: atDelete=%d A=%d B=%d, want 1/2/0", pktsAtDelete.Load(), packetsA.Load(), packetsB.Load())
					}
					if len(afterTurns)-len(beforeTurns) != 1 {
						t.Fatalf("control_delete_unrelated_b assistant delta = %d, want 1", len(afterTurns)-len(beforeTurns))
					}
				}
			})
		}
	}

	// Extra Direct protocol retry regression: packet 1 triggers /v1/responses fallback while
	// active route B is deleted -> fallback retry MUST fail closed with ErrNoActiveRoute and 0 extra packets.
	t.Run("direct/protocol_retry_blocked_after_empty_selection", func(t *testing.T) {
		st, eng, sess := newAgentRouteTestEnv(t)
		var packetsA, packetsB atomic.Int32
		var deleteB func()
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := packetsA.Add(1)
			if n == 1 {
				if deleteB != nil {
					deleteB()
				}
				http.Error(w, `{"error":{"message":"please use /v1/responses endpoint"}}`, http.StatusBadRequest)
				return
			}
			http.Error(w, "protocol retry must never be sent after empty selection", http.StatusInternalServerError)
		}))
		defer srvA.Close()
		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			packetsB.Add(1)
			http.Error(w, "unexpected B", http.StatusInternalServerError)
		}))
		defer srvB.Close()

		rs0, _ := st.GetRoutesState(ctx)
		rA, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: rs0.ConfigVersion,
			DisplayName:   "Retry A",
			Kind:          "custom",
			API:           "openai-completions",
			BaseURL:       srvA.URL + "/v1",
			AuthMode:      store.AuthModeRequired,
			DefaultModel:  "shared-model",
			APIKey:        "sk-retry-a",
		})
		if err != nil {
			t.Fatalf("CreateRoute A: %v", err)
		}
		rB, cfgVer, err := st.CreateRoute(ctx, store.CreateRouteInput{
			ConfigVersion: cfgVer,
			DisplayName:   "Retry B",
			Kind:          "custom",
			API:           "openai-completions",
			BaseURL:       srvB.URL + "/v1",
			AuthMode:      store.AuthModeRequired,
			DefaultModel:  "shared-model",
			APIKey:        "sk-retry-b",
		})
		if err != nil {
			t.Fatalf("CreateRoute B: %v", err)
		}
		if _, err := st.SelectRoute(ctx, store.SelectRouteInput{
			ConfigVersion: cfgVer,
			RouteID:       rB.RouteID,
			ModelID:       "shared-model",
		}); err != nil {
			t.Fatalf("SelectRoute B: %v", err)
		}
		cfg := store.DefaultAppSettings()
		cfg.RuntimeMode = "direct"
		cfg.BaseURL = srvB.URL + "/v1"
		cfg.APIKey = "sk-retry-b"
		cfg.DefaultModel = "shared-model"
		if _, err := st.SaveSettings(ctx, cfg); err != nil {
			t.Fatalf("SaveSettings: %v", err)
		}
		deleteB = func() {
			if _, dErr := st.DeleteRoute(ctx, rB.RouteID, rB.Version); dErr != nil {
				t.Errorf("DeleteRoute B: %v", dErr)
			}
		}
		beforeTurns, _ := st.ListTurns(ctx, sess.ID)
		runErr := eng.RunTurn(ctx, sess.ID, formatManagedPiRouteModel(rA.RouteID, "shared-model"), false, func(StreamEvent) {})
		afterTurns, _ := st.ListTurns(ctx, sess.ID)
		if !errors.Is(runErr, store.ErrNoActiveRoute) {
			t.Fatalf("protocol retry err = %v, want ErrNoActiveRoute", runErr)
		}
		if packetsA.Load() != 1 || packetsB.Load() != 0 {
			t.Fatalf("protocol retry packets A=%d B=%d, want 1/0", packetsA.Load(), packetsB.Load())
		}
		if len(afterTurns) != len(beforeTurns) {
			t.Fatalf("protocol retry committed assistant turn: before=%d after=%d", len(beforeTurns), len(afterTurns))
		}
	})
}


