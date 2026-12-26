package agent

import (
	"context"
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

	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestArchiveTextCost(t *testing.T) {
	for text, want := range map[string]int{"abc": 1, "abcd": 2, "界面": 2, "界面!": 3, "\"\"": 2, "<": 2} {
		if got := textCost(text); got != want {
			t.Errorf("cost(%q)=%d want %d", text, got, want)
		}
	}
}

func TestArchiveDispatchBoundary(t *testing.T) {
	for _, path := range []string{"openai", "gemini", "pi"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			dir := t.TempDir()
			db, err := store.Open(filepath.Join(dir, "fixture.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			const sid = "synthetic"
			if _, err = db.CreateSession(ctx, sid, "card", "fixture", "", "{}"); err != nil {
				t.Fatal(err)
			}
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				rows, e := db.ListUsage(ctx, sid, 10)
				if e != nil || len(rows) != 1 || rows[0].Status != "pending" {
					t.Error("missing pending before dispatch")
				}
				http.Error(w, "fixture", 400)
			}))
			defer srv.Close()
			eng := newLoopbackTestEngine(db)
			cfg := store.AppSettings{DefaultModel: "qa/qa-model", RuntimeMode: "direct", ProviderType: path, MagicContextEnabled: true, BaseURL: srv.URL + "/v1", APIKey: "sk-fixture"}
			if path == "pi" {
				if os.Getenv(pirpc.EnvPiRuntimeDir) == "" {
					t.Skip("isolated Pi unavailable")
				}
				cfg.ProviderType = "openai"
				cfg.RuntimeMode = "pi_rpc"
				data := filepath.Join(dir, "data")
				pi := filepath.Join(data, "pi")
				if err = os.MkdirAll(pi, 0700); err != nil {
					t.Fatal(err)
				}
				models := fmt.Sprintf(`{"providers":{"qa":{"baseUrl":%q,"api":"openai-completions","apiKey":"sk-fixture","models":[{"id":"qa-model","name":"QA"}]}}}`, cfg.BaseURL)
				if err = os.WriteFile(filepath.Join(pi, "models.json"), []byte(models), 0600); err != nil {
					t.Fatal(err)
				}
				client, err := pirpc.NewClient(data)
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				eng.SetPiClient(client)
			}
			for range 2 {
				cfg.ContextWindow = 8192
				if _, err = db.SaveSettings(ctx, cfg); err != nil {
					t.Fatal(err)
				}
			}
			_, proto, scope := eng.CatchupScope(ctx, sid)
			if scope == "" || path == "pi" && proto != "pi" {
				t.Fatal("no scope")
			}
			g := store.CatchupGrant{ID: "grant", SessionID: sid, Scope: scope, Epoch: 1, ExpiresAt: time.Now().Add(time.Minute).UnixMilli(), Calls: 2, BatchInput: 4096, BatchOutput: 256, TotalInput: 8192}
			if err = db.PutCatchupGrant(ctx, g); err != nil {
				t.Fatal(err)
			}
			c := store.CatchupCharge{GrantID: g.ID, SessionID: sid, Scope: scope, OperationID: "operation", RunID: "cu_local_1", Protocol: proto, Epoch: 1, BatchNo: 1, Tier: 2, Input: 4096, Output: 256}
			check := func(n int) {
				t.Helper()
				calls, input, e := db.CatchupBalance(ctx, g)
				rows, e2 := db.ListUsage(ctx, sid, 10)
				if e != nil || e2 != nil || int(requests.Load()) != n || calls != 2-n || input != 8192-n*c.Input || len(rows) != n || n == 1 && rows[0].Status != "error" {
					t.Fatalf("want sent=%d, got %d calls left=%d input left=%d usage=%d err=%v/%v", n, requests.Load(), calls, input, len(rows), e, e2)
				}
			}
			uncapped := c
			uncapped.Output = 0
			if _, err := eng.dispatchArchive(ctx, uncapped, "summary", "short"); err == nil {
				t.Fatal("accepted an uncapped archive")
			}
			check(0)
			if err := db.ReserveCatchup(ctx, uncapped); err == nil {
				t.Fatal("uncapped reservation accepted")
			}
			check(0)
			// Oversized for this batch but well within the model window. No debit,
			// and the untouched batch identity must remain available for a real send.
			for i, prompt := range []string{strings.Repeat("界", 4500), "short", "replay"} {
				if _, err := eng.dispatchArchive(ctx, c, "summary", prompt); err == nil {
					t.Fatal("unexpected success")
				}
				check(min(i, 1))
			}
			// A configuration change while Pi is waiting invalidates the old scope.
			c.BatchNo++
			c.RunID = "cu_local_2"
			cfg.ContextWindow = 16384
			if _, err = db.SaveSettings(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			if eng.reserveArchive(context.WithValue(ctx, archiveChargeKey{}, c)) == nil {
				t.Fatal("accepted old scope")
			}
			rows, err := db.ListUsage(ctx, sid, 10)
			if err != nil || len(rows) != 1 || requests.Load() != 1 {
				t.Fatal("stale gate generated activity")
			}
			if _, _, err = db.CatchupBalance(ctx, g); !errors.Is(err, store.ErrCatchupDenied) {
				t.Fatal("old grant still active")
			}
		})
	}
}
