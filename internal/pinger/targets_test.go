package pinger

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

func liveTestPinger(t *testing.T) *Pinger {
	t.Helper()
	p := NewPingerWithOptions(nil, Options{IDs: &IDAllocator{}, ResolveIPAddrContext: func(context.Context, string, string) (*net.IPAddr, error) {
		return &net.IPAddr{IP: net.ParseIP("127.0.0.1")}, nil
	}})
	p.connV4 = &fakePacketConn{}
	p.interval = 20 * time.Millisecond
	p.probeTimeout = time.Second
	t.Cleanup(func() { p.Stop(); p.Wait(); p.Close() })
	return p
}

func awaitTarget(t *testing.T, target *stats.TargetStats, ready func(stats.TargetView) bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ready(target.GetView()) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("target condition not met: %+v", target.GetView())
}

func echoReply(id, seq int) *icmp.Message {
	return &icmp.Message{Type: ipv4.ICMPTypeEchoReply, Body: &icmp.Echo{ID: id, Seq: seq}}
}

func TestLiveTargetRemovalRejectsOldRepliesAndPreservesSurvivor(t *testing.T) {
	p := liveTestPinger(t)
	p.interval = time.Hour // One outstanding probe per target, including zero-byte payload.
	p.Size = 0
	a, b := stats.NewTargetStats("same"), stats.NewTargetStats("other")
	for _, target := range []*stats.TargetStats{a, b} {
		if err := p.AddTarget(target); err != nil {
			t.Fatal(err)
		}
		awaitTarget(t, target, func(v stats.TargetView) bool { return v.Sent == 1 })
	}
	p.mapMu.RLock()
	old := p.workerStates[a].id
	survivor := p.workerStates[b]
	p.mapMu.RUnlock()
	p.handleEchoReply(echoReply(survivor.id, 1), 64, nil)
	awaitTarget(t, b, func(v stats.TargetView) bool { return v.Recv == 1 })
	p.RemoveTarget(a)
	if v := a.GetView(); v.Cancelled != 1 || v.Loss != 0 {
		t.Fatalf("deletion counted as loss: %+v", v)
	}
	readded := stats.NewTargetStats("same")
	if err := p.AddTarget(readded); err != nil {
		t.Fatal(err)
	}
	awaitTarget(t, readded, func(v stats.TargetView) bool { return v.Sent == 1 })
	p.mapMu.RLock()
	newID := p.workerStates[readded].id
	still := p.workerStates[b]
	p.mapMu.RUnlock()
	if newID == old || still != survivor {
		t.Fatal("worker or wire identity reused")
	}
	p.handleEchoReply(echoReply(old, 1), 64, nil)
	p.handleEchoReply(echoReply(newID, 1), 64, nil)
	awaitTarget(t, readded, func(v stats.TargetView) bool { return v.Recv == 1 })
	p.RemoveTarget(readded)
	if v := readded.GetView(); v.Recv != 1 || v.Duplicates != 0 {
		t.Fatalf("old reply leaked: %+v", v)
	}
	if v := b.GetView(); v.Sent != 1 || v.Recv != 1 || v.Cancelled != 0 {
		t.Fatalf("survivor changed: %+v", v)
	}
}

func TestLiveTargetCountBudgetAndCompletionCanRepeat(t *testing.T) {
	p := liveTestPinger(t)
	p.Count = 2
	p.probeTimeout = 5 * time.Millisecond
	a := stats.NewTargetStats("a")
	if err := p.AddTarget(a); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.WorkerEvents():
	case <-time.After(time.Second):
		t.Fatal("initial completion missing")
	}
	b := stats.NewTargetStats("b")
	if err := p.AddTarget(b); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.WorkerEvents():
	case <-time.After(time.Second):
		t.Fatal("completion after addition missing")
	}
	if a.GetView().Sent != 2 || b.GetView().Sent != 2 || !p.WorkersFinished() {
		t.Fatal("count budget reset or completion wrong")
	}
}

