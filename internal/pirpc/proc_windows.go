//go:build windows

package pirpc

import (
	"os/exec"
	"strconv"
	"syscall"
)

func hideConsoleWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
}

func terminateProcessTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	// taskkill /T targets only this process tree, never all node/pi processes.
	killer := exec.Command("taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F")
	hideConsoleWindow(killer)
	if err := killer.Run(); err != nil {
		return cmd.Process.Kill()
	}
	return nil
}
