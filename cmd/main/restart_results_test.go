package main

import (
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/pinger"
)

func TestRestartKeepsPortAndHTTPResultsButResetClearsThem(t *testing.T) {
	sup, _ := newStateTestSupervisor(t)
	// The fixture target has no IP and the URL fails to parse, so the check
	// goroutines never perform network I/O.
	sup.cfg.portSpecs = []pinger.PortSpec{{Port: 443, Protocol: "tcp"}}
	sup.cfg.httpURLs = []string{"://no-scheme"}
	target := sup.cfg.targets[0]

	if err := doCmd(t, sup, cmdStart); err != nil {
		t.Fatalf("cmdStart: %v", err)
	}
	t.Cleanup(func() { _ = doCmd(t, sup, cmdTerminate) })
	for range 3 {
		target.PortResults()[0].SetResult("Open", time.Millisecond)
		sup.httpChecker.Results()[0].SetResult(200, time.Millisecond, nil)
	}

	if err := doCmd(t, sup, cmdStop); err != nil {
		t.Fatalf("cmdStop: %v", err)
	}
	if err := doCmd(t, sup, cmdStart); err != nil {
		t.Fatalf("restart: %v", err)
	}

	if got := target.GetView().PortResults[0].OpenCount; got != 3 {
		t.Errorf("port OpenCount after restart = %d, want 3", got)
	}
	if got := sup.httpChecker.Results()[0].GetView().UpCount; got != 3 {
		t.Errorf("HTTP UpCount after restart = %d, want 3", got)
	}

	if err := doCmd(t, sup, cmdResetStats); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if got := target.GetView().PortResults[0].OpenCount; got != 0 {
		t.Errorf("port OpenCount after reset = %d, want 0", got)
	}
	if got := sup.httpChecker.Results()[0].GetView().UpCount; got != 0 {
		t.Errorf("HTTP UpCount after reset = %d, want 0", got)
	}
}
