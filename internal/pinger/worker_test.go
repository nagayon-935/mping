package pinger

// Behavior tests for runTargetWorker (via the runWorker test helper): stats
// transitions (Sent/Recv/Loss/LastRTT/LastTTL/LastError), the CSV log
// format/status strings/seq numbering, Count's send-then-drain semantics,
// prompt termination on Stop()/Close(), and silent discarding of a reply
// that doesn't match any outstanding probe. These were originally written as
// characterization tests ahead of the async probe loop refactor and must keep
// passing unmodified across any further rewrite of the loop.

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
)

// workerRig wires one target to a Pinger with fake sockets so runWorker can
// be driven deterministically.
type workerRig struct {
	t      *testing.T
	target *stats.TargetStats
	p      *Pinger
	conn   *fakePacketConn
	id     int
	ch     chan reply

	// scripted maps "the n-th probe written" to the replies delivered the
	// moment it hits the wire. Only the worker goroutine touches writes/scripted.
	scripted map[int][]reply
	writes   int
}

func newWorkerRig(t *testing.T, count int) *workerRig {
	t.Helper()
	r := &workerRig{t: t, target: stats.NewTargetStats("example.com"), conn: &fakePacketConn{}, scripted: map[int][]reply{}}
	r.p = NewPingerWithOptions([]*stats.TargetStats{r.target}, Options{ResolveIPAddr: resolveTo("1.1.1.1")})
	r.p.connV4 = r.conn
	r.p.Count = count
	r.id = r.p.baseID & 0xffff
	r.ch = make(chan reply, 16)
	r.p.targetChans[r.id] = r.ch
	r.conn.onWrite = func([]byte, net.Addr) error {
		r.writes++
		for _, rep := range r.scripted[r.writes] {
			r.ch <- rep
		}
		return nil
	}
	return r
}

// replyOnWrite delivers replies as soon as the n-th probe is written. The
// worker is a single goroutine that records a probe as outstanding before it
// next services its reply channel, so a reply queued from inside the write
// can never race the bookkeeping the way a sleeping goroutine could.
func (r *workerRig) replyOnWrite(n int, replies ...reply) {
	r.scripted[n] = append(r.scripted[n], replies...)
}

func (r *workerRig) run(interval, timeout time.Duration) {
	r.p.runWorker(r.target, r.id, interval, timeout)
}

// runAsync starts the worker in the background; done closes when it returns.
func (r *workerRig) runAsync(interval, timeout time.Duration) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		r.run(interval, timeout)
		close(done)
	}()
	return done
}

// stopAndJoin closes the pinger and waits for the worker to return.
func (r *workerRig) stopAndJoin(done <-chan struct{}) {
	r.t.Helper()
	r.p.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		r.t.Fatal("runWorker did not stop after Close()")
	}
}

