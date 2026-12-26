package webui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"sort"
	"sync"
	"unicode/utf8"

	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

type worldRequest struct {
	Action, SessionID, Scope, Rule, Subject string
	Amount                                  int64
}

var worldName = regexp.MustCompile(`^[一-鿿a-zA-Z0-9_-]{1,48}$`)

func parseWorld(raw []byte) (q worldRequest, ok bool) {
	fields, err := decodeEnvelope(raw, "")
	if err != nil || !utf8.Valid(raw) || json.Unmarshal(raw, &q) != nil || q.SessionID == "" {
		return q, false
	}
	if q.Action == "status" {
		return q, hasExactPaletteKeys(fields, "action", "sessionId")
	}
	if q.Action != "apply" || q.Scope == "" || !hasExactPaletteKeys(fields, "action", "sessionId", "scope", "rule", "subject", "amount") {
		return q, false
	}
	if q.Rule != world.AdvanceClock && !worldName.MatchString(q.Subject) {
		return q, false
	}
	switch q.Rule {
	case world.AdvanceClock:
		return q, q.Subject == "" && q.Amount > 0 && q.Amount <= world.MaxAdvanceMinutes
	case world.ScheduleTask:
		return q, q.Amount > 0 && q.Amount <= world.MaxAdvanceMinutes
	case world.CancelTask, world.LeaveLetter, world.RecallLetter:
		return q, q.Amount == 0
	case world.ChangeItem:
		return q, q.Amount != 0 && q.Amount >= -1000000 && q.Amount <= 1000000
	}
	return q, false
}

// Only one active desktop view. Keep its last receipt for duplicate transport
// deliveries, not a map of reusable permissions or retained session contents.
type worldChannel struct {
	mu     sync.Mutex
	anchor store.WorldAnchor
	scope  string
	last   worldRequest
}

const safeWorldInt int64 = 1<<53 - 1

func worldResponse(v store.WorldView, scope string) map[string]any {
	if v.Minute > safeWorldInt || v.Version > safeWorldInt {
		return nil
	}
	type job struct {
		ID     string `json:"id"`
		DueAt  int64  `json:"dueAt"`
		Status string `json:"status"`
	}
	type item struct {
		ID    string `json:"id"`
		Count int64  `json:"count"`
	}
	jobs := make([]job, 0, len(v.Jobs))
	items := make([]item, 0, len(v.Items))
	for _, j := range v.Jobs {
		if j.DueAt > safeWorldInt {
			return nil
		}
		jobs = append(jobs, job{j.ID, j.DueAt, j.Status})
	}
	for name, n := range v.Items {
		if n > safeWorldInt {
			return nil
		}
		items = append(items, item{name, n})
	}
	for _, e := range v.Recent {
		if e.Amount > safeWorldInt || e.Amount < -safeWorldInt {
			return nil
		}
	}
	sort.Slice(jobs, func(i, j int) bool {
		if jobs[i].DueAt != jobs[j].DueAt {
			return jobs[i].DueAt < jobs[j].DueAt
		}
		return v.Jobs[jobs[i].ID].StableOrder < v.Jobs[jobs[j].ID].StableOrder
	})
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return map[string]any{"sessionId": v.SessionID, "scope": scope, "minute": v.Minute, "version": v.Version, "jobs": jobs, "items": items, "recent": v.Recent}
}
func (c *worldChannel) serve(w http.ResponseWriter, r *http.Request, db *store.Store, op *DesktopOperator) {
	w.Header().Set("Cache-Control", "no-store")
	fail := func(code int, kind string) { writeJSON(w, code, map[string]string{"error": kind}) }
	if !op.Allows(r) {
		fail(403, "denied")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	q, ok := parseWorld(raw)
	if err != nil || !ok {
		fail(400, "invalid_shape")
		return
	}
	c.mu.Lock()
	out, reason := c.run(r, db, q)
	c.mu.Unlock()
	if out == nil {
		fail(409, reason)
		return
	}
	writeJSON(w, 200, out)
}

type worldStore interface {
	WorldView(context.Context, string) (store.WorldView, error)
	ApplyWorldView(context.Context, store.WorldWrite) (store.WorldView, error)
}

func (c *worldChannel) run(r *http.Request, db worldStore, q worldRequest) (map[string]any, string) {
	const stale = "stale_target"
	ctx := r.Context()
	if q.Action == "apply" && (c.anchor.SessionID != q.SessionID || q.Scope != c.scope && q != c.last) {
		return nil, stale
	}
	v, err := db.WorldView(ctx, q.SessionID)
	if err != nil || v.TurnID == 0 {
		return nil, stale
	}
	if q.Action == "apply" {
		if c.anchor != v.WorldAnchor {
			return nil, stale
		}
		if q == c.last {
			return worldResponse(v, c.scope), stale
		}
	} else if c.scope != "" && c.anchor == v.WorldAnchor {
		return worldResponse(v, c.scope), stale
	} else {
		c.last = worldRequest{}
	}
	token, err := newPageLeaseID('w')
	if err != nil {
		return nil, stale
	}
	if q.Action == "apply" {
		c.scope = ""
		c.last = worldRequest{}
		if worldResponse(v, c.scope) == nil || v.Version >= safeWorldInt {
			return nil, "rule_conflict"
		}
		deliveryDelay := v.Profile.DeliveryDelay
		if deliveryDelay <= 0 {
			deliveryDelay = world.DefaultDeliveryDelay
		}
		if q.Amount > 0 && ((q.Rule == world.ChangeItem && v.Items[q.Subject] > safeWorldInt-q.Amount) || (q.Rule != world.ChangeItem && v.Minute > safeWorldInt-q.Amount)) || q.Rule == world.LeaveLetter && v.Minute > safeWorldInt-deliveryDelay {
			return nil, "rule_conflict"
		}
		id := store.NewWorldOperation(q.SessionID)
		v, err = db.ApplyWorldView(ctx, store.WorldWrite{Base: v.WorldAnchor, Actor: "desktop", Command: world.Command{OperationID: id, TriggerID: id, TurnID: v.TurnID, CandidateID: v.CandidateID, Rule: q.Rule, Subject: q.Subject, Amount: q.Amount}})
		if err != nil {
			if errors.Is(err, store.ErrTurnConflict) {
				return nil, stale
			}
			return nil, "rule_conflict"
		}
		c.last = q
	}
	c.anchor = v.WorldAnchor
	c.scope = token
	return worldResponse(v, token), stale
}
