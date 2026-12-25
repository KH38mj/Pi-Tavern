package webui

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

// errPageLeaseUnavailable is the sanitized failure when opaque IDs cannot be
// generated. Callers only report the class, never raw details.
var errPageLeaseUnavailable = errors.New("denied")

// pageLeaseBook is a single-process, single-window capability book for the
// message.write bridge. The zero value is ready to use. It keeps only opaque
// handles and target metadata; message bodies and receipts are never stored.
type pageLeaseBook struct {
	mu           sync.Mutex
	dataDir      string
	grantEpoch   int64
	frameEpoch   int64
	lease        *pageGrant
	frame        *pageFrame
	retiredFrame string

	revocationSeq int64
	revocations   []pageRevocation
}

const pageRevocationLogLimit = 128

// pageRevocation is the only recorded shape of a retirement: no session,
// frame, grant identifier, credential or message content.
type pageRevocation struct {
	Sequence   int64  `json:"sequence"`
	GrantEpoch int64  `json:"grantEpoch"`
	RevokedAt  int64  `json:"revokedAt"`
	Reason     string `json:"reason"`
}

var pageRetireReasons = map[string]struct{}{
	"explicit":       {},
	"replaced":       {},
	"expired":        {},
	"source_changed": {},
}

type pageGrant struct {
	id            string
	sessionID     string
	sourceVersion string
	expiresAt     int64
	epoch         int64
}

type pageFrame struct {
	handle         string
	grantID        string
	sourceVersion  string
	grantEpoch     int64
	frameEpoch     int64
	sessionID      string
	turnID         int64
	candidateID    string
	selectionEpoch int64
}

func newPageLeaseID(prefix byte) (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", errPageLeaseUnavailable
	}
	out := make([]byte, 1+hex.EncodedLen(len(raw)))
	out[0] = prefix
	hex.Encode(out[1:], raw[:])
	return string(out), nil
}

// validPageLeaseID matches the store's binding identifier rules so ActorID,
// GrantID and SessionID are accepted by store.MessageBinding.Allows.
func validPageLeaseID(id string) bool {
	if id == "" || len(id) > 128 || !utf8.ValidString(id) {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		alnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !alnum && c != '_' {
				return false
			}
			continue
		}
		if !alnum && c != '_' && c != '-' && c != '.' && c != ':' {
			return false
		}
	}
	return true
}

// retireLocked clears the active lease and frame and appends one bounded,
// sanitized record when something was retired. Callers must hold b.mu.
func (b *pageLeaseBook) retireLocked(reason string) {
	if b.lease == nil && b.frame == nil {
		return
	}
	epoch := b.grantEpoch
	if b.lease != nil {
		epoch = b.lease.epoch
	}
	b.grantEpoch++
	b.frameEpoch++
	b.lease = nil
	b.frame = nil
	b.retiredFrame = ""
	if _, ok := pageRetireReasons[reason]; !ok {
		return
	}
	b.revocationSeq++
	b.revocations = append(b.revocations, pageRevocation{
		Sequence:   b.revocationSeq,
		GrantEpoch: epoch,
		RevokedAt:  time.Now().UnixMilli(),
		Reason:     reason,
	})
	if len(b.revocations) > pageRevocationLogLimit {
		b.revocations = append([]pageRevocation(nil), b.revocations[1:]...)
	}
}

// revocationLog returns a copy of the bounded retirement log for package tests.
func (b *pageLeaseBook) revocationLog() []pageRevocation {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]pageRevocation, len(b.revocations))
	copy(out, b.revocations)
	return out
}

