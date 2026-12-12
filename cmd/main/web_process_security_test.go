package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// stubWebDrop records the identity runWebProcess drops to and refuses to
// continue, so the test never starts a real frontend.
func stubWebDrop(t *testing.T) *[]identity {
	t.Helper()
	var got []identity
	orig := dropWebProcess
	t.Cleanup(func() { dropWebProcess = orig })
	dropWebProcess = func(uid, gid int) error {
		got = append(got, identity{uid: uid, gid: gid})
		return os.ErrPermission
	}
	return &got
}

// `mping __web` is reachable by anyone who can run the (setuid) binary, so
// the identity it drops to must come from the process itself, never from
// its arguments: a missing or root --uid must not keep privileges.
func TestWebProcessAlwaysDropsToItsOwnIdentity(t *testing.T) {
	want := webProcessIdentity()
	for _, args := range [][]string{
		{"--socket", "/nonexistent/api.sock"},
		{"--socket", "/nonexistent/api.sock", "--uid", "0", "--gid", "0"},
	} {
		got := stubWebDrop(t)
		var out bytes.Buffer
		if code := runWebProcess(args, strings.NewReader(""), &out); code == 0 {
			t.Errorf("args %v: exit 0 although dropping privileges failed", args)
		}
		if len(*got) != 1 || (*got)[0] != want {
			t.Errorf("args %v: dropped to %v, want exactly [%v]", args, *got, want)
		}
	}
}

// Cleanup removes only a socket mping itself created: api.sock inside a
// mping-web-* directory. Any other path passed to __web is left alone.
func TestWebProcessCleanupOnlyTouchesItsOwnSocket(t *testing.T) {
	tmp := t.TempDir()
	tests := []struct {
		socket string
		ok     bool
	}{
		{filepath.Join(tmp, "mping-web-123", "api.sock"), true},
		{filepath.Join(tmp, "mping-web-123", "other"), false},
		{filepath.Join(tmp, "etc", "api.sock"), false},
		{"/etc/passwd", false},
		{"api.sock", false},
	}
	for _, tt := range tests {
		_, _, ok := webSocketCleanupPaths(tt.socket)
		if ok != tt.ok {
			t.Errorf("webSocketCleanupPaths(%q) ok = %v, want %v", tt.socket, ok, tt.ok)
		}
	}
}

// As root, listenWebSocket must hand the socket to the user before the
// directory: once the directory is the user's, they could swap api.sock for
// a symlink and have root chown its target. The chown must also not follow
// a symlink.
func TestListenWebSocketChownsSocketBeforeDirectory(t *testing.T) {
	origEUID, origChown := webGeteuid, webChown
	t.Cleanup(func() { webGeteuid, webChown = origEUID, origChown })
	webGeteuid = func() int { return 0 }
	var order []string
	webChown = func(path string, _, _ int) error {
		if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSymlink != 0 {
			t.Errorf("chown on %q that is missing or a symlink", path)
		}
		order = append(order, filepath.Base(path))
		return nil
	}
	dir, socket, ln, err := listenWebSocket(webProcessIdentity())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close(); os.RemoveAll(dir) })

	want := []string{filepath.Base(socket), filepath.Base(dir)}
	if len(order) != 2 || order[0] != want[0] || order[1] != want[1] {
		t.Fatalf("chown order = %v, want %v", order, want)
	}
}

// The real chown seam must not follow symlinks.
func TestWebChownDoesNotFollowSymlinks(t *testing.T) {
	if reflectFuncName(webChown) != reflectFuncName(os.Lchown) {
		t.Fatalf("webChown is %s, want os.Lchown", reflectFuncName(webChown))
	}
}

func reflectFuncName(f any) string {
	return runtime.FuncForPC(reflect.ValueOf(f).Pointer()).Name()
}

// A setuid-root mping must not let $TMPDIR choose where root creates and
// chowns the socket directory: that would hand the caller a directory of
// their own inside any root-owned path (e.g. TMPDIR=/etc/sudoers.d).
func TestListenWebSocketIgnoresTMPDIRAsRoot(t *testing.T) {
	short, err := os.MkdirTemp("/tmp", "tmpd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	t.Setenv("TMPDIR", short)
	origEUID, origChown := webGeteuid, webChown
	t.Cleanup(func() { webGeteuid, webChown = origEUID, origChown })
	webGeteuid = func() int { return 0 }
	webChown = func(string, int, int) error { return nil }

	dir, _, ln, err := listenWebSocket(webProcessIdentity())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close(); os.RemoveAll(dir) })
	if got := filepath.Dir(dir); got != "/tmp" {
		t.Fatalf("socket directory created in %q, want /tmp", got)
	}
}

// Once the socket directory is the user's, root must not delete by path in
// it: the user can swap the directory for a symlink, and root's unlink of
// .../api.sock (the listener's unlink-on-close) or RemoveAll would follow it.
// The listener therefore keeps the file, and cleanup runs as the real user.
func TestWebSocketCleanupNeverRunsAsRootThroughTheUsersDirectory(t *testing.T) {
	origEUID, origChown, origAs := webGeteuid, webChown, asRealUser
	t.Cleanup(func() { webGeteuid, webChown, asRealUser = origEUID, origChown, origAs })
	webGeteuid = func() int { return 0 }
	webChown = func(string, int, int) error { return nil }
	asUser := 0
	asRealUser = func(fn func() error) error { asUser++; return fn() }

	dir, socket, ln, err := listenWebSocket(webProcessIdentity())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln.Close()
	if _, err := os.Lstat(socket); err != nil {
		t.Fatalf("closing the listener as root unlinked %s: %v", socket, err)
	}

	removeWebDir(dir)
	if asUser != 1 {
		t.Fatalf("removeWebDir ran %d sections as the real user, want 1", asUser)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("directory %s still exists (err %v)", dir, err)
	}
}

// A relative $TMPDIR must not yield a relative socket path: the web process
// only cleans up absolute mping-web-*/api.sock paths.
func TestListenWebSocketUsesAnAbsolutePath(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("rel", 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", "rel")
	dir, socket, ln, err := listenWebSocket(webProcessIdentity())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close(); os.RemoveAll(dir) })
	if _, _, ok := webSocketCleanupPaths(socket); !ok {
		t.Fatalf("socket %q is not one the web process would clean up", socket)
	}
}
