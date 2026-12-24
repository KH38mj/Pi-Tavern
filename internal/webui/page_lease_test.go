package webui

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

const leaseTestSource = "sha256:0123456789abcdef"

func leaseTestPage(sid, cand string, epoch int64) store.MessagePage {
	return store.MessagePage{SessionID: sid, TurnID: 42, CandidateID: cand, SelectionEpoch: epoch, Selected: true, Revision: 1, Origin: "stored", Value: json.RawMessage(`{"coins":1}`)}
}

func leaseTestWrite(sid, cand string, epoch int64) store.MessageWrite {
	return store.MessageWrite{Version: 1, SessionID: sid, TurnID: 42, CandidateID: cand, SelectionEpoch: epoch, OperationID: "op1", BaseRevision: 1, Action: "message.replace", Value: json.RawMessage(`{"coins":2}`)}
}

func TestPageLeaseWriteBindsCurrentSource(t *testing.T) {
	var book pageLeaseBook
	until := time.Now().Add(time.Hour)
	grantID, err := book.grant("s1", leaseTestSource, until)
	if err != nil || grantID == "" {
		t.Fatalf("grant = %q, %v", grantID, err)
	}
	frame, err := book.bind(grantID, leaseTestSource, leaseTestPage("s1", "cA", 5))
	if err != nil || frame == "" {
		t.Fatalf("bind = %q, %v", frame, err)
	}
	var current, presented store.MessageBinding
	calls := 0
	want := store.MessageReceipt{OperationID: "op1", Revision: 2, Origin: "stored"}
	got, err := book.write(frame, leaseTestSource, leaseTestWrite("s1", "cA", 5), func(cur, pre store.MessageBinding) (store.MessageReceipt, error) {
		calls++
		current, presented = cur, pre
		return want, nil
	})
	if err != nil || got != want || calls != 1 {
		t.Fatalf("write = %+v, %v, calls=%d", got, err, calls)
	}
	if current != presented {
		t.Fatalf("current %+v != presented %+v", current, presented)
	}
	if current.SessionID != "s1" || current.ActorID != leaseTestSource || current.GrantID != grantID || current.FrameEpoch <= 0 || current.GrantEpoch <= 0 || current.ExpiresAt != until.UnixMilli() {
		t.Fatalf("unexpected binding: %+v", current)
	}
}

func TestPageLeaseRevokeSerializesWithCommit(t *testing.T) {
	var book pageLeaseBook
	grantID, _ := book.grant("s1", leaseTestSource, time.Now().Add(time.Hour))
	frame, _ := book.bind(grantID, leaseTestSource, leaseTestPage("s1", "cA", 5))
	entered, release := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		receipt, err := book.write(frame, leaseTestSource, leaseTestWrite("s1", "cA", 5), func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
			close(entered)
			<-release
			return store.MessageReceipt{OperationID: "op1", Revision: 2, Origin: "stored"}, nil
		})
		if err != nil || receipt.Revision != 2 {
			t.Errorf("in-flight write = %+v, %v", receipt, err)
		}
	}()
	<-entered
	revoked := make(chan error, 1)
	go func() { revoked <- book.revoke(grantID) }()
	select {
	case err := <-revoked:
		t.Fatalf("revoke returned during commit: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	if err := <-revoked; err != nil {
		t.Fatalf("revoke = %v", err)
	}
	calls := 0
	if _, err := book.write(frame, leaseTestSource, leaseTestWrite("s1", "cA", 5), func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
		calls++
		return store.MessageReceipt{}, nil
	}); !errors.Is(err, store.ErrMessageDenied) || calls != 0 {
		t.Fatalf("post-revoke write = %v, calls=%d", err, calls)
	}
}

