//go:build !w9eval

package agent

import "testing"

// w9EvalControlsAllowed restricts W9 experiment controls to `go test` runs in
// normal (!w9eval) builds. Production binaries always return false.
func w9EvalControlsAllowed() bool {
	return testing.Testing()
}