// TestRunWorker_SingleProbeOutcomes pins, for a one-probe run, the stats
// transitions for each way a probe can end.
func TestRunWorker_SingleProbeOutcomes(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(r *workerRig)
		timeout  time.Duration
		wantSent int
		wantRecv int
		wantLoss int
		wantErr  string // TargetView.LastError
	}{
		{
			name:     "reply",
			setup:    func(r *workerRig) { r.replyOnWrite(1, reply{TTL: 55, Seq: 1}) },
			timeout:  200 * time.Millisecond,
			wantSent: 1, wantRecv: 1,
		},
		{
			name:     "reply from the target's address",
			setup:    func(r *workerRig) { r.replyOnWrite(1, reply{TTL: 55, Seq: 1, Src: netip.MustParseAddr("1.1.1.1")}) },
			timeout:  200 * time.Millisecond,
			wantSent: 1, wantRecv: 1,
		},
		{
			// Raw ICMP sockets see every echo reply on the host: another
			// mping using the same ID and Seq must not answer this probe.
			name:     "reply from another address is not this probe's",
			setup:    func(r *workerRig) { r.replyOnWrite(1, reply{TTL: 55, Seq: 1, Src: netip.MustParseAddr("9.9.9.9")}) },
			timeout:  20 * time.Millisecond,
			wantSent: 1, wantLoss: 1,
			wantErr: "Timeout",
		},
		{
			name:     "timeout",
			setup:    func(*workerRig) {},
			timeout:  20 * time.Millisecond,
			wantSent: 1, wantLoss: 1,
			wantErr: "Timeout",
		},
		{
			name:     "ICMP error reply",
			setup:    func(r *workerRig) { r.replyOnWrite(1, reply{Seq: 1, Err: "Time Exceeded"}) },
			timeout:  200 * time.Millisecond,
			wantSent: 1, wantLoss: 1,
			wantErr: "Time Exceeded",
		},
		{
			// IncSent only fires after a successful WriteTo, so a failed
			// write is a loss but not a sent probe.
			name:     "send error",
			setup:    func(r *workerRig) { r.conn.writeErr = errors.New("send failed") },
			timeout:  200 * time.Millisecond,
			wantLoss: 1,
			wantErr:  "send failed",
		},
		{
			name:     "no socket for the address family",
			setup:    func(r *workerRig) { r.p.connV4 = nil },
			timeout:  200 * time.Millisecond,
			wantLoss: 1,
			wantErr:  "No IPv4 Conn",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newWorkerRig(t, 1)
			tt.setup(r)

			done := r.runAsync(5*time.Millisecond, tt.timeout)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("runWorker did not finish a Count=1 run on its own")
			}

			v := r.target.GetView()
			if v.Sent != tt.wantSent || v.Recv != tt.wantRecv || v.Loss != tt.wantLoss || v.LastError != tt.wantErr {
				t.Fatalf("Sent=%d Recv=%d Loss=%d LastError=%q, want %d %d %d %q",
					v.Sent, v.Recv, v.Loss, v.LastError, tt.wantSent, tt.wantRecv, tt.wantLoss, tt.wantErr)
			}
			if tt.wantRecv == 1 {
				if v.LastTTL != 55 || v.LastRTT <= 0 {
					t.Fatalf("LastTTL=%d LastRTT=%v, want 55 and a positive RTT", v.LastTTL, v.LastRTT)
				}
			}
		})
	}
}

// TestRunWorker_MismatchedReplyDiscarded pins the rule that a reply whose Seq
// doesn't match any outstanding probe is silently discarded: it must not be
// counted as Recv, Loss, duplicate or late arrival, and the
// eventual correctly-matching reply must still be recorded normally. (Only
// seqs the worker actually resolved earlier are classified as DUP/LateReply;
// see dup_late_reply_test.go.)
func TestRunWorker_MismatchedReplyDiscarded(t *testing.T) {
	r := newWorkerRig(t, 1)
	r.replyOnWrite(1,
		reply{TTL: 1, Seq: 99}, // never sent, never resolved: must be discarded
		reply{TTL: 64, Seq: 1}, // the real match
	)

	r.run(10*time.Millisecond, 200*time.Millisecond)

	v := r.target.GetView()
	if v.Recv != 1 || v.Loss != 0 || v.Duplicates != 0 || v.LateReplies != 0 {
		t.Fatalf("Recv=%d Loss=%d Duplicates=%d LateReplies=%d, want 1 0 0 0 (mismatched reply must not be counted)",
			v.Recv, v.Loss, v.Duplicates, v.LateReplies)
	}
	if v.LastTTL != 64 {
		t.Fatalf("LastTTL = %d, want 64 (from the matching reply, not the discarded one)", v.LastTTL)
	}
}

// TestRunWorker_CountSendsThenDrains pins the seq numbering (1, 2, 3, ...)
// across a multi-probe Count run, all replies succeeding: each reply carries
// the seq it answers, so a numbering slip would leave probes unmatched.
func TestRunWorker_CountSendsThenDrains(t *testing.T) {
	r := newWorkerRig(t, 3)
	for n := 1; n <= 3; n++ {
		r.replyOnWrite(n, reply{TTL: 64, Seq: n})
	}

	r.run(10*time.Millisecond, 200*time.Millisecond)

	if v := r.target.GetView(); v.Sent != 3 || v.Recv != 3 {
		t.Fatalf("Sent=%d Recv=%d, want 3 and 3", v.Sent, v.Recv)
	}
}

