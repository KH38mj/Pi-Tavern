package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

// ErrReuseTurnStale signals that a persisted user turn targeted by reuseTurnId/reuseTurnVersion
// is no longer the session's latest user turn with the expected content/attachment version.
var ErrReuseTurnStale = errors.New("待重试的用户消息已变更或不再是最新楼层，请重新发送")

// TurnReuseTarget pins a retry request to a specific persisted tail user turn and version.
type TurnReuseTarget struct {
	SessionID string
	TurnID    int64
	Version   string
}

type turnReuseKey struct{}

// WithTurnReuse attaches a TurnReuseTarget to ctx so the engine validates the exact
// history snapshot used to construct the model request (including across rollups and replans).
func WithTurnReuse(ctx context.Context, target TurnReuseTarget) context.Context {
	return context.WithValue(ctx, turnReuseKey{}, target)
}

func turnReuseFromContext(ctx context.Context) (TurnReuseTarget, bool) {
	if ctx == nil {
		return TurnReuseTarget{}, false
	}
	target, ok := ctx.Value(turnReuseKey{}).(TurnReuseTarget)
	if !ok || target.TurnID <= 0 {
		return TurnReuseTarget{}, false
	}
	return target, true
}

// TurnReuseVersion computes the canonical SHA-256 digest of a persisted turn.
func TurnReuseVersion(t store.Turn) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%d\x00%s\x00%s\x00%s\x00%d", t.ID, t.Role, t.Content, t.StateJSON, t.CreatedAt)
	return hex.EncodeToString(h.Sum(nil))
}

// ValidateTurnReuseSnapshot verifies that turns belongs to sessionID and its tail turn
// is the exact user turn ID and version requested by target. Missing version is rejected.
func ValidateTurnReuseSnapshot(sessionID string, turns []store.Turn, target TurnReuseTarget) error {
	wantVersion := strings.TrimSpace(target.Version)
	if strings.TrimSpace(target.SessionID) == "" || target.SessionID != sessionID || target.TurnID <= 0 || wantVersion == "" {
		return ErrReuseTurnStale
	}
	if len(turns) == 0 {
		return ErrReuseTurnStale
	}
	tail := turns[len(turns)-1]
	if tail.SessionID != sessionID || tail.ID != target.TurnID || tail.Role != "user" || TurnReuseVersion(tail) != wantVersion {
		return ErrReuseTurnStale
	}
	return nil
}