func TestRemoveTargetCancelsDNSWithoutRecordingFailure(t *testing.T) {
	p := liveTestPinger(t)
	entered := make(chan struct{})
	p.resolveWithContext = func(ctx context.Context, _, _ string) (*net.IPAddr, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	a := stats.NewTargetStats("slow")
	if err := p.AddTarget(a); err != nil {
		t.Fatal(err)
	}
	<-entered
	done := make(chan struct{})
	go func() { p.RemoveTarget(a); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("target DNS was not cancelled")
	}
	if a.GetView().Loss != 0 {
		t.Fatal("cancelled DNS counted as failure")
	}
}

func TestSessionIDsStayDistinctAcrossRestartsAndRouteProbes(t *testing.T) {
	ids := &IDAllocator{}
	first, _ := ids.echoID()
	second, _ := ids.echoID()
	trace := ids.traceID()
	if first == second || trace < 32768 || first >= 32768 {
		t.Fatal("ID namespaces overlap")
	}
	ids.releaseTrace(trace)
	ids.echo = 32768
	if _, err := ids.echoID(); err == nil {
		t.Fatal("exhausted IDs reused")
	}
}

func TestAddTarget_UsesTargetResolveAddress(t *testing.T) {
	p := liveTestPinger(t)
	resolved := make(chan string, 1)
	p.resolveWithContext = func(_ context.Context, _, address string) (*net.IPAddr, error) {
		select {
		case resolved <- address:
		default:
		}
		return &net.IPAddr{IP: net.ParseIP("192.0.2.1")}, nil
	}
	target := stats.NewTargetStats("core-sw01")
	target.SetResolveAddress("192.0.2.1")
	if err := p.AddTarget(target); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-resolved:
		if got != "192.0.2.1" {
			t.Fatalf("resolved %q, want 192.0.2.1", got)
		}
	case <-time.After(time.Second):
		t.Fatal("resolver was not called")
	}
}

func TestAddTarget_Rejections(t *testing.T) {
	t.Run("duplicate target", func(t *testing.T) {
		p := liveTestPinger(t)
		a := stats.NewTargetStats("a")
		if err := p.AddTarget(a); err != nil {
			t.Fatal(err)
		}
		if err := p.AddTarget(a); err == nil {
			t.Fatal("expected an error for an already registered target")
		}
	})

	t.Run("stopped pinger", func(t *testing.T) {
		p := liveTestPinger(t)
		p.Stop()
		if err := p.AddTarget(stats.NewTargetStats("a")); err == nil {
			t.Fatal("expected an error once the pinger is stopped")
		}
	})

	t.Run("echo IDs exhausted", func(t *testing.T) {
		p := liveTestPinger(t)
		p.ids = &IDAllocator{echo: 32768}
		if err := p.AddTarget(stats.NewTargetStats("a")); err == nil {
			t.Fatal("expected an ID exhaustion error")
		}
	})

	t.Run("legacy ID space exhausted", func(t *testing.T) {
		p := liveTestPinger(t)
		p.ids = nil
		p.nextWorkerID = 65536
		if err := p.AddTarget(stats.NewTargetStats("a")); err == nil {
			t.Fatal("expected an ID exhaustion error")
		}
	})
}

func TestPingerDone_ClosesOnStop(t *testing.T) {
	p := NewPinger(nil)
	select {
	case <-p.Done():
		t.Fatal("Done closed before Stop")
	default:
	}
	p.Stop()
	select {
	case <-p.Done():
	case <-time.After(time.Second):
		t.Fatal("Done not closed after Stop")
	}
}

// Raw ICMP sockets see the replies to every process on the host, so two
// mping processes must not walk through the same IDs. Process IDs do not
// separate them: processes started together have adjacent ones, and each
// container starts at 1.
func TestIDsStartFromARandomOffset(t *testing.T) {
	offsets := []int{100, idPartitionSize - 1}
	restore := randomIDOffset
	t.Cleanup(func() { randomIDOffset = restore })
	randomIDOffset = func() int {
		next := offsets[0]
		offsets = offsets[1:]
		return next
	}

	for _, want := range []struct{ first, second int }{
		{100, 101},
		{idPartitionSize - 1, 0}, // wraps within its partition
	} {
		ids := &IDAllocator{}
		for _, offset := range []int{want.first, want.second} {
			echo, err := ids.echoID()
			if err != nil {
				t.Fatal(err)
			}
			if trace := ids.traceID(); echo != offset || trace != idPartitionSize+offset {
				t.Errorf("IDs = %d (echo), %d (trace), want %d, %d", echo, trace, offset, idPartitionSize+offset)
			}
		}
	}
}
