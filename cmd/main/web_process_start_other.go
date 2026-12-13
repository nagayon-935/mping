//go:build !linux

package main

import (
	"os/exec"
)

// startUnprivileged starts cmd in a process group of its own, so signals
// the terminal sends mping's group (Ctrl-C before the TUI takes the
// keyboard) do not end the web UI alone; it exits when mping closes its
// stdin. The web process drops any setuid root itself (runWebProcess).
func startUnprivileged(cmd *exec.Cmd, id identity) error {
	cmd.SysProcAttr = childSysProcAttr(id)
	return startCmd(cmd)
}
