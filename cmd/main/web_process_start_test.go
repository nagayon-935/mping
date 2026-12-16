package main

import (
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/privilege"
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

// lockProbeWait is how long the tests below give a goroutine to do what the
// privilege lock must keep it from doing.
const lockProbeWait = 50 * time.Millisecond

func TestStartUnprivilegedIgnoresATemporaryPrivilegeDrop(t *testing.T) {
	// Arrange: a setuid-root mping whose effective UID is the user's while
	// an AsRealUser section (saving a report, reading the hosts file) runs.
	origStart, origEuid := startCmd, processEuid
	t.Cleanup(func() { startCmd, processEuid = origStart, origEuid })
	var euid atomic.Int64
	euidRead := make(chan struct{}, 1)
	processEuid = func() int {
		v := int(euid.Load())
		select {
		case euidRead <- struct{}{}:
		default:
		}
		return v
	}
	startCmd = func(*exec.Cmd) error { return nil }
	cmd := exec.Command("/nonexistent/mping", "__child")
	started := make(chan error, 1)

	// Act: the child is started while the section is in progress.
	if err := privilege.AsRealUser(func() error {
		euid.Store(501)
		go func() { started <- startUnprivileged(cmd, identity{uid: 501, gid: 20}) }()
		select {
		case <-euidRead:
		case <-time.After(lockProbeWait):
		}
		euid.Store(0)
		return nil
	}); err != nil {
		t.Fatalf("AsRealUser: %v", err)
	}
	if err := <-started; err != nil {
		t.Fatalf("startUnprivileged: %v", err)
	}

	// Assert: root is back by the time of the fork, so the child must still
	// be switched to the user.
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Credential == nil {
		t.Fatalf("SysProcAttr = %+v, want a Credential: the child would run as root", cmd.SysProcAttr)
	}
}

func TestStartUnprivilegedKeepsPrivilegesUntilTheChildHasStarted(t *testing.T) {
	// Arrange: a start during which another goroutine wants to drop the
	// effective IDs, which switching the child's credentials needs.
	origStart := startCmd
	t.Cleanup(func() { startCmd = origStart })
	dropped := make(chan struct{})
	droppedDuringStart := false
	startCmd = func(*exec.Cmd) error {
		go func() {
			_ = privilege.AsRealUser(func() error { return nil })
			close(dropped)
		}()
		select {
		case <-dropped:
			droppedDuringStart = true
		case <-time.After(lockProbeWait):
		}
		return nil
	}

	// Act
	err := startUnprivileged(exec.Command("/nonexistent/mping", "__child"), identity{uid: 501, gid: 20})
	<-dropped

	// Assert
	if err != nil {
		t.Fatalf("startUnprivileged: %v", err)
	}
	if droppedDuringStart {
		t.Fatal("an AsRealUser section ran while the child was being started")
	}
}
