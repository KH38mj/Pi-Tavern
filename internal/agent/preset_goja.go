package agent

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
)

const (
	presetScriptMaxBytes = tavernHelperMaxScriptBytes
	presetScriptTimeout  = 500 * time.Millisecond
)

func validatePresetScriptSize(script string) error {
	if len(script) > presetScriptMaxBytes {
		return fmt.Errorf("预设脚本大小超过上限 (%d bytes)", presetScriptMaxBytes)
	}
	return nil
}

// runWithGojaTimeout bounds a synchronous Goja execution with both a wall-clock
// timeout (via time.AfterFunc) and request context cancellation. It guarantees
// that timers and context-watcher goroutines are cleaned up and rt.ClearInterrupt()
// is called before returning.
func runWithGojaTimeout(ctx context.Context, rt *goja.Runtime, timeout time.Duration, fn func() (goja.Value, error)) (goja.Value, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = presetScriptTimeout
	}

	var (
		mu       sync.Mutex
		finished bool
		timedOut atomic.Bool
		canceled atomic.Bool
		wg       sync.WaitGroup
	)
	interrupt := func(reason string, flag *atomic.Bool) {
		mu.Lock()
		if !finished {
			flag.Store(true)
			rt.Interrupt(reason)
		}
		mu.Unlock()
	}

	done := make(chan struct{})
	timer := time.AfterFunc(timeout, func() {
		interrupt("preset script timeout", &timedOut)
	})
	if ctxDone := ctx.Done(); ctxDone != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-ctxDone:
				interrupt("preset script canceled", &canceled)
			case <-done:
			}
		}()
	}

	val, err := fn()

	mu.Lock()
	finished = true
	mu.Unlock()
	timer.Stop()
	close(done)
	wg.Wait()
	rt.ClearInterrupt()

	if err != nil {
		if canceled.Load() && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if timedOut.Load() {
			return nil, fmt.Errorf("预设脚本执行超时 (%s)", timeout)
		}
		return nil, err
	}
	return val, nil
}

// parseJSONInGoja parses a JSON string into native mutable Goja objects/arrays
// via JSON.parse without evaluating arbitrary JavaScript expressions.
func parseJSONInGoja(rt *goja.Runtime, raw string) (goja.Value, error) {
	jsonObj := rt.Get("JSON")
	if jsonObj == nil || goja.IsUndefined(jsonObj) || goja.IsNull(jsonObj) {
		return nil, fmt.Errorf("goja JSON object unavailable")
	}
	parseFn, ok := goja.AssertFunction(jsonObj.ToObject(rt).Get("parse"))
	if !ok {
		return nil, fmt.Errorf("goja JSON.parse unavailable")
	}
	return parseFn(jsonObj, rt.ToValue(raw))
}
