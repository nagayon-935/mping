package main

import (
	"bytes"
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/pinger"
	"github.com/nagayon-935/mping/internal/stats"
	"github.com/nagayon-935/mping/internal/ui"
)

// An expired --duration must cut the initial PMTU probe short and must not
// start measuring afterwards.
func TestRunDurationBoundsInitialPMTUProbe(t *testing.T) {
	var started, uiRan, probed atomic.Bool
	stubRunSeams(t, func(ui.RunOptions) error {
		uiRan.Store(true)
		return nil
	})
	newPinger = func([]*stats.TargetStats, pinger.Options) pingerController {
		return &fakePinger{
			onStart: func() { started.Store(true) },
			discoverPathContext: func(ctx context.Context, _ string) (pinger.PathMTUResult, error) {
				probed.Store(true)
				select {
				case <-ctx.Done():
					return pinger.PathMTUResult{}, ctx.Err()
				case <-time.After(5 * time.Second):
					return pinger.PathMTUResult{}, nil
				}
			},
		}
	}
	var out, errOut bytes.Buffer

	begin := time.Now()
	code := run([]string{"-m", "--duration", "200ms", "127.0.0.1"}, &out, &errOut)

	if !probed.Load() {
		t.Fatal("initial PMTU probe never ran before --duration expired")
	}
	if elapsed := time.Since(begin); elapsed > 3*time.Second {
		t.Errorf("run took %s; the PMTU probe ignored --duration", elapsed)
	}
	if started.Load() || uiRan.Load() {
		t.Errorf("measurement started after the duration expired (pinger=%v ui=%v)", started.Load(), uiRan.Load())
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0; stderr=%s", code, errOut.String())
	}
	if strings.Contains(errOut.String(), "PMTU discovery failed") {
		t.Errorf("duration expiry reported per-target PMTU failure: %q", errOut.String())
	}
}
