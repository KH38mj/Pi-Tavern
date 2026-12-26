package webui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

// The single script host runs the enabled scripts as one principal. An iframe
// never gets the operator credential, grant identifier or binding handle.
func scriptSourceVersion(id string, scripts []card.TavernScript) string {
	for _, s := range scripts {
		if s.Enabled && strings.TrimSpace(s.Content) != "" {
			data, err := json.Marshal([]any{id, scripts})
			if err != nil {
				return ""
			}
			sum := sha256.Sum256(data)
			return hex.EncodeToString(sum[:])
		}
	}
	return ""
}

func verifyScriptSource(ctx context.Context, st *store.Store, sid, version string) error {
	s, err := st.GetSession(ctx, sid)
	if err != nil || s.CardID == store.ScratchCardID || version == "" {
		return store.ErrMessageDenied
	}
	path, err := st.GetCardPath(ctx, s.CardID)
	if err != nil {
		return store.ErrMessageDenied
	}
	parsed, err := card.ParseFile(path)
	if err != nil || scriptSourceVersion(s.CardID, parsed.TavernScripts) != version {
		return store.ErrMessageDenied
	}
	return nil
}

type leaseRequest struct {
	action, grantID, frameHandle, sessionID, source string
	turnID                                          int64
	write                                           store.MessageWrite
}

func parseLeaseRequest(raw []byte) (leaseRequest, error) {
	var p leaseRequest
	invalid := store.ErrMessageShape
	if !utf8.Valid(raw) {
		return p, invalid
	}
	fields, err := decodeEnvelope(raw, "write")
	if err != nil {
		return p, invalid
	}
	p.action, _ = fields["action"].(string)
	p.grantID, _ = fields["grantId"].(string)
	p.source, _ = fields["sourceVersion"].(string)
	switch p.action {
	case "revoke":
		if len(fields) != 2 || !validPageLeaseID(p.grantID) {
			return p, invalid
		}
		return p, nil
	case "grant", "bind":
		p.sessionID, _ = fields["sessionId"].(string)
		n, _ := fields["turnId"].(json.Number)
		p.turnID, err = n.Int64()
		if err != nil || p.turnID < 1 || !validPageLeaseID(p.sessionID) {
			return p, invalid
		}
		if p.action == "grant" && len(fields) != 4 || p.action == "bind" && (len(fields) != 5 || !validPageLeaseID(p.grantID)) {
			return p, invalid
		}
	case "write":
		p.frameHandle, _ = fields["frameHandle"].(string)
		b, _ := fields["write"].(json.RawMessage)
		if len(fields) != 4 || !validPageLeaseID(p.frameHandle) {
			return p, invalid
		}
		p.write, err = store.DecodeMessageWrite(b)
		if err != nil {
			return p, invalid
		}
	default:
		return p, invalid
	}
	if !validPageLeaseID(p.source) {
		return p, invalid
	}
	return p, nil
}

func (b *pageLeaseBook) apply(ctx context.Context, st *store.Store, p leaseRequest) (map[string]any, error) {
	result := map[string]any{"ok": true}
	switch p.action {
	case "revoke":
		return result, b.revoke(p.grantID)
	case "write":
		receipt, err := b.write(p.frameHandle, p.source, p.write, func(current, presented store.MessageBinding) (store.MessageReceipt, error) {
			if err := verifyScriptSource(ctx, st, p.write.SessionID, p.source); err != nil {
				// A version change is sticky even if the old file is restored later.
				b.retireLocked("source_changed")
				return store.MessageReceipt{}, err
			}
			if _, ownErr := verifyWorldOwnedValue(ctx, st, b.dataDir, p.write.SessionID, p.write.Value); ownErr != nil {
				return store.MessageReceipt{}, store.ErrMessageDenied
			}
			return st.WriteMessage(ctx, p.write, current, presented)
		})
		result["receipt"] = receipt
		return result, err
	case "grant", "bind":
		if err := verifyScriptSource(ctx, st, p.sessionID, p.source); err != nil {
			// Never let a stale request retire an unrelated or newer grant.
			b.mu.Lock()
			if g := b.lease; g != nil && g.sessionID == p.sessionID && g.sourceVersion == p.source && (p.action == "grant" || g.id == p.grantID) {
				b.retireLocked("source_changed")
			}
			b.mu.Unlock()
			return nil, err
		}
		var page store.MessagePage
		var slot int
		var err error
		if p.action == "bind" {
			if err = b.checkGrant(p.grantID, p.sessionID, p.source); err != nil {
				return nil, err
			}
			page, slot, result["views"], err = st.BoundMessageView(ctx, p.sessionID, p.turnID)
		} else {
			page, slot, err = st.SelectedMessageTail(ctx, p.sessionID, p.turnID)
		}
		if err != nil {
			return nil, err
		}
		result["page"] = struct {
			store.MessagePage
			Slot int `json:"slot"`
		}{page, slot}
		if p.action == "grant" {
			until := time.Now().Add(30 * time.Minute)
			result["expiresAt"] = until.UnixMilli()
			result["grantId"], err = b.grant(p.sessionID, p.source, until)
		} else {
			result["frameHandle"], err = b.bind(p.grantID, p.source, page)
		}
		return result, err
	}
	return nil, store.ErrMessageDenied
}

func (b *pageLeaseBook) serve(w http.ResponseWriter, r *http.Request, st *store.Store, op *DesktopOperator) {
	w.Header().Set("Cache-Control", "no-store")
	fail := func(code int, kind string) { writeJSON(w, code, map[string]string{"error": kind}) }
	if !op.Allows(r) {
		fail(403, "denied")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 270<<10))
	if err != nil {
		fail(400, "invalid_shape")
		return
	}
	p, err := parseLeaseRequest(raw)
	if err != nil {
		fail(400, "invalid_shape")
		return
	}
	result, err := b.apply(r.Context(), st, p)
	if err == nil {
		writeJSON(w, 200, result)
		return
	}
	for _, e := range []error{store.ErrMessageStale, store.ErrMessageConflict, store.ErrMessageFork, store.ErrMessageOperation, store.ErrMessageInit} {
		if errors.Is(err, e) {
			fail(409, e.Error())
			return
		}
	}
	switch {
	case errors.Is(err, world.ErrWorldOwnedPath):
		fail(403, "world_owned_path")
	case errors.Is(err, store.ErrMessageDenied):
		fail(403, "denied")
	case errors.Is(err, store.ErrMessageShape):
		fail(400, "invalid_shape")
	default:
		fail(500, "unavailable")
	}
}