func TestPageLeaseOldFrameAndRebind(t *testing.T) {
	var book pageLeaseBook
	grantID, _ := book.grant("s1", leaseTestSource, time.Now().Add(time.Hour))
	unselected := store.MessagePage{SessionID: "s1", TurnID: 42, CandidateID: "cB", SelectionEpoch: 5}
	if _, err := book.bind(grantID, leaseTestSource, unselected); !errors.Is(err, store.ErrMessageStale) {
		t.Fatalf("unselected bind = %v, want %v", err, store.ErrMessageStale)
	}
	oldFrame, err := book.bind(grantID, leaseTestSource, leaseTestPage("s1", "cA", 5))
	if err != nil {
		t.Fatal(err)
	}
	newFrame, err := book.bind(grantID, leaseTestSource, leaseTestPage("s1", "cA", 5))
	if err != nil || newFrame == oldFrame {
		t.Fatalf("rebind = %q, %v (old %q)", newFrame, err, oldFrame)
	}
	if _, err := book.write(oldFrame, leaseTestSource, leaseTestWrite("s1", "cA", 5), func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
		t.Fatal("old frame reached commit")
		return store.MessageReceipt{}, nil
	}); !errors.Is(err, store.ErrMessageStale) {
		t.Fatalf("old frame write = %v, want %v", err, store.ErrMessageStale)
	}
	if _, err := book.write(newFrame, leaseTestSource, leaseTestWrite("s1", "cA", 5), func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
		return store.MessageReceipt{OperationID: "op1", Revision: 2, Origin: "stored"}, nil
	}); err != nil {
		t.Fatalf("new frame write = %v", err)
	}
}

func TestPageLeaseRevokeThenReapprove(t *testing.T) {
	var book pageLeaseBook
	oldGrant, _ := book.grant("s1", leaseTestSource, time.Now().Add(time.Hour))
	oldFrame, _ := book.bind(oldGrant, leaseTestSource, leaseTestPage("s1", "cA", 5))
	if err := book.revoke(oldGrant); err != nil {
		t.Fatalf("revoke = %v", err)
	}
	newGrant, err := book.grant("s1", leaseTestSource, time.Now().Add(time.Hour))
	if err != nil || newGrant == oldGrant {
		t.Fatalf("regrant = %q, %v (old %q)", newGrant, err, oldGrant)
	}
	if _, err := book.bind(oldGrant, leaseTestSource, leaseTestPage("s1", "cA", 5)); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("old grant bind = %v, want %v", err, store.ErrMessageDenied)
	}
	newFrame, err := book.bind(newGrant, leaseTestSource, leaseTestPage("s1", "cA", 5))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := book.write(oldFrame, leaseTestSource, leaseTestWrite("s1", "cA", 5), func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
		t.Fatal("revoked frame reached commit")
		return store.MessageReceipt{}, nil
	}); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("revoked frame = %v, want %v", err, store.ErrMessageDenied)
	}
	if _, err := book.write(newFrame, leaseTestSource, leaseTestWrite("s1", "cA", 5), func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
		return store.MessageReceipt{OperationID: "op1", Revision: 2, Origin: "stored"}, nil
	}); err != nil {
		t.Fatalf("reapproved write = %v", err)
	}
}

func TestPageLeaseCandidateSwitch(t *testing.T) {
	var book pageLeaseBook
	grantID, _ := book.grant("s1", leaseTestSource, time.Now().Add(time.Hour))
	oldFrame, _ := book.bind(grantID, leaseTestSource, leaseTestPage("s1", "cA", 6))
	newFrame, err := book.bind(grantID, leaseTestSource, leaseTestPage("s1", "cB", 7))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := book.write(oldFrame, leaseTestSource, leaseTestWrite("s1", "cA", 6), func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
		t.Fatal("old candidate frame reached commit")
		return store.MessageReceipt{}, nil
	}); !errors.Is(err, store.ErrMessageStale) {
		t.Fatalf("old candidate frame = %v, want %v", err, store.ErrMessageStale)
	}
	if _, err := book.write(newFrame, leaseTestSource, leaseTestWrite("s1", "cA", 6), func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
		t.Fatal("wrong candidate reached commit")
		return store.MessageReceipt{}, nil
	}); !errors.Is(err, store.ErrMessageStale) {
		t.Fatalf("wrong candidate write = %v, want %v", err, store.ErrMessageStale)
	}
	if _, err := book.write(newFrame, leaseTestSource, leaseTestWrite("s1", "cB", 7), func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
		return store.MessageReceipt{OperationID: "op1", Revision: 2, Origin: "stored"}, nil
	}); err != nil {
		t.Fatalf("switched candidate write = %v", err)
	}
}