// TestRunWorker_ZeroResolveIntervalStillRuns covers the ResolveInterval <= 0
// branch, which falls back to a 60s re-resolve period instead of panicking in
// time.NewTicker.
func TestRunWorker_ZeroResolveIntervalStillRuns(t *testing.T) {
	r := newWorkerRig(t, 1)
	r.p.ResolveInterval = 0
	r.replyOnWrite(1, reply{TTL: 64, Seq: 1})

	r.run(10*time.Millisecond, 200*time.Millisecond)

	if v := r.target.GetView(); v.Recv != 1 {
		t.Fatalf("Recv = %d, want 1", v.Recv)
	}
}

// TestRunWorker_ReResolvesOnDNSTicker checks the worker re-resolves its
// target every ResolveInterval while it keeps probing.
func TestRunWorker_ReResolvesOnDNSTicker(t *testing.T) {
	var calls atomic.Int32
	r := newWorkerRig(t, 2)
	r.p.resolveWithContext = nil
	r.p.resolveIPAddr = func(string, string) (*net.IPAddr, error) {
		calls.Add(1)
		return &net.IPAddr{IP: net.IPv4(1, 1, 1, 1)}, nil
	}
	r.p.ResolveInterval = 5 * time.Millisecond // far shorter than the send interval
	r.replyOnWrite(1, reply{TTL: 64, Seq: 1})
	r.replyOnWrite(2, reply{TTL: 64, Seq: 2})

	r.run(50*time.Millisecond, 200*time.Millisecond)

	if v := r.target.GetView(); v.Recv != 2 {
		t.Fatalf("Recv = %d, want 2", v.Recv)
	}
	if got := calls.Load(); got < 2 {
		t.Fatalf("resolver called %d times, want the initial lookup plus at least one ticker re-resolve", got)
	}
}

// TestRunWorker_FailedReResolveIsNotLoss checks that a target answering at its
// known address loses nothing when re-resolution fails, and that a run of
// failed lookups and its end are each reported once.
func TestRunWorker_FailedReResolveIsNotLoss(t *testing.T) {
	failures := map[string]func() (*net.IPAddr, error){
		"resolver error": func() (*net.IPAddr, error) { return nil, errors.New("dns failure") },
		"no address":     func() (*net.IPAddr, error) { return nil, nil },
	}
	for name, fail := range failures {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			r := newWorkerRig(t, 2)
			r.p.resolveWithContext = nil
			r.p.resolveIPAddr = func(string, string) (*net.IPAddr, error) {
				if n := calls.Add(1); n >= 2 && n <= 4 {
					return fail()
				}
				return &net.IPAddr{IP: net.IPv4(1, 1, 1, 1)}, nil
			}
			r.p.ResolveInterval = 5 * time.Millisecond // far shorter than the send interval
			r.replyOnWrite(1, reply{TTL: 64, Seq: 1})
			r.replyOnWrite(2, reply{TTL: 64, Seq: 2})

			r.run(200*time.Millisecond, 200*time.Millisecond)

			v := r.target.GetView()
			if v.Sent != 2 || v.Recv != 2 || v.Loss != 0 || v.LastError != "" {
				t.Fatalf("Sent=%d Recv=%d Loss=%d LastError=%q, want 2 2 0 and none", v.Sent, v.Recv, v.Loss, v.LastError)
			}
			var got []string
			events, _ := r.target.Events()
			for _, e := range events {
				if e.Kind == "dns" && strings.HasPrefix(e.Message, "Lookup") {
					got = append(got, e.Message)
				}
			}
			want := []string{"Lookup failed; still probing 1.1.1.1", "Lookup succeeded again"}
			if !slices.Equal(got, want) {
				t.Fatalf("dns events = %q, want %q", got, want)
			}
		})
	}
}

