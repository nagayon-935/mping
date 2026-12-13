package main

import (
	"os/exec"
	"testing"
)

// recordStart replaces the process start with a recorder and the effective
// UID with euid, returning what the start function configured.
func recordStart(t *testing.T, euid int, id identity) *exec.Cmd {
	t.Helper()
	origStart, origEuid := startCmd, processEuid
	t.Cleanup(func() { startCmd, processEuid = origStart, origEuid })
	processEuid = func() int { return euid }
	var recorded *exec.Cmd
	startCmd = func(cmd *exec.Cmd) error {
		recorded = cmd
		return nil
	}

	cmd := exec.Command("/nonexistent/mping", "__child")
	if err := startUnprivileged(cmd, id); err != nil {
		t.Fatalf("startUnprivileged: %v", err)
	}
	if recorded != cmd {
		t.Fatal("startUnprivileged did not start the command")
	}
	return cmd
}

func TestStartUnprivilegedDropsCredentialsAtForkWhenRunningAsRoot(t *testing.T) {
	// Arrange + Act: a setuid-root (or sudo) parent starting a child as id.
	cmd := recordStart(t, 0, identity{uid: 501, gid: 20})

	// Assert: the kernel drops to id before exec, so a binary swapped into
	// the executable's path never runs as root; the groups stay as inherited.
	attr := cmd.SysProcAttr
	if attr == nil || attr.Credential == nil {
		t.Fatalf("SysProcAttr = %+v, want a Credential", attr)
	}
	if c := attr.Credential; c.Uid != 501 || c.Gid != 20 || !c.NoSetGroups {
		t.Fatalf("Credential = %+v, want uid 501 gid 20 with NoSetGroups", c)
	}
	if !attr.Setpgid {
		t.Fatal("the child must keep its own process group")
	}
}

func TestStartUnprivilegedLeavesCredentialsAloneWhenNotRoot(t *testing.T) {
	// Arrange + Act
	cmd := recordStart(t, 501, identity{uid: 501, gid: 20})

	// Assert
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Credential != nil {
		t.Fatalf("SysProcAttr = %+v, want no Credential", cmd.SysProcAttr)
	}
	if !cmd.SysProcAttr.Setpgid {
		t.Fatal("the child must keep its own process group")
	}
}
