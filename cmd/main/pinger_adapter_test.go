package main

import (
	"testing"

	"github.com/nagayon-935/mping/internal/mtr"
	"github.com/nagayon-935/mping/internal/pinger"
)

// TestPingerAdapter_MTRProber verifies the architecture-seam fix: the real
// *pingerAdapter satisfies pingerController.MTRProber() by wrapping its
// underlying *pinger.Pinger in a pingerMTRAdapter, without any downcast at
// the call site.
func TestPingerAdapter_MTRProber(t *testing.T) {
	adapter := &pingerAdapter{Pinger: pinger.NewPingerWithOptions(nil, pinger.Options{})}
	prober := adapter.MTRProber()
	if prober == nil {
		t.Fatal("expected non-nil mtr.HopProber")
	}

	// Drive it through mtr.NewEngine to confirm it satisfies the real
	// interface contract end-to-end, not just type-checks.
	engine := mtr.NewEngine(prober, nil, mtr.Config{})
	engine.Start()
	engine.Stop()
}
