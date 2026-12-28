package webui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/pi-tavern/pi-tavern/internal/agent"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

// Only this desktop process can present a live approval. The durable DB owns
// the balance; a browser refresh must never refill it or replay a grant.
type catchupBook struct {
	mu      sync.Mutex
	entries map[string]*catchupEntry
}
type catchupEntry struct {
	config   string
	token    string
	approval agent.CatchupApproval
}
type catchupRequest struct {
	Action, SessionID, Scope                                         string
	Calls, BatchInput, BatchOutput, TotalInput, WallSeconds, Minutes int
	Tier2                                                            bool
}

func parseCatchupRequest(raw []byte) (q catchupRequest, ok bool) {
	fields, err := decodeEnvelope(raw, "tier2")
	if err != nil || !utf8.Valid(raw) || json.Unmarshal(raw, &q) != nil || q.SessionID == "" {
		return q, false
	}
	switch q.Action {
	case "status":
		return q, hasExactPaletteKeys(fields, "action", "sessionId")
	case "revoke":
		return q, q.Scope != "" && hasExactPaletteKeys(fields, "action", "sessionId", "scope")
	case "grant":
		if !hasExactPaletteKeys(fields, "action", "sessionId", "scope", "calls", "batchInput", "batchOutput", "totalInput", "wallSeconds", "minutes", "tier2") {
			return q, false
		}
		flag := string(fields["tier2"].(json.RawMessage))
		return q, (flag == "true" || flag == "false") && q.Scope != "" && q.Calls >= 1 && q.Calls <= 64 && q.BatchInput >= 256 && q.BatchInput <= 100000 && q.BatchOutput >= 128 && q.BatchOutput <= 2048 && q.TotalInput >= 256 && q.TotalInput <= 2000000 && q.WallSeconds >= 5 && q.WallSeconds <= 600 && q.Minutes >= 1 && q.Minutes <= 1440
	}
	return q, false
}
func (b *catchupBook) revokeAll(ctx context.Context, db *store.Store) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	revoked := false
	for sid, x := range b.entries {
		if x != nil && x.approval.Grant.ID != "" && db != nil {
			_ = db.RevokeCatchupGrant(ctx, sid, x.approval.Grant.ID)
			revoked = true
		}
		delete(b.entries, sid)
	}
	return revoked
}

func (b *catchupBook) serve(w http.ResponseWriter, r *http.Request, db *store.Store, e *agent.Engine, op *DesktopOperator) {
	fail := func(code int, s string) { writeJSON(w, code, map[string]any{"error": s}) }
	if !op.Allows(r) {
		fail(403, "denied")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	q, ok := parseCatchupRequest(raw)
	if err != nil || !ok {
		fail(400, "invalid_shape")
		return
	}
	status := b.apply(r.Context(), db, e, q)
	if status == nil {
		fail(409, "unavailable")
		return
	}
	writeJSON(w, 200, status)
}
func (b *catchupBook) apply(ctx context.Context, db *store.Store, e *agent.Engine, q catchupRequest) map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	sid := q.SessionID
	if b.entries == nil {
		b.entries = make(map[string]*catchupEntry)
	}
	x := b.entries[sid]
	cfg, proto, scope := e.CatchupScope(ctx, sid)
	if x != nil && (scope != x.config || q.Action == "revoke" && q.Scope == x.token) {
		if id := x.approval.Grant.ID; id != "" {
			if db.RevokeCatchupGrant(ctx, sid, id) != nil {
				return nil
			}
		}
		delete(b.entries, sid)
		x = nil
	} else if q.Action == "revoke" {
		return nil
	}
	if scope == "" {
		return nil
	}
	if x == nil {
		if q.Action == "grant" {
			return nil
		}
		token, err := newPageLeaseID('s')
		if err != nil {
			return nil
		}
		x = &catchupEntry{config: scope, token: token}
		b.entries[sid] = x
	}
	if q.Action == "grant" {
		if q.Scope != x.token {
			return nil
		}
		id, err := newPageLeaseID('c')
		if err != nil {
			return nil
		}
		if old := x.approval.Grant.ID; old != "" {
			if _, _, err := db.CatchupBalance(ctx, x.approval.Grant); errors.Is(err, store.ErrCatchupPending) || db.RevokeCatchupGrant(ctx, sid, old) != nil {
				return nil
			}
		}
		g := store.CatchupGrant{ID: id, SessionID: sid, Scope: scope, Epoch: time.Now().UnixMilli(), ExpiresAt: time.Now().Add(time.Duration(q.Minutes) * time.Minute).UnixMilli(), Calls: q.Calls, BatchInput: q.BatchInput, BatchOutput: q.BatchOutput, TotalInput: q.TotalInput}
		if db.PutCatchupGrant(ctx, g) != nil {
			return nil
		}
		x.approval = agent.CatchupApproval{Grant: g, Tier2: q.Tier2, Wall: time.Duration(q.WallSeconds) * time.Second}
		x.token = id
	}
	g := x.approval.Grant
	var balanceErr error
	calls, input := 0, 0
	if g.ID != "" {
		calls, input, balanceErr = db.CatchupBalance(ctx, g)
		if balanceErr != nil && !errors.Is(balanceErr, store.ErrCatchupDenied) {
			return nil
		}
	}
	return map[string]any{"ok": true, "scope": x.token, "pending": errors.Is(balanceErr, store.ErrCatchupPending), "active": calls > 0 && input > 0, "model": cfg.DefaultModel, "protocol": proto, "window": cfg.ContextWindow, "remainingCalls": calls, "remainingInput": input, "expiresAt": g.ExpiresAt}
}
func (b *catchupBook) lookup(sid, token string) (agent.CatchupApproval, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	x := b.entries[sid]
	if x == nil || token == "" || token != x.approval.Grant.ID {
		return agent.CatchupApproval{}, false
	}
	return x.approval, true
}
