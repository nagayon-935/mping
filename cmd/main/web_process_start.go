package main

import (
	"os"
	"os/exec"
	"syscall"

	"github.com/nagayon-935/mping/internal/privilege"
)

// Seams for tests: the effective UID the start logic sees and the actual
// process start.
var (
	processEuid = os.Geteuid
	startCmd    = func(cmd *exec.Cmd) error { return cmd.Start() }
)

// childSysProcAttr is the attributes for a helper process (`mping __web`,
// `mping __watch`) that mping re-executes from os.Executable().
//
// While mping's effective UID is root, it must not exec that path as root:
// install locations such as /usr/local/bin are often writable by the user,
// who could swap in their own binary while a setuid mping runs. So a root
// parent has the kernel switch the child to id between fork and exec. A
// genuine setuid-root mping regains root through its setuid bit on exec and
// then drops itself as before; a substituted binary only ever has id.
// The supplementary groups are cleared unless id.keepGroups: the web process
// may run as another user than the invoker (the caller under sudo, or
// nobody), who must not get root's groups; the watcher of a setuid mping
// keeps the inherited ones, which are the invoking user's own.
func childSysProcAttr(id identity) *syscall.SysProcAttr {
	attr := &syscall.SysProcAttr{Setpgid: true}
	if processEuid() == 0 {
		attr.Credential = &syscall.Credential{
			Uid:         uint32(id.uid), //nolint:gosec // IDs are non-negative and fit 32 bits
			Gid:         uint32(id.gid), //nolint:gosec
			NoSetGroups: id.keepGroups,
		}
	}
	return attr
}

// startChildAs starts cmd as id (see childSysProcAttr). Looking at the
// effective UID and forking are one Privileged section: an AsRealUser
// section lowers the UID of the whole process for a moment, and a child
// whose attributes were chosen then but which was forked after root came
// back would run as root. Callers must not be inside AsRealUser.
func startChildAs(cmd *exec.Cmd, id identity) error {
	return startChildPrepared(cmd, id, func() error { return nil })
}

// startChildPrepared is startChildAs calling prepare right before the fork,
// on the same goroutine and with cmd.SysProcAttr already set.
func startChildPrepared(cmd *exec.Cmd, id identity, prepare func() error) error {
	return privilege.Privileged(func() error {
		cmd.SysProcAttr = childSysProcAttr(id)
		if err := prepare(); err != nil {
			return err
		}
		return startCmd(cmd)
	})
}