// TestRunWorker_RetriesResolutionUntilTargetResolves covers a target whose
// initial DNS lookup fails: the worker retries on each send tick and only
// starts probing once resolution succeeds.
func TestRunWorker_RetriesResolutionUntilTargetResolves(t *testing.T) {
	var calls atomic.Int32
	r := newWorkerRig(t, 1)
	r.p.resolveWithContext = nil
	r.p.resolveIPAddr = func(string, string) (*net.IPAddr, error) {
		if calls.Add(1) <= 2 { // the worker's initial lookup and its first retry fail
			return nil, errors.New("dns failure")
		}
		return &net.IPAddr{IP: net.IPv4(1, 1, 1, 1)}, nil
	}
	r.replyOnWrite(1, reply{TTL: 64, Seq: 1})

	r.run(5*time.Millisecond, 200*time.Millisecond)

	v := r.target.GetView()
	if v.Sent != 1 || v.Recv != 1 {
		t.Fatalf("Sent=%d Recv=%d, want 1 and 1 once resolution succeeds", v.Sent, v.Recv)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("resolver called %d times, want 3 (two failures, then success)", got)
	}
}

// TestRunWorker_SeqWraparound proves the ICMP echo seq wraparound fix: once
// the logical seq counter crosses 65535, the wire-level reply comes back
// with Seq wrapped into [0, 65535] (golang.org/x/net/icmp.ParseMessage never
// returns a value outside that range), and it must still be matched as a
// success — not dropped as a mismatch that degrades into a permanent
// timeout/loss for every subsequent probe.
func TestRunWorker_SeqWraparound(t *testing.T) {
	r := newWorkerRig(t, 0) // unlimited; the test stops the worker explicitly
	r.p.initialSeq = 65535  // seq++ makes the first logical seq 65536
	// Simulates the real wire reply to logical seq 65536: the receiver
	// parses Seq as a wrapped uint16, i.e. 0.
	r.replyOnWrite(1, reply{TTL: 64, Seq: 0})

	done := r.runAsync(time.Hour, 200*time.Millisecond)
	awaitTarget(t, r.target, func(v stats.TargetView) bool { return v.Recv == 1 })
	r.stopAndJoin(done)

	v := r.target.GetView()
	if v.Recv != 1 || v.Loss != 0 || v.LastTTL != 64 {
		t.Fatalf("Recv=%d Loss=%d LastTTL=%d, want 1 0 64 (wrapped-seq reply should match as success, not be lost to a permanent mismatch)",
			v.Recv, v.Loss, v.LastTTL)
	}
}

// TestRunWorker_StopEndsUnlimitedRunWithoutLeaks pins that Stop()/Close()
// terminates an unlimited (Count=0) worker promptly, with no leaked
// goroutines (ticker/timer goroutines included).
func TestRunWorker_StopEndsUnlimitedRunWithoutLeaks(t *testing.T) {
	r := newWorkerRig(t, 0)
	before := runtime.NumGoroutine()

	done := r.runAsync(5*time.Millisecond, 200*time.Millisecond)
	awaitTarget(t, r.target, func(v stats.TargetView) bool { return v.Sent >= 2 })
	r.stopAndJoin(done)

	deadline := time.Now().Add(2 * time.Second)
	after := runtime.NumGoroutine()
	for after > before && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		after = runtime.NumGoroutine()
	}
	if after > before {
		t.Errorf("goroutine leak after runWorker stopped: before=%d after=%d", before, after)
	}
}

