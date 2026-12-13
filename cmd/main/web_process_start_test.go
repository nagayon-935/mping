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
	cases := []struct {
		name          string
		id            identity
		wantKeepGroup bool
	}{
		// The web process may run as another user than the invoker (the
		// caller under sudo, or nobody): root's supplementary groups must
		// not follow it.
		{"web identity clears the groups", identity{uid: 501, gid: 20}, false},
		// The watcher runs as the invoking user of a setuid mping, whose
		// inherited groups are that user's own.
		{"watcher keeps the invoking user's groups", identity{uid: 501, gid: 20, keepGroups: true}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange + Act: a setuid-root (or sudo) parent starting a child as id.
			cmd := recordStart(t, 0, tc.id)

			// Assert: the kernel drops to id before exec, so a binary swapped
			// into the executable's path never runs as root.
			attr := cmd.SysProcAttr
			if attr == nil || attr.Credential == nil {
				t.Fatalf("SysProcAttr = %+v, want a Credential", attr)
			}
			c := attr.Credential
			if c.Uid != 501 || c.Gid != 20 {
				t.Fatalf("Credential = %+v, want uid 501 gid 20", c)
			}
			if c.NoSetGroups != tc.wantKeepGroup || len(c.Groups) != 0 {
				t.Fatalf("Credential = %+v, want NoSetGroups=%v and no groups set", c, tc.wantKeepGroup)
			}
			if !attr.Setpgid {
				t.Fatal("the child must keep its own process group")
			}
		})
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
