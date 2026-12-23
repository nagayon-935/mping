package main

import (
	"fmt"
	"os/exec"
	"runtime"

	"golang.org/x/sys/unix"
)

// startUnprivileged starts cmd without any privilege mping was installed
// with. no_new_privs keeps exec from granting the file capabilities or
// setuid root of the binary, but not from passing on what the caller already
// holds: with file capabilities (setcap) that is CAP_NET_RAW, so the thread
// gives its capabilities up first. Both are per thread and inherited by a
// child forked from it, so they are set on a locked thread that is retired
// afterwards: neither can be undone. As on other Unix systems, the process
// also gets a process group of its own (see web_process_start_other.go).
func startUnprivileged(cmd *exec.Cmd, id identity) error {
	errc := make(chan error, 1)
	go func() {
		// Never unlocked: the goroutine's exit ends the thread with it.
		runtime.LockOSThread()
		if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
			errc <- fmt.Errorf("set no_new_privs: %w", err)
			return
		}
		errc <- startChildPrepared(cmd, id, func() error {
			if cmd.SysProcAttr.Credential != nil {
				// A root parent needs its capabilities to switch the child
				// to id, and that switch clears them in the child.
				return nil
			}
			return dropThreadCapabilities()
		})
	}()
	return <-errc
}

// dropThreadCapabilities empties the calling thread's capability sets.
func dropThreadCapabilities() error {
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var none [2]unix.CapUserData // version 3 takes two 32-bit halves
	if err := unix.Capset(&hdr, &none[0]); err != nil {
		return fmt.Errorf("drop capabilities: %w", err)
	}
	return nil
}