// A reply is checked against the address its probe was sent to, not the
// worker's current one: after DNS moves the target from A to B, A's answer
// to a probe still in flight is a genuine reply, not another host's.
func TestSettleReply_MatchesTheAddressTheProbeWasSentTo(t *testing.T) {
	p := NewPingerWithOptions(nil, Options{})
	ts := stats.NewTargetStats("example.com")
	probe := ts.NewProbe()
	probe.IncSent()
	unacked := map[int]pendingProbe{1: {start: time.Now(), stats: probe, dst: netip.MustParseAddr("192.0.2.1")}}
	hist := newRecentSeqHistory()

	other := reply{Seq: 1, Src: netip.MustParseAddr("198.51.100.9")}
	if p.settleReply(other, unacked, hist) {
		t.Fatal("a reply from an address the probe was not sent to settled it")
	}
	sentTo := reply{Seq: 1, Src: netip.MustParseAddr("192.0.2.1")}
	if !p.settleReply(sentTo, unacked, hist) {
		t.Fatal("the reply from the probed address did not settle the probe")
	}
	if v := ts.GetViewWindow(0); v.Recv != 1 {
		t.Fatalf("Recv = %d, want 1", v.Recv)
	}
}

// Multicast and broadcast probes are answered from unicast addresses, so
// they are not held to the send-time address.
func TestSettleReply_AcceptsUnicastAnswersToMulticastAndBroadcast(t *testing.T) {
	for _, tc := range []struct{ dst, src string }{
		{"224.0.0.1", "192.0.2.7"},
		{"192.0.2.255", "192.0.2.7"},
		{"ff02::1", "2001:db8::7"},
	} {
		dst := tc.dst
		p := NewPingerWithOptions(nil, Options{})
		probe := stats.NewTargetStats(dst).NewProbe()
		probe.IncSent()
		unacked := map[int]pendingProbe{1: {start: time.Now(), stats: probe, dst: netip.MustParseAddr(dst)}}
		if !p.settleReply(reply{Seq: 1, Src: netip.MustParseAddr(tc.src)}, unacked, newRecentSeqHistory()) {
			t.Errorf("%s: a unicast answer was rejected", dst)
		}
	}
}

// A slow DNS re-resolution must not stall the worker: replies are still
// settled and probes still sent while the lookup is outstanding.
func TestRunWorker_KeepsProbingWhileReResolving(t *testing.T) {
	r := newWorkerRig(t, 3)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var calls atomic.Int32
	r.p.resolveWithContext = func(ctx context.Context, _, _ string) (*net.IPAddr, error) {
		if calls.Add(1) > 1 { // every re-resolution hangs
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &net.IPAddr{IP: net.IPv4(1, 1, 1, 1)}, nil
	}
	r.p.ResolveInterval = 5 * time.Millisecond
	for n := 1; n <= 3; n++ {
		r.replyOnWrite(n, reply{TTL: 64, Seq: n})
	}

	done := r.runAsync(30*time.Millisecond, 100*time.Millisecond)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		r.stopAndJoin(done)
		t.Fatalf("worker stalled behind a hanging DNS re-resolution: %+v", r.target.GetView())
	}
	if v := r.target.GetView(); v.Sent != 3 || v.Recv != 3 {
		t.Fatalf("Sent=%d Recv=%d, want 3 and 3", v.Sent, v.Recv)
	}
}

// A reply whose family differs from the probe's destination can never be an
// answer to it, even when the destination is multicast.
func TestSettleReply_RejectsAnswerFromAnotherFamily(t *testing.T) {
	p := NewPingerWithOptions(nil, Options{})
	probe := stats.NewTargetStats("ff02::1").NewProbe()
	probe.IncSent()
	unacked := map[int]pendingProbe{1: {start: time.Now(), stats: probe, dst: netip.MustParseAddr("ff02::1")}}

	if p.settleReply(reply{Seq: 1, Src: netip.MustParseAddr("192.0.2.7")}, unacked, newRecentSeqHistory()) {
		t.Fatal("an IPv4 reply settled an IPv6 multicast probe")
	}
}

