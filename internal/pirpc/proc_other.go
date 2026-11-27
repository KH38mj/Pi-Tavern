//go:build !windows

package pirpc

import "os/exec"

func hideConsoleWindow(_ *exec.Cmd) {}
