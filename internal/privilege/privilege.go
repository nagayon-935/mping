// Package privilege lets a setuid-root mping touch files as the user who
// invoked it while keeping root for the raw ICMP sockets it needs.
//
// File I/O runs inside AsRealUser, which temporarily switches the effective
// UID/GID to the real ones, so the kernel itself enforces the invoking
// user's permissions (no access(2)-then-open race). Effective IDs are
// process-wide, so privileged operations (opening raw sockets, binding to a
// device) run inside Privileged, which never overlaps an AsRealUser section.
package privilege

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
)

// sys uses the real process credentials. On Linux, Go applies
// seteuid/setegid to every thread of the process.
var sys = credentials{
	getuid: os.Getuid, geteuid: os.Geteuid,
	getgid: os.Getgid, getegid: os.Getegid,
	seteuid: syscall.Seteuid, setegid: syscall.Setegid,
	setuid: syscall.Setuid, setgid: syscall.Setgid, setgroups: syscall.Setgroups,
	capabilities: capabilities,
}

// credentials holds the process-credential calls; tests swap in a fake.
type credentials struct {
	getuid, geteuid, getgid, getegid func() int
	seteuid, setegid                 func(int) error
	setuid, setgid                   func(int) error
	setgroups                        func([]int) error
	// capabilities reports Linux capabilities the process still holds; ""
	// when there are none (or the platform has none).
	capabilities func() (string, error)
}

// mu is held shared by Privileged sections and exclusively by AsRealUser,
// so no privileged operation runs while privileges are dropped.
var mu sync.RWMutex

// Privileged runs fn, an operation that needs mping's elevated privileges,
// waiting for any in-progress AsRealUser section to finish first.
// Privileged sections may run concurrently with each other.
// Privileged and AsRealUser must not be nested within each other: doing so
// can deadlock when privileges need to be dropped.
func Privileged(fn func() error) error {
	mu.RLock()
	defer mu.RUnlock()
	return fn()
}

// AsRealUser runs fn with the effective UID/GID set to the real ones when
// the process runs setuid/setgid, restoring them afterwards. When the IDs
// already match (ordinary run, sudo, setcap) it just runs fn.
// If privileges can't be dropped, fn is not run. A failure to restore them
// is returned joined with fn's own error.
// AsRealUser and Privileged must not be nested within each other: doing so
// can deadlock when privileges need to be dropped.
func AsRealUser(fn func() error) (err error) {
	// Read the IDs only under the lock: while another AsRealUser has them
	// dropped they match, and skipping the lock then would let fn run as
	// root once that section restores them.
	mu.Lock()
	defer mu.Unlock()
	uid, euid := sys.getuid(), sys.geteuid()
	gid, egid := sys.getgid(), sys.getegid()
	if uid == euid && gid == egid {
		return fn()
	}

	// Drop the group first: changing it requires the privileges the
	// user switch gives up.
	if err := sys.setegid(gid); err != nil {
		return fmt.Errorf("drop privileges: %w", err)
	}
	if err := sys.seteuid(uid); err != nil {
		if rerr := sys.setegid(egid); rerr != nil {
			return fmt.Errorf("drop privileges: %w (restoring group also failed: %v)", err, rerr)
		}
		return fmt.Errorf("drop privileges: %w", err)
	}
	defer func() {
		if rerr := restore(euid, egid); rerr != nil {
			err = errors.Join(err, rerr)
		}
	}()
	return fn()
}

// restore regains the original effective IDs, user first so that the
// group change is permitted again.
func restore(euid, egid int) error {
	if err := sys.seteuid(euid); err != nil {
		return fmt.Errorf("restore privileges: %w", err)
	}
	if err := sys.setegid(egid); err != nil {
		return fmt.Errorf("restore privileges: %w", err)
	}
	return nil
}

// DropTo permanently switches the process to uid and gid, clearing its
// supplementary groups when it may, and then makes sure nothing privileged
// is left: root cannot be regained and, on Linux, no capability remains.
// It is for a process that never needs privileges again; nothing restores
// them.
func DropTo(uid, gid int) error {
	if sys.geteuid() == 0 {
		if err := sys.setgroups([]int{}); err != nil {
			return fmt.Errorf("drop supplementary groups: %w", err)
		}
	}
	return dropTo(uid, gid)
}

// DropToRealUser is DropTo for the real user and group, keeping the
// supplementary groups the process inherited. Those are the invoking user's
// (as AsRealUser, which leaves them alone, also assumes), so a process that
// must reach what the user reaches through them, such as a directory
// readable only by one of the user's groups, still can.
func DropToRealUser() error {
	return dropTo(sys.getuid(), sys.getgid())
}

// dropTo switches to uid and gid for good and verifies the result.
func dropTo(uid, gid int) error {
	// The group first: changing it needs the privileges setuid gives up.
	if err := sys.setgid(gid); err != nil {
		return fmt.Errorf("drop group: %w", err)
	}
	if err := sys.setuid(uid); err != nil {
		return fmt.Errorf("drop user: %w", err)
	}
	if sys.getuid() != uid || sys.geteuid() != uid || sys.getgid() != gid || sys.getegid() != gid {
		return errors.New("drop privileges: the process IDs did not change")
	}
	if uid != 0 && sys.seteuid(0) == nil {
		return errors.New("drop privileges: root can still be regained")
	}
	caps, err := sys.capabilities()
	if err != nil {
		return fmt.Errorf("drop privileges: %w", err)
	}
	if caps != "" {
		return fmt.Errorf("drop privileges: capabilities remain (%s)", caps)
	}
	return nil
}
