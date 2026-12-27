//go:build w9eval

package agent

// w9EvalControlsAllowed enables W9 experiment controls in explicit `-tags w9eval`
// test/evaluation builds.
func w9EvalControlsAllowed() bool {
	return true
}
