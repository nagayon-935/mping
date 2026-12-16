//go:build integration

package main

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/remote"
	"github.com/nagayon-935/mping/internal/stats"
)

// The real `mping __probe` with real ICMP to the loopback address; only ssh
// is left out. It needs the privileges of the other integration tests.
func TestIntegration_ProbeProcessMeasuresLoopback(t *testing.T) {
	target := stats.NewTargetStats("127.0.0.1")
	stderr := &remote.TailBuffer{}
	c := &remote.Conn{
		Start: func() (*remote.Process, error) {
			cmd := exec.Command(os.Args[0], probeProcessCommand)
			cmd.Stderr = stderr
			stdin, err := cmd.StdinPipe()
			if err != nil {
				return nil, err
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				return nil, err
			}
			return &remote.Process{Stdin: stdin, Stdout: stdout, Stderr: stderr.String,
				Wait: func() int { _ = cmd.Wait(); return cmd.ProcessState.ExitCode() },
				Kill: func() { _ = cmd.Process.Kill() }}, cmd.Start()
		},
		Targets:  []remote.Target{{ID: 1, Host: "127.0.0.1"}},
		Settings: remote.Start{IntervalMS: 100, TimeoutMS: 1000, Size: 56, Network: "ip", Route: remote.RouteMTR},
		Ingest:   remote.NewIngest(map[uint32]*stats.TargetStats{1: target}, 0),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Run(ctx); err != nil {
		t.Fatalf("Run = %v", err)
	}
	v := target.GetView()
	if v.Recv < 10 || v.Loss != 0 || v.Interrupted != 0 || v.Sent != v.Recv+v.Cancelled {
		t.Fatalf("sent=%d recv=%d loss=%d cancelled=%d interrupted=%d, want replies only", v.Sent, v.Recv, v.Loss, v.Cancelled, v.Interrupted)
	}
	if len(v.MTRHops) != 1 || v.MTRHops[0].IP != "127.0.0.1" || v.MTRHops[0].Recv == 0 || v.MTRError != "" {
		t.Fatalf("route = %+v (error %q), want the one hop answering", v.MTRHops, v.MTRError)
	}
	t.Logf("sent=%d recv=%d avg=%v ip=%s mtu=%d", v.Sent, v.Recv, v.AvgRTT, v.IP, v.IfaceMTU)
}
