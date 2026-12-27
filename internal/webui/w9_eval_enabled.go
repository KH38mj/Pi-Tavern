//go:build w9eval

package webui

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"os"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/agent"
)

const (
	envW9EvalToken       = "PI_TAVERN_W9_EVAL_TOKEN"
	headerW9EvalToken    = "X-Pi-Tavern-W9-Eval-Token"
	headerW9EvalGroup    = "X-Pi-Tavern-W9-Eval-Group"
	headerW9EvalControls = "X-Pi-Tavern-W9-Eval-Controls"
	minW9EvalTokenLen    = 16
)

// w9EvalGate attaches per-turn RecallExperimentControls ONLY in explicit
// `-tags w9eval` builds, ONLY when PI_TAVERN_W9_EVAL_TOKEN is configured at
// startup, ONLY for loopback requests presenting the matching token.
// Unsetting the env var immediately prevents child processes (e.g. bundled Pi)
// from inheriting or reading the token.
type w9EvalGate struct {
	token string
}

func newW9EvalGate() w9EvalGate {
	tok := strings.TrimSpace(os.Getenv(envW9EvalToken))
	if tok != "" {
		_ = os.Unsetenv(envW9EvalToken)
	}
	if len(tok) < minW9EvalTokenLen {
		return w9EvalGate{}
	}
	return w9EvalGate{token: tok}
}

func (g w9EvalGate) attachContext(ctx context.Context, r *http.Request) context.Context {
	if g.token == "" || r == nil {
		return ctx
	}
	if !operatorLoopback(r.RemoteAddr) {
		return ctx
	}
	toks := r.Header.Values(headerW9EvalToken)
	if len(toks) != 1 || subtle.ConstantTimeCompare([]byte(toks[0]), []byte(g.token)) != 1 {
		return ctx
	}
	if rawCtrls := r.Header.Values(headerW9EvalControls); len(rawCtrls) == 1 && strings.TrimSpace(rawCtrls[0]) != "" {
		var ctrl agent.RecallExperimentControls
		if err := json.Unmarshal([]byte(rawCtrls[0]), &ctrl); err == nil {
			// Never allow external JSON to inject callbacks, trusted turn
			// navigation binding, permissions, cues, or answers.
			ctrl.UseTurnNavigation = false
			ctrl.ShortCue = ""
			ctrl.NeutralNavigationOverride = ""
			ctrl.NeutralToolDescriptionFunc = nil
			ctrl.ShortCueProvider = nil
			return agent.WithRecallExperimentControls(ctx, ctrl)
		}
		return ctx
	}
	groups := r.Header.Values(headerW9EvalGroup)
	if len(groups) != 1 {
		return ctx
	}
	if ctrl, ok := agent.ControlsForW9NavigationGroup(agent.RecallExperimentGroup(groups[0])); ok {
		return agent.WithRecallExperimentControls(ctx, ctrl)
	}
	return ctx
}
