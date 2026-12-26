package pirpc

import "context"

// Runtime is the minimal adapter contract shared by the RPC runtime and future
// SDK-backed runtimes. The rest of the application depends on this interface
// instead of the concrete JSONL process client where possible.
//
// Implementations must:
//   - keep model discovery separate from actual selection;
//   - execute at most one turn per call and return at most one terminal result;
//   - deliver stream callbacks in order, and stop delivering callbacks once the
//     turn context is cancelled;
//   - make Abort and Close idempotent and safe to call after failures.
//
// The contract is intentionally small for B2. Tool authorization and durable
// turn ownership are layered on top of this interface in later stages.
type Runtime interface {
	GetStatus(ctx context.Context) Status
	ListModels(ctx context.Context) ([]ModelInfo, string, error)
	SelectModel(ctx context.Context, spec string) (string, error)
	RunTurn(ctx context.Context, req TurnRequest) (TurnResult, error)
	CaptureResourceApproval() (*ResourceApproval, error)
	CaptureResourceApprovalForScope(scope ResourceScope) (*ResourceApproval, error)
	Abort(ctx context.Context) error
	Close()
}

var _ Runtime = (*Client)(nil)
