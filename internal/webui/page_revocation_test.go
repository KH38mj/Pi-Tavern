package webui

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func expireLeaseNow(book *pageLeaseBook) {
	book.mu.Lock()
	book.lease.expiresAt = time.Now().Add(-time.Second).UnixMilli()
	book.mu.Unlock()
}

func TestPageLeaseRevokeRecordsSanitizedEntry(t *testing.T) {
	var book pageLeaseBook
	const sid, src = "secret-session", "sha256:secret-source"
	grantID, err := book.grant(sid, src, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	frame, err := book.bind(grantID, src, leaseTestPage(sid, "cA", 5))
	if err != nil {
		t.Fatal(err)
	}
	var binding store.MessageBinding
	if _, err := book.write(frame, src, leaseTestWrite(sid, "cA", 5), func(cur, _ store.MessageBinding) (store.MessageReceipt, error) {
		binding = cur
		return store.MessageReceipt{OperationID: "op1", Revision: 2, Origin: "stored"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := book.revoke(grantID); err != nil {
		t.Fatal(err)
	}
	log := book.revocationLog()
	if len(log) != 1 {
		t.Fatalf("log = %+v", log)
	}
	entry := log[0]
	if entry.Sequence != 1 || entry.GrantEpoch != binding.GrantEpoch || entry.RevokedAt <= 0 || entry.Reason != "explicit" {
		t.Fatalf("entry = %+v, binding = %+v", entry, binding)
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) != 4 {
		t.Fatalf("fields = %v, err = %v", fields, err)
	}
	for _, leak := range []string{sid, src, grantID, frame} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("entry leaked %q: %s", leak, raw)
		}
	}
	if err := book.revoke(grantID); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("repeat revoke = %v", err)
	}
	book.mu.Lock()
	book.retireLocked("explicit")
	book.mu.Unlock()
	if len(book.revocationLog()) != 1 {
		t.Fatal("repeated retire appended a record")
	}
}

func TestPageLeaseRetireOnReplaceAndWriteExpiry(t *testing.T) {
	var book pageLeaseBook
	first, _ := book.grant("s1", leaseTestSource, time.Now().Add(time.Hour))
	oldFrame, _ := book.bind(first, leaseTestSource, leaseTestPage("s1", "cA", 5))
	second, err := book.grant("s1", leaseTestSource, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	log := book.revocationLog()
	if len(log) != 1 || log[0].Reason != "replaced" || log[0].GrantEpoch != 1 || log[0].Sequence != 1 {
		t.Fatalf("replaced log = %+v", log)
	}
	if _, err := book.write(oldFrame, leaseTestSource, leaseTestWrite("s1", "cA", 5), func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
		t.Fatal("superseded frame reached commit")
		return store.MessageReceipt{}, nil
	}); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("old frame write = %v", err)
	}
	frame, err := book.bind(second, leaseTestSource, leaseTestPage("s1", "cA", 5))
	if err != nil {
		t.Fatal(err)
	}
	var binding store.MessageBinding
	if _, err := book.write(frame, leaseTestSource, leaseTestWrite("s1", "cA", 5), func(cur, _ store.MessageBinding) (store.MessageReceipt, error) {
		binding = cur
		return store.MessageReceipt{OperationID: "op1", Revision: 2, Origin: "stored"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	expireLeaseNow(&book)
	if _, err := book.write(frame, leaseTestSource, leaseTestWrite("s1", "cA", 5), func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
		t.Fatal("expired frame reached commit")
		return store.MessageReceipt{}, nil
	}); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("expired write = %v", err)
	}
	log = book.revocationLog()
	if len(log) != 2 || log[1].Reason != "expired" || log[1].GrantEpoch != binding.GrantEpoch || log[1].Sequence != 2 {
		t.Fatalf("expired write log = %+v", log)
	}
	if _, err := book.write(frame, leaseTestSource, leaseTestWrite("s1", "cA", 5), func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
		t.Fatal("repeat expired frame reached commit")
		return store.MessageReceipt{}, nil
	}); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("repeat expired write = %v", err)
	}
	if len(book.revocationLog()) != 2 {
		t.Fatal("repeat expired write appended a record")
	}
}

