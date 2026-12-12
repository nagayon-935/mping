package main

import (
	"bytes"
	"os"
	"path/filepath"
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
