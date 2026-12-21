package webui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type overlapDetectWriter struct {
	buf      bytes.Buffer
	active   int32
	overlaps int32
	flushes  int32
	mu       sync.Mutex
}

func (w *overlapDetectWriter) enter() {
	if !atomic.CompareAndSwapInt32(&w.active, 0, 1) {
		atomic.AddInt32(&w.overlaps, 1)
	}
	// Widen the window so an unguarded implementation reliably interleaves.
	time.Sleep(50 * time.Microsecond)
}

func (w *overlapDetectWriter) leave() {
	atomic.StoreInt32(&w.active, 0)
}

func (w *overlapDetectWriter) Write(p []byte) (int, error) {
	w.enter()
	defer w.leave()
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *overlapDetectWriter) Flush() {
	w.enter()
	defer w.leave()
	atomic.AddInt32(&w.flushes, 1)
}

type sseConcurrentEvent struct {
	Type string `json:"type"`
	Seq  int    `json:"seq"`
	Body string `json:"body"`
}

func TestSSEStreamConcurrentToolEventsStayFramed(t *testing.T) {
	const writers = 8
	const perWriter = 12
	w := &overlapDetectWriter{}
	stream := newSSEStream(w, w)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < writers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			<-start
			for i := 0; i < perWriter; i++ {
				stream.send(sseConcurrentEvent{
					Type: "tool_trace",
					Seq:  g*perWriter + i,
					Body: strings.Repeat(fmt.Sprintf("%d", g), 256),
				})
			}
		}(g)
	}
	close(start)
	wg.Wait()
	stream.done()

	if got := atomic.LoadInt32(&w.overlaps); got != 0 {
		t.Fatalf("concurrent Write/Flush overlap detected: %d", got)
	}
	if got := atomic.LoadInt32(&w.flushes); got != writers*perWriter+1 {
		t.Fatalf("expected one flush per frame: got %d want %d", got, writers*perWriter+1)
	}
	lines := strings.Split(strings.TrimSpace(w.buf.String()), "\n\n")
	if len(lines) != writers*perWriter+1 {
		t.Fatalf("expected %d SSE frames, got %d", writers*perWriter+1, len(lines))
	}
	seen := make(map[int]bool, writers*perWriter)
	for i, frame := range lines {
		if i == len(lines)-1 {
			if frame != "data: [DONE]" {
				t.Fatalf("last frame must be DONE, got %q", frame)
			}
			continue
		}
		if !strings.HasPrefix(frame, "data: ") {
			t.Fatalf("frame %d missing prefix: %q", i, frame)
		}
		var ev sseConcurrentEvent
		if err := json.Unmarshal([]byte(strings.TrimPrefix(frame, "data: ")), &ev); err != nil {
			t.Fatalf("frame %d is corrupted JSON: %v (%q)", i, err, frame)
		}
		if ev.Type != "tool_trace" || len(ev.Body) != 256 || strings.Trim(ev.Body, fmt.Sprintf("%d", ev.Seq/perWriter)) != "" {
			t.Fatalf("frame %d mixed payload from another tool_trace: %+v", i, ev)
		}
		if seen[ev.Seq] {
			t.Fatalf("duplicate seq %d", ev.Seq)
		}
		seen[ev.Seq] = true
	}
	if len(seen) != writers*perWriter {
		t.Fatalf("missing events: got %d", len(seen))
	}
}