func TestPageLeaseExpiry(t *testing.T) {
	var book pageLeaseBook
	if _, err := book.grant("s1", leaseTestSource, time.Now().Add(-time.Second)); !errors.Is(err, store.ErrMessageShape) {
		t.Fatalf("expired grant = %v, want %v", err, store.ErrMessageShape)
	}
	grantID, err := book.grant("s1", leaseTestSource, time.Now().Add(60*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	frame, err := book.bind(grantID, leaseTestSource, leaseTestPage("s1", "cA", 5))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := book.bind(grantID, leaseTestSource, leaseTestPage("s1", "cA", 5)); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("expired bind = %v, want %v", err, store.ErrMessageDenied)
	}
	if _, err := book.write(frame, leaseTestSource, leaseTestWrite("s1", "cA", 5), func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
		t.Fatal("expired frame reached commit")
		return store.MessageReceipt{}, nil
	}); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("expired write = %v, want %v", err, store.ErrMessageDenied)
	}
}

func TestPageLeaseRejectsForgedAndMismatchedRefs(t *testing.T) {
	var book pageLeaseBook
	if _, err := book.bind("g-forged", leaseTestSource, leaseTestPage("s1", "cA", 5)); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("bind without grant = %v", err)
	}
	if err := book.revoke("g-forged"); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("revoke without grant = %v", err)
	}
	grantID, _ := book.grant("s1", leaseTestSource, time.Now().Add(time.Hour))
	frame, _ := book.bind(grantID, leaseTestSource, leaseTestPage("s1", "cA", 5))
	denied := []struct {
		name  string
		frame string
		src   string
		m     store.MessageWrite
	}{
		{"forged frame", "f-forged", leaseTestSource, leaseTestWrite("s1", "cA", 5)},
		{"wrong source", frame, "sha256:other", leaseTestWrite("s1", "cA", 5)},
		{"cross session", frame, leaseTestSource, leaseTestWrite("s2", "cA", 5)},
	}
	for _, tc := range denied {
		if _, err := book.write(tc.frame, tc.src, tc.m, func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
			t.Fatalf("%s reached commit", tc.name)
			return store.MessageReceipt{}, nil
		}); !errors.Is(err, store.ErrMessageDenied) {
			t.Fatalf("%s = %v, want %v", tc.name, err, store.ErrMessageDenied)
		}
	}
	bad := leaseTestWrite("s1", "cA", 5)
	bad.Action = "message.patch"
	if _, err := book.write(frame, leaseTestSource, bad, func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
		t.Fatal("bad shape reached commit")
		return store.MessageReceipt{}, nil
	}); !errors.Is(err, store.ErrMessageShape) {
		t.Fatalf("bad shape = %v, want %v", err, store.ErrMessageShape)
	}
	if _, err := book.bind(grantID, "sha256:other", leaseTestPage("s1", "cA", 5)); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("bind wrong source = %v", err)
	}
	if _, err := book.bind(grantID, leaseTestSource, leaseTestPage("s2", "cA", 5)); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("bind cross session = %v", err)
	}
}

func TestPageLeaseGrantSwitchAndOldRevoke(t *testing.T) {
	var book pageLeaseBook
	first, _ := book.grant("s1", leaseTestSource, time.Now().Add(time.Hour))
	firstFrame, _ := book.bind(first, leaseTestSource, leaseTestPage("s1", "cA", 5))
	second, err := book.grant("s2", leaseTestSource, time.Now().Add(time.Hour))
	if err != nil || second == first {
		t.Fatalf("second grant = %q, %v", second, err)
	}
	if _, err := book.write(firstFrame, leaseTestSource, leaseTestWrite("s1", "cA", 5), func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
		t.Fatal("superseded frame reached commit")
		return store.MessageReceipt{}, nil
	}); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("superseded frame = %v", err)
	}
	if err := book.revoke(first); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("old grant revoked newer = %v", err)
	}
	secondFrame, err := book.bind(second, leaseTestSource, leaseTestPage("s2", "cB", 9))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := book.write(secondFrame, leaseTestSource, leaseTestWrite("s2", "cB", 9), func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
		return store.MessageReceipt{OperationID: "op1", Revision: 2, Origin: "stored"}, nil
	}); err != nil {
		t.Fatalf("new grant write after old revoke = %v", err)
	}
	long := strings.Repeat("a", 128)
	if _, err := book.grant("s1", long, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("128-char source rejected: %v", err)
	}
	if _, err := book.grant("s1", strings.Repeat("a", 129), time.Now().Add(time.Hour)); !errors.Is(err, store.ErrMessageShape) {
		t.Fatalf("129-char source = %v, want %v", err, store.ErrMessageShape)
	}
}
