package pirpc

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestRuntimeTreeWorkerOrderAndFailure(t *testing.T) {
	root := t.TempDir()
	const files = 51
	digest := sha256.New()
	var size int64
	for i := range files {
		name := fmt.Sprintf("file-%02d", i)
		contents := []byte(fmt.Sprintf("entry %d", i))
		if err := os.WriteFile(filepath.Join(root, name), contents, 0600); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(digest, "%x  %d  %s\n", sha256.Sum256(contents), len(contents), name)
		size += int64(len(contents))
	}
	want := fmt.Sprintf("%x", digest.Sum(nil))
	// Force non-serial reads without relying on disk throughput or scheduling.
	ready := make(chan struct{})
	var active, calls atomic.Int32
	err := verifyTreeWithHasher(root, want, files, size, func(path string, buf []byte) (string, error) {
		active.Add(1)
		defer active.Add(-1)
		if calls.Add(1) == 2 {
			close(ready)
		}
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			return "", errors.New("no concurrent reader")
		}
		return hashFileWithBuffer(path, buf)
	})
	if err != nil || active.Load() != 0 || calls.Load() != files {
		t.Fatalf("verify: %v; active=%d calls=%d", err, active.Load(), calls.Load())
	}
	failed := errors.New("read error")
	for _, target := range []string{"file-00", "file-50", "all"} {
		err = verifyTreeWithHasher(root, want, files, size, func(path string, buf []byte) (string, error) {
			active.Add(1)
			defer active.Add(-1)
			if target == "all" || filepath.Base(path) == target {
				return "", failed
			}
			return hashFileWithBuffer(path, buf)
		})
		if !errors.Is(err, failed) || active.Load() != 0 {
			t.Fatalf("%s: %v; active=%d", target, err, active.Load())
		}
	}
	if err := os.WriteFile(filepath.Join(root, "file-50"), []byte("entry 51"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := verifyRuntimeTree(root, want, files, size); err == nil {
		t.Fatal("same-size corruption accepted")
	}
}
