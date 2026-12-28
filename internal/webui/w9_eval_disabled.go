//go:build !w9eval

package webui

import (
	"context"
	"net/http"
)

// w9EvalGate is a zero-cost no-op in normal (!w9eval) builds so experiment
// controls can never be activated by any HTTP request, header, or environment variable.
type w9EvalGate struct{}

func newW9EvalGate() w9EvalGate {
	return w9EvalGate{}
}

func (w9EvalGate) attachContext(ctx context.Context, _ *http.Request) (context.Context, error) {
	return ctx, nil
}

func w9OverridePiAPI(defaultAPI string) string {
	return defaultAPI
}
