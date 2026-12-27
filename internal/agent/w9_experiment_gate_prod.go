//go:build !w9eval

package agent

import (
	"context"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

// w9EvalControlsAllowed restricts W9 experiment controls to `go test` runs in
// normal (!w9eval) builds. Production binaries always return false.
func w9EvalControlsAllowed() bool {
	return testing.Testing()
}

func (e *Engine) bindW9TurnNavigationControls(
	ctx context.Context,
	evalCtrl *RecallExperimentControls,
	_ *store.Session,
	_ *card.ParsedCard,
	_ turnWorkspaceState,
	_ []store.Turn,
	_ *strictTurnView,
	_ []string,
	_ bool,
) (context.Context, *RecallExperimentControls) {
	return ctx, evalCtrl
}
