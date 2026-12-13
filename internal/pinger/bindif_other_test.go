//go:build !darwin && !linux

package pinger

import "testing"

// Platforms without native interface binding use the source-address bind
// instead, so the native bind is a no-op that never fails.
func TestBindRawConnToInterface_OtherIsANoOp(t *testing.T) {
	for _, v6 := range []bool{false, true} {
		if err := bindRawConnToInterface(nil, "any-iface", v6); err != nil {
			t.Fatalf("bindRawConnToInterface(v6=%v) = %v, want nil", v6, err)
		}
	}
}

// With no native bind, bindToInterface never touches the socket, so even a
// conn whose raw socket is unavailable is accepted.
func TestBindToInterface_OtherSkipsTheNativeBind(t *testing.T) {
	for _, iface := range []string{"any-iface", ""} {
		if err := bindToInterface(&syscallConnErrConn{}, iface, false); err != nil {
			t.Fatalf("bindToInterface(%q) = %v, want nil", iface, err)
		}
	}
}
