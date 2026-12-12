//go:build !darwin && !linux

package pinger

import "testing"

// Platforms without native interface binding use the source-address bind
// instead, so the native bind is a no-op that never fails.
func TestBindToInterface_Other(t *testing.T) {
	if err := bindToInterface(nil, "any-iface", false); err != nil {
		t.Fatal(err)
	}
	if err := bindToInterface(nil, "", true); err != nil {
		t.Fatal(err)
	}
}