// grant installs the single active authorization for the local main window,
// replacing any prior grant and invalidating its frame. The operator check and
// recognized card script-host source set are enforced by the trusted caller.
func (b *pageLeaseBook) grant(sid, sourceVersion string, until time.Time) (string, error) {
	if !validPageLeaseID(sid) || !validPageLeaseID(sourceVersion) {
		return "", store.ErrMessageShape
	}
	expiresAt := until.UnixMilli()
	if now := time.Now().UnixMilli(); expiresAt <= 0 || expiresAt <= now {
		return "", store.ErrMessageShape
	}
	id, err := newPageLeaseID('g')
	if err != nil {
		return "", err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lease != nil || b.frame != nil {
		b.retireLocked("replaced")
	}
	b.grantEpoch++
	b.frameEpoch++
	b.lease = &pageGrant{id: id, sessionID: sid, sourceVersion: sourceVersion, expiresAt: expiresAt, epoch: b.grantEpoch}
	b.frame = nil
	b.retiredFrame = ""
	return id, nil
}

// bind derives the single short-lived frame binding for the selected page and
// retires the previous frame handle.
func (b *pageLeaseBook) bind(grantID, sourceVersion string, p store.MessagePage) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	g := b.lease
	if g == nil || grantID == "" || grantID != g.id || sourceVersion != g.sourceVersion {
		return "", store.ErrMessageDenied
	}
	if time.Now().UnixMilli() >= g.expiresAt {
		b.retireLocked("expired")
		return "", store.ErrMessageDenied
	}
	if p.SessionID != g.sessionID {
		return "", store.ErrMessageDenied
	}
	if !p.Selected || p.TurnID <= 0 || !validPageLeaseID(p.CandidateID) || p.SelectionEpoch <= 0 {
		return "", store.ErrMessageStale
	}
	handle, err := newPageLeaseID('f')
	if err != nil {
		return "", err
	}
	b.frameEpoch++
	if b.frame != nil {
		b.retiredFrame = b.frame.handle
	}
	b.frame = &pageFrame{
		handle:         handle,
		grantID:        g.id,
		sourceVersion:  g.sourceVersion,
		grantEpoch:     g.epoch,
		frameEpoch:     b.frameEpoch,
		sessionID:      p.SessionID,
		turnID:         p.TurnID,
		candidateID:    p.CandidateID,
		selectionEpoch: p.SelectionEpoch,
	}
	return handle, nil
}

// revoke clears the active grant and its frame. Only the current grant can be
// revoked; an older grant ID cannot invalidate a newer authorization.
func (b *pageLeaseBook) revoke(grantID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lease == nil || grantID == "" || grantID != b.lease.id {
		return store.ErrMessageDenied
	}
	b.retireLocked("explicit")
	return nil
}

// write re-validates the frame, active grant, source, target and selection
// epoch under the book lock, then invokes commit while still holding the lock
// so revocation cannot interleave with an in-flight transactional write.
func (b *pageLeaseBook) write(frameHandle, sourceVersion string, m store.MessageWrite, commit func(current, presented store.MessageBinding) (store.MessageReceipt, error)) (store.MessageReceipt, error) {
	var zero store.MessageReceipt
	if commit == nil {
		return zero, store.ErrMessageShape
	}
	if _, err := m.Fingerprint(); err != nil {
		return zero, store.ErrMessageShape
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	f, g := b.frame, b.lease
	if frameHandle == "" || f == nil || f.handle != frameHandle {
		if frameHandle != "" && frameHandle == b.retiredFrame {
			return zero, store.ErrMessageStale
		}
		return zero, store.ErrMessageDenied
	}
	if g == nil || f.grantID != g.id || f.grantEpoch != g.epoch || g.epoch != b.grantEpoch || f.frameEpoch != b.frameEpoch {
		return zero, store.ErrMessageDenied
	}
	now := time.Now().UnixMilli()
	if g.expiresAt <= 0 || g.expiresAt <= now {
		b.retireLocked("expired")
		return zero, store.ErrMessageDenied
	}
	if sourceVersion == "" || sourceVersion != g.sourceVersion || f.sourceVersion != g.sourceVersion {
		return zero, store.ErrMessageDenied
	}
	if m.SessionID != g.sessionID || f.sessionID != g.sessionID {
		return zero, store.ErrMessageDenied
	}
	if m.TurnID != f.turnID || m.CandidateID != f.candidateID {
		return zero, store.ErrMessageStale
	}
	if m.SelectionEpoch != f.selectionEpoch {
		return zero, store.ErrMessageStale
	}
	current := store.MessageBinding{
		SessionID:  g.sessionID,
		ActorID:    g.sourceVersion,
		GrantID:    g.id,
		FrameEpoch: f.frameEpoch,
		GrantEpoch: g.epoch,
		ExpiresAt:  g.expiresAt,
	}
	if !current.Allows(current, m.SessionID, now) {
		return zero, store.ErrMessageDenied
	}
	return commit(current, current)
}

// checkGrant avoids constructing a history projection for an invalid lease.
// bind checks it again after the read, before handing anything to the host.
func (b *pageLeaseBook) checkGrant(id, sid, version string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	g := b.lease
	if g == nil || g.id != id || g.sessionID != sid || g.sourceVersion != version {
		return store.ErrMessageDenied
	}
	if g.expiresAt <= time.Now().UnixMilli() {
		b.retireLocked("expired")
		return store.ErrMessageDenied
	}
	return nil
}
