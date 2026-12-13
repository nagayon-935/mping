package main

import (
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
)

func TestResetWhileStoppedKeepsLastRouteAndClearsCounters(t *testing.T) {
	sup, _ := newStateTestSupervisor(t)
	target := sup.cfg.targets[0]
	m := target.MTR()
	m.EnsureLen(2)
	m.SetIP(1, "10.0.0.1", stats.HopAnnotation{ASN: "AS64500"})
	m.SetIP(2, "10.0.0.2", stats.HopAnnotation{})
	m.RecordReply(1, "10.0.0.1", stats.HopAnnotation{}, 5*time.Millisecond)
	target.OnSuccess(time.Millisecond, 64)

	if err := doCmd(t, sup, cmdStart); err != nil {
		t.Fatalf("cmdStart: %v", err)
	}
	if err := doCmd(t, sup, cmdStop); err != nil {
		t.Fatalf("cmdStop: %v", err)
	}
	if err := doCmd(t, sup, cmdResetStats); err != nil {
		t.Fatalf("cmdResetStats: %v", err)
	}

	if got := target.GetView().Recv; got != 0 {
		t.Errorf("Recv after reset = %d, want 0", got)
	}
	hops := m.View()
	if len(hops) != 2 {
		t.Fatalf("hops after stopped reset = %d, want the last route (2)", len(hops))
	}
	if hops[0].IP != "10.0.0.1" || hops[0].ASN != "AS64500" || hops[1].IP != "10.0.0.2" {
		t.Errorf("route annotations lost: %+v", hops)
	}
	if hops[0].Sent != 0 || hops[0].Recv != 0 || hops[0].LastRTT != 0 {
		t.Errorf("hop counters not cleared: %+v", hops[0])
	}
}