func TestPageLeaseRetireOnBindExpiry(t *testing.T) {
	var book pageLeaseBook
	grantID, err := book.grant("s1", leaseTestSource, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := book.bind(grantID, leaseTestSource, leaseTestPage("s1", "cA", 5)); err != nil {
		t.Fatal(err)
	}
	expireLeaseNow(&book)
	if _, err := book.bind(grantID, leaseTestSource, leaseTestPage("s1", "cA", 5)); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("expired bind = %v", err)
	}
	log := book.revocationLog()
	if len(log) != 1 || log[0].Reason != "expired" || log[0].GrantEpoch != 1 || log[0].Sequence != 1 {
		t.Fatalf("expired bind log = %+v", log)
	}
	if _, err := book.bind(grantID, leaseTestSource, leaseTestPage("s1", "cA", 5)); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("repeat expired bind = %v", err)
	}
	if len(book.revocationLog()) != 1 {
		t.Fatal("repeat expired bind appended a record")
	}
}

func TestPageLeaseRetireLockedBoundaries(t *testing.T) {
	var book pageLeaseBook
	for _, reason := range []string{"explicit", "replaced", "expired", "source_changed"} {
		book.mu.Lock()
		book.retireLocked(reason)
		book.mu.Unlock()
	}
	if len(book.revocationLog()) != 0 || book.grantEpoch != 0 || book.frameEpoch != 0 {
		t.Fatalf("empty retire changed state: %d %d %d", len(book.revocations), book.grantEpoch, book.frameEpoch)
	}
	grantID, err := book.grant("s1", leaseTestSource, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	frame, err := book.bind(grantID, leaseTestSource, leaseTestPage("s1", "cA", 5))
	if err != nil {
		t.Fatal(err)
	}
	book.mu.Lock()
	book.retireLocked("source_changed")
	book.mu.Unlock()
	log := book.revocationLog()
	if len(log) != 1 || log[0].Reason != "source_changed" || log[0].GrantEpoch != 1 {
		t.Fatalf("source_changed log = %+v", log)
	}
	if _, err := book.bind(grantID, leaseTestSource, leaseTestPage("s1", "cA", 5)); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("bind after source_changed = %v", err)
	}
	if _, err := book.write(frame, leaseTestSource, leaseTestWrite("s1", "cA", 5), func(store.MessageBinding, store.MessageBinding) (store.MessageReceipt, error) {
		t.Fatal("frame after source_changed reached commit")
		return store.MessageReceipt{}, nil
	}); !errors.Is(err, store.ErrMessageDenied) {
		t.Fatalf("write after source_changed = %v", err)
	}
	for _, reason := range []string{"source_changed", "explicit", "expired", "replaced"} {
		book.mu.Lock()
		book.retireLocked(reason)
		book.mu.Unlock()
	}
	if len(book.revocationLog()) != 1 {
		t.Fatal("repeated retire appended a record")
	}
}

func TestPageLeaseRevocationLogBoundedAndCopied(t *testing.T) {
	var book pageLeaseBook
	const total = 140
	for i := 0; i < total; i++ {
		grantID, err := book.grant("s1", leaseTestSource, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if err := book.revoke(grantID); err != nil {
			t.Fatal(err)
		}
	}
	log := book.revocationLog()
	if len(log) != 128 {
		t.Fatalf("log len = %d", len(log))
	}
	if log[0].Sequence != total-128+1 || log[len(log)-1].Sequence != total {
		t.Fatalf("sequence range = %d..%d", log[0].Sequence, log[len(log)-1].Sequence)
	}
	for i := 1; i < len(log); i++ {
		if log[i].Sequence != log[i-1].Sequence+1 || log[i].GrantEpoch <= log[i-1].GrantEpoch || log[i].Reason != "explicit" {
			t.Fatalf("log[%d] = %+v, prev = %+v", i, log[i], log[i-1])
		}
	}
	log[0].Reason = "tampered"
	if again := book.revocationLog(); again[0].Reason != "explicit" {
		t.Fatal("revocationLog returned an aliased slice")
	}
}
