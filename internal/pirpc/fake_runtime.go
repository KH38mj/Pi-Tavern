package pirpc

import (
	"context"
	"sync"
)

// FakeTurnResult is one scripted response from FakeRuntime.
type FakeTurnResult struct {
	Result TurnResult
	Err    error
	Deltas []string
}

// FakeRuntime is a deterministic in-process Runtime test double. It is only
// used by tests to verify contract-level behavior without spawning Pi.
type FakeRuntime struct {
	mu sync.Mutex

	Status      Status
	Models      []ModelInfo
	ActiveModel string
	ListErr     error
	SelectOut   string
	SelectErr   error

	Queue        []FakeTurnResult
	RunTurnFn    func(ctx context.Context, req TurnRequest) (TurnResult, error)
	Requests     []TurnRequest
	Selected     []string
	AbortCalls   int
	AbortErr     error
	CloseCalls   int
	Closed       bool
	OnAbort      func()
	OnClose      func()
	ListModelsFn func(ctx context.Context) ([]ModelInfo, string, error)
}

func NewFakeRuntime() *FakeRuntime {
	return &FakeRuntime{}
}

// QueueTurn appends one scripted RunTurn result.
func (f *FakeRuntime) QueueTurn(result TurnResult, err error, deltas ...string) *FakeRuntime {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Queue = append(f.Queue, FakeTurnResult{Result: result, Err: err, Deltas: deltas})
	return f
}

func (f *FakeRuntime) GetStatus(ctx context.Context) Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.Status
	if st.Source == "" {
		st.Source = "fake"
	}
	st.Available = true
	return st
}

func (f *FakeRuntime) ListModels(ctx context.Context) ([]ModelInfo, string, error) {
	f.mu.Lock()
	fn := f.ListModelsFn
	models := append([]ModelInfo(nil), f.Models...)
	active := f.ActiveModel
	err := f.ListErr
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return models, active, err
}

func (f *FakeRuntime) SelectModel(ctx context.Context, spec string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Selected = append(f.Selected, spec)
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	if f.SelectErr != nil {
		return "", f.SelectErr
	}
	if f.SelectOut != "" {
		return f.SelectOut, nil
	}
	return spec, nil
}

func (f *FakeRuntime) RunTurn(ctx context.Context, req TurnRequest) (TurnResult, error) {
	f.mu.Lock()
	f.Requests = append(f.Requests, req)
	fn := f.RunTurnFn
	var scripted *FakeTurnResult
	if len(f.Queue) > 0 {
		item := f.Queue[0]
		f.Queue = f.Queue[1:]
		scripted = &item
	}
	f.mu.Unlock()

	if fn != nil {
		return fn(ctx, req)
	}
	if ctx != nil && ctx.Err() != nil {
		return TurnResult{}, ctx.Err()
	}
	if scripted == nil {
		return TurnResult{}, nil
	}
	for _, delta := range scripted.Deltas {
		if ctx != nil && ctx.Err() != nil {
			return TurnResult{}, ctx.Err()
		}
		if req.Callbacks.OnTextDelta != nil {
			req.Callbacks.OnTextDelta(delta)
		}
	}
	if scripted.Err != nil {
		return scripted.Result, scripted.Err
	}
	return scripted.Result, nil
}

// CaptureResourceApproval returns no approved resources for the fake runtime.
func (f *FakeRuntime) CaptureResourceApproval() (*ResourceApproval, error) {
	return nil, nil
}

// CaptureResourceApprovalForScope returns no approved resources for the fake runtime.
func (f *FakeRuntime) CaptureResourceApprovalForScope(_ ResourceScope) (*ResourceApproval, error) {
	return nil, nil
}

func (f *FakeRuntime) Abort(ctx context.Context) error {
	f.mu.Lock()
	f.AbortCalls++
	fn := f.OnAbort
	err := f.AbortErr
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
	return err
}

func (f *FakeRuntime) Close() {
	f.mu.Lock()
	f.CloseCalls++
	if !f.Closed {
		f.Closed = true
	}
	fn := f.OnClose
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
}

var _ Runtime = (*FakeRuntime)(nil)
