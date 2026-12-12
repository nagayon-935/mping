package main

import (
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/pinger"
)

func TestRestartKeepsPortAndHTTPResultsButResetClearsThem(t *testing.T) {
	sup, _ := newStateTestSupervisor(t)
	// The fixture target has no IP and the URLs fail to parse, so the check
	// goroutines never perform network I/O. Duplicate port/URL specs verify
	// that reuse pairs results in order.
	sup.cfg.portSpecs = []pinger.PortSpec{
		{Port: 443, Protocol: "tcp"},
		{Port: 443, Protocol: "tcp"},
	}
	sup.cfg.httpURLs = []string{"://no-scheme", "://no-scheme"}
	target := sup.cfg.targets[0]

	if err := doCmd(t, sup, cmdStart); err != nil {
		t.Fatalf("cmdStart: %v", err)
	}
	t.Cleanup(func() { _ = doCmd(t, sup, cmdTerminate) })
	for range 3 {
		target.PortResults()[0].SetResult("Open", time.Millisecond)
		sup.httpChecker.Results()[0].SetResult(200, time.Millisecond, nil)
	}
	target.PortResults()[1].SetResult("Open", time.Millisecond)
	sup.httpChecker.Results()[1].SetResult(200, time.Millisecond, nil)

	if err := doCmd(t, sup, cmdStop); err != nil {
		t.Fatalf("cmdStop: %v", err)
	}
	// Reset while stopped keeps port/HTTP results, and cmdRestart must still preserve them.
	if err := doCmd(t, sup, cmdResetStats); err != nil {
		t.Fatalf("stopped reset: %v", err)
	}
	if err := doCmd(t, sup, cmdRestart); err != nil {
		t.Fatalf("cmdRestart: %v", err)
	}

	if got := target.GetView().PortResults[0].OpenCount; got != 3 {
		t.Errorf("port[0] OpenCount after stopped reset + restart = %d, want 3", got)
	}
	if got := target.GetView().PortResults[1].OpenCount; got != 1 {
		t.Errorf("port[1] OpenCount after stopped reset + restart = %d, want 1", got)
	}
	if got := sup.httpChecker.Results()[0].GetView().UpCount; got != 3 {
		t.Errorf("HTTP[0] UpCount after stopped reset + restart = %d, want 3", got)
	}
	if got := sup.httpChecker.Results()[1].GetView().UpCount; got != 1 {
		t.Errorf("HTTP[1] UpCount after stopped reset + restart = %d, want 1", got)
	}

	if err := doCmd(t, sup, cmdResetStats); err != nil {
		t.Fatalf("running reset: %v", err)
	}
	if got := target.GetView().PortResults[0].OpenCount; got != 0 {
		t.Errorf("port[0] OpenCount after reset = %d, want 0", got)
	}
	if got := target.GetView().PortResults[1].OpenCount; got != 0 {
		t.Errorf("port[1] OpenCount after reset = %d, want 0", got)
	}
	if got := sup.httpChecker.Results()[0].GetView().UpCount; got != 0 {
		t.Errorf("HTTP[0] UpCount after reset = %d, want 0", got)
	}
	if got := sup.httpChecker.Results()[1].GetView().UpCount; got != 0 {
		t.Errorf("HTTP[1] UpCount after reset = %d, want 0", got)
	}
}