// The duplicate and late-reply paths hold a reply to the same sent-to
// address as the live path: another host's echo that shares ID and Seq must
// not be counted as a duplicate or a late reply.
func TestSettleReply_HistoryPathChecksTheSource(t *testing.T) {
	sentTo := netip.MustParseAddr("192.0.2.1")
	stranger := netip.MustParseAddr("198.51.100.9")
	tests := []struct {
		name    string
		resolve func(p *Pinger, unacked map[int]pendingProbe, hist *recentSeqHistory)
		count   func(v stats.TargetView) int
	}{
		{"duplicate", func(p *Pinger, unacked map[int]pendingProbe, hist *recentSeqHistory) {
			p.settleReply(reply{Seq: 1, Src: sentTo}, unacked, hist)
		}, func(v stats.TargetView) int { return v.Duplicates }},
		{"late", func(p *Pinger, unacked map[int]pendingProbe, hist *recentSeqHistory) {
			p.sweepTimeouts(unacked, hist, 0)
		}, func(v stats.TargetView) int { return v.LateReplies }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewPingerWithOptions(nil, Options{})
			ts := stats.NewTargetStats("example.com")
			probe := ts.NewProbe()
			probe.IncSent()
			unacked := map[int]pendingProbe{1: {start: time.Now(), stats: probe, dst: sentTo}}
			hist := newRecentSeqHistory()
			tt.resolve(p, unacked, hist)

			p.settleReply(reply{Seq: 1, Src: stranger}, unacked, hist)
			if got := tt.count(ts.GetViewWindow(0)); got != 0 {
				t.Fatalf("a reply from another host counted %d time(s), want 0", got)
			}
			p.settleReply(reply{Seq: 1, Src: sentTo}, unacked, hist)
			if got := tt.count(ts.GetViewWindow(0)); got != 1 {
				t.Fatalf("a reply from the probed address counted %d time(s), want 1", got)
			}
		})
	}
}

// While the first lookup keeps failing, the send timer and the DNS ticker
// must share one in-flight lookup: two concurrent lookups for a target can
// publish IPs and record DNS failures out of order.
func TestRunWorker_UnresolvedTargetRunsOneLookupAtATime(t *testing.T) {
	r := newWorkerRig(t, 0)
	release := make(chan struct{})
	var once sync.Once
	releaseOnce := func() { once.Do(func() { close(release) }) }
	t.Cleanup(releaseOnce)
	var calls, inFlight, maxInFlight atomic.Int32
	r.p.resolveWithContext = func(ctx context.Context, _, _ string) (*net.IPAddr, error) {
		n := calls.Add(1)
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		if n <= 2 {
			return nil, errors.New("no such host") // initial lookup and first send-timer retry fail fast
		}
		select { // later lookups are slow: the next timer ticks overlap them
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &net.IPAddr{IP: net.IPv4(1, 1, 1, 1)}, nil
	}
	r.p.ResolveInterval = 5 * time.Millisecond

	done := r.runAsync(40*time.Millisecond, 100*time.Millisecond)
	eventually(t, 2*time.Second, "slow lookup started", func() bool { return calls.Load() >= 3 })
	time.Sleep(120 * time.Millisecond) // several send and DNS ticks while the lookup hangs
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("max concurrent lookups = %d, want 1", got)
	}
	if v := r.target.GetView(); v.Sent != 0 {
		t.Fatalf("Sent = %d while the target is unresolved, want 0", v.Sent)
	}

	releaseOnce()
	awaitTarget(t, r.target, func(v stats.TargetView) bool { return v.Sent >= 1 })
	r.stopAndJoin(done)
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("max concurrent lookups after recovery = %d, want 1", got)
	}
}

// Stop must end a worker whose lookup is hanging.
func TestRunWorker_StopEndsWhileUnresolvedLookupHangs(t *testing.T) {
	r := newWorkerRig(t, 0)
	var calls atomic.Int32
	r.p.resolveWithContext = func(ctx context.Context, _, _ string) (*net.IPAddr, error) {
		calls.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	done := r.runAsync(time.Millisecond, 100*time.Millisecond)
	eventually(t, 2*time.Second, "lookup started", func() bool { return calls.Load() >= 1 })
	r.stopAndJoin(done)
}
