package pinger

import (
	"cmp"
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
	"golang.org/x/net/icmp"
)

const (
	protoICMP              = 1  // IPv4 ICMP protocol number.
	protoICMPv6            = 58 // IPv6 ICMP next-header number.
	defaultResolveInterval = 60 * time.Second

	receiverBufferSize  = 65535                  // max IPv4 packet size; large enough for any ICMP message
	probeBufferSize     = 1500                   // typical Ethernet MTU; sufficient for PMTU probe responses
	replyChanBuffer     = 100                    // allow burst of replies without blocking the receiver
	traceChanBuffer     = 4                      // per-probe buffer: one HopProbe awaits a single matching reply
	receiverReadTimeout = 1 * time.Second        // poll interval for checking done channel in receiver loop
	receiverRetryMin    = 10 * time.Millisecond  // first wait after a receive error
	receiverRetryMax    = 1 * time.Second        // longest wait between retries
	pmtuProbeTimeout    = 300 * time.Millisecond // generous enough for WAN RTTs, short enough for interactive use
	payloadSignature    = "MPING"                // identifies our probes in packet captures
	traceSignature      = "TRC-"                 // 4-byte prefix distinguishing route probes from ping probes

	// seqMask masks a logical (unbounded) seq counter down to the 16-bit
	// range the ICMP echo Seq field occupies on the wire: icmp.Echo.Marshal
	// truncates via uint16(p.Seq), and icmp.ParseMessage never returns a Seq
	// outside [0, 65535]. runTargetWorker's seq counter is a plain int that grows
	// forever, so it must be masked both when building the outgoing Echo
	// and when matching an incoming reply — otherwise, once the counter
	// exceeds 65535, replies (correctly wrapped by the peer) never compare
	// equal to it again and every subsequent probe times out permanently.
	seqMask = 0xffff

	asnJitterMax = 2 * time.Second // spreads concurrent targets' ASN lookups to avoid bursting Cymru's public server
	ptrJitterMax = 2 * time.Second // spreads concurrent targets' PTR lookups to avoid bursting the configured resolver

	// timestampSize is the width, in bytes, of the send timestamp embedded
	// in a probe's payload: an 8-byte big-endian count of nanoseconds
	// elapsed since procStart.
	timestampSize = 8

	// timestampOffset is where the embedded send timestamp begins within a
	// probe payload. It sits immediately after payloadSignature, which must
	// stay first since packet captures rely on it at a fixed offset to
	// identify our probes.
	timestampOffset = len(payloadSignature)

	// minTimestampPayloadSize is the smallest -s payload size with room for
	// both payloadSignature and the embedded timestamp (5 + 8 = 13 bytes).
	// Below it, embedSendTimestamp/extractSendTimestamp are no-ops and
	// runTargetWorker falls back to its own start-time bookkeeping in `unacked`.
	minTimestampPayloadSize = timestampOffset + timestampSize
)

// errPingerStopped is returned by the bounded lookup helpers when Stop()
// closed p.done while a call was in flight. Callers use it to distinguish
// "we are shutting down" from a genuine DNS failure, so shutdown doesn't
// record a spurious loss against the target.
var errPingerStopped = errors.New("pinger stopped")

// reply represents a single received ICMP echo reply or error from the receiver loop.
type reply struct {
	// RTT is computed in the receiver goroutine from the timestamp
	// embedSendTimestamp wrote into the probe's own payload (see
	// handleEchoReply/extractSendTimestamp), avoiding the scheduling delay
	// of also crossing into runTargetWorker's goroutine to compute it there. It
	// is left at its zero value whenever that timestamp couldn't be
	// trusted — payload too small for -s, signature mismatch, or a
	// suspicious result caught by isPlausibleRTT — in which case runTargetWorker
	// falls back to its own start-time bookkeeping in `unacked`.
	RTT time.Duration
	TTL int
	Seq int
	Err string
	// Src is the host that was probed: an echo reply's sender, or the
	// destination an ICMP error quotes (the error itself comes from a
	// router). Another process's probe with the same ID and Seq is told
	// apart by it. Zero when unknown.
	Src netip.Addr
}

type traceMsg struct {
	parsed *icmp.Message
	src    net.Addr
}

// Pinger sends concurrent ICMP probes and dispatches replies to target workers.
// Create it with NewPingerWithOptions, then Start once; Stop and Wait before Close.
type Pinger struct {
	Targets []*stats.TargetStats

	Source   string // Explicit source IP address to bind to
	SourceV4 string // Interface IPv4 source when Source is empty
	SourceV6 string // Interface IPv6 source when Source is empty

	// Interface is the network interface name requested via -I. When set,
	// Start() and OpenHopSocketContext() additionally bind each socket to this
	// physical interface (SO_BINDTODEVICE on Linux, IP_BOUND_IF/
	// IPV6_BOUND_IF on Darwin — see bindif_linux.go/bindif_darwin.go),
	// on top of the source-IP bind Source already performs. This enforces
	// the egress interface even when the routing table would otherwise
	// choose a different one, or when the same address is assigned to more
	// than one interface. On platforms without native binding,
	// SourceV4/SourceV6 select the interface address for each family.
	Interface string

	Size  int // Payload size in bytes
	Count int // Stop after sending Count packets (0 = infinite)

	ResolveInterval time.Duration // Interval to re-resolve DNS
	AsnEnabled      bool          // Enable ASN lookups
	PtrEnabled      bool          // Enable PTR (reverse DNS) lookups

	connV4 packetConnV4
	connV6 packetConnV6
	// recvHealthV4 and recvHealthV6 report a receiver that cannot read.
	recvHealthV4, recvHealthV6 receiverHealth
	targetChans                map[int]chan reply
	mapMu                      sync.RWMutex
	baseID                     int
	ids                        *IDAllocator
	dynamicMu                  sync.Mutex // Serializes AddTarget and RemoveTarget.
	workerStates               map[*stats.TargetStats]*targetWorker
	workerEvents               chan struct{}
	activeWorkers              int
	nextWorkerID               int
	interval                   time.Duration

	// probeTimeout mirrors the timeout passed to Start, kept so
	// handleEchoReply's isPlausibleRTT sanity check has a timeout to
	// compare a payload-embedded RTT against. handleEchoReply runs in the
	// receiver goroutine, which has no per-worker context of its own, so
	// this single Pinger-wide value is the only timeout it can reference —
	// matching Start's existing single timeout parameter already shared by
	// every worker.
	probeTimeout time.Duration

	// initialSeq is the value runTargetWorker's logical seq counter starts from
	// (before the first seq++). Always 0 in production; worker tests override
	// it to exercise the 16-bit wraparound boundary without sending 65535 probes.
	initialSeq int

	asnCache           map[string]ASNInfo
	asnOrgCache        map[string]string
	asnMu              sync.RWMutex
	asnJitter          func() time.Duration // returns a random delay to stagger concurrent Cymru lookups; overridden to 0 in tests
	hasCustomTXTLookup bool

	ptrCache  map[string]string
	ptrMu     sync.RWMutex
	ptrJitter func() time.Duration // returns a random delay to stagger concurrent PTR lookups; overridden to 0 in tests

	traceChans   map[int]chan traceMsg // keyed by trace ID
	traceChansMu sync.RWMutex
	activeTraces atomic.Int32  // non-zero while at least one trace channel is registered
	traceCounter atomic.Uint32 // unique traceID per concurrent call

	ctx      context.Context // lifetime of all context-aware DNS operations
	cancel   context.CancelFunc
	done     chan struct{} // Signal to close receiver
	stopOnce sync.Once     // guards close(done); Stop may be called concurrently
	wg       sync.WaitGroup
	workers  sync.WaitGroup // probe completion excludes the long-lived receivers

	resolveIPAddr      resolveIPAddrFunc
	resolveWithContext func(context.Context, string, string) (*net.IPAddr, error)
	now                func() time.Time
	listenPacket       listenPacketFunc
	lookupTXT          func(string) ([]string, error)
	lookupAddr         func(string) ([]string, error)
	lookupTXTContext   func(context.Context, string) ([]string, error)
	lookupAddrContext  func(context.Context, string) ([]string, error)
}

type resolveIPAddrFunc func(network, address string) (*net.IPAddr, error)

// Options configures pinger dependencies and optional metadata lookups.
type Options struct {
	IDs *IDAllocator // Shared for the session, including explicit restarts.
	// Context-aware hooks must honor cancellation. Default DNS uses these
	// hooks synchronously on the owning worker/trace. Context-free hooks are
	// retained for compatibility: their bounded adapters may outlive Stop,
	// so injectors must ensure they return. Context-aware hooks take priority.
	ResolveIPAddr        resolveIPAddrFunc
	ResolveIPAddrContext func(context.Context, string, string) (*net.IPAddr, error)
	Resolver             *net.Resolver
	Now                  func() time.Time // Receiver clock only; sends and worker timers use time.Now.
	ListenPacket         listenPacketFunc
	LookupTXT            func(string) ([]string, error)
	LookupAddr           func(string) ([]string, error)
	LookupTXTContext     func(context.Context, string) ([]string, error)
	LookupAddrContext    func(context.Context, string) ([]string, error)
	AsnEnabled           bool
	PtrEnabled           bool

	// Construction-time probe settings. Zero values keep the Pinger defaults
	// (Size 56, ResolveInterval defaultResolveInterval; Bind and Count unset).
	Bind            BindConfig    // Source / SourceV4 / SourceV6 / Interface.
	Size            int           // ICMP payload size; 0 keeps the default of 56.
	Count           int           // Stop after Count packets; 0 = infinite.
	ResolveInterval time.Duration // Target re-resolution period; 0 keeps the default.
}

// NewPingerWithOptions creates a Pinger with the provided options.
func NewPingerWithOptions(targets []*stats.TargetStats, opts Options) *Pinger {
	resolve := opts.ResolveIPAddr
	resolveContext := opts.ResolveIPAddrContext

	now := opts.Now
	if now == nil {
		now = time.Now
	}
	listen := opts.ListenPacket
	if listen == nil {
		listen = privilegedListenPacket
	}
	resolver := opts.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	lookupContext := opts.LookupTXTContext
	if lookupContext == nil && opts.LookupTXT == nil {
		lookupContext = resolver.LookupTXT
	}
	lookupAddrContext := opts.LookupAddrContext
	if lookupAddrContext == nil && opts.LookupAddr == nil {
		lookupAddrContext = resolver.LookupAddr
	}

	ctx, cancel := context.WithCancel(context.Background())
	p := &Pinger{
		Targets:            targets,
		ids:                opts.IDs,
		workerStates:       make(map[*stats.TargetStats]*targetWorker),
		workerEvents:       make(chan struct{}, 1),
		targetChans:        make(map[int]chan reply),
		asnCache:           make(map[string]ASNInfo),
		asnOrgCache:        make(map[string]string),
		hasCustomTXTLookup: opts.LookupTXT != nil || opts.LookupTXTContext != nil,
		ptrCache:           make(map[string]string),
		baseID:             os.Getpid() & 0xffff,
		Source:             opts.Bind.Source,
		SourceV4:           opts.Bind.SourceV4,
		SourceV6:           opts.Bind.SourceV6,
		Interface:          opts.Bind.Interface,
		Size:               cmp.Or(opts.Size, 56), // Default payload size (like standard ping)
		Count:              opts.Count,
		ResolveInterval:    cmp.Or(opts.ResolveInterval, defaultResolveInterval),
		AsnEnabled:         opts.AsnEnabled,
		PtrEnabled:         opts.PtrEnabled,
		traceChans:         make(map[int]chan traceMsg),
		ctx:                ctx,
		cancel:             cancel,
		done:               make(chan struct{}),
		resolveIPAddr:      resolve,
		resolveWithContext: resolveContext,
		now:                now,
		listenPacket:       listen,
		lookupTXT:          opts.LookupTXT,
		lookupAddr:         opts.LookupAddr,
		lookupTXTContext:   lookupContext,
		lookupAddrContext:  lookupAddrContext,
		asnJitter:          func() time.Duration { return time.Duration(rand.Int64N(int64(asnJitterMax))) },
		ptrJitter:          func() time.Duration { return time.Duration(rand.Int64N(int64(ptrJitterMax))) },
	}
	if resolveContext == nil && resolve == nil {
		p.resolveWithContext = func(ctx context.Context, network, address string) (*net.IPAddr, error) {
			return ResolveUsableIPAddrContext(ctx, resolver, network, address, p.BindConfig())
		}
	}
	return p
}

// BindConfig returns the source address and interface configuration used for probes.
func (p *Pinger) BindConfig() BindConfig {
	return BindConfig{
		Source:    p.Source,
		Interface: p.Interface,
		SourceV4:  p.SourceV4,
		SourceV6:  p.SourceV6,
	}
}

// applyLastErrSource substitutes the bound source IP into raw-socket write
// errors, which the kernel reports against 0.0.0.0 regardless of the actual
// bind address. Only fires when Source was explicitly set (-S/-I); when the
// source is auto-detected, p.Source is empty here and ui.normalizeWriteIP
// performs the equivalent substitution at display time using the UI's own
// detected source IP — the two are not redundant with each other.
func (p *Pinger) applyLastErrSource(errMsg string) string {
	if p.Source != "" && strings.Contains(errMsg, "write ip 0.0.0.0->") {
		return strings.Replace(errMsg, "write ip 0.0.0.0->", "write ip "+p.Source+"->", 1)
	}
	return errMsg
}

// Stop cancels the pinger lifetime and signals workers/receivers. The owner
// calls Wait before releasing sockets through Close; Stop is idempotent.
func (p *Pinger) Stop() {
	if p.done == nil {
		return
	}
	p.stopOnce.Do(func() {
		close(p.done)
		if p.cancel != nil {
			p.cancel()
		}
	})
}

// Start opens ICMP sockets and launches target workers and receivers. Call once.
// interval paces probes; timeout bounds the wait for each reply.
func (p *Pinger) Start(interval, timeout time.Duration) error {
	p.probeTimeout = timeout
	p.interval = interval

	if err := p.openProbeSockets(); err != nil {
		return err
	}

	// Allocate the entire initial set before starting any workers.
	ids := make([]int, len(p.Targets))
	for i := range p.Targets {
		id, err := p.allocateWorkerID()
		if err != nil {
			return err
		}
		ids[i] = id
	}
	for i, t := range p.Targets {
		p.launchTarget(t, ids[i])
	}

	// Start Receivers
	if p.connV4 != nil {
		p.wg.Go(p.runReceiverV4)
	}
	if p.connV6 != nil {
		p.wg.Go(p.runReceiverV6)
	}

	return nil
}

func isIPv4(s string) bool {
	ip := net.ParseIP(s)
	return ip != nil && ip.To4() != nil
}

// Wait joins all workers, metadata lookups, and receivers. Call Stop first.
func (p *Pinger) Wait() {
	p.wg.Wait()
}

// WaitWorkers waits for all targets to finish their outstanding probes. Unlike
// Wait, it can return on Count completion while receivers serve route probes.
// Call only after Start has returned.
func (p *Pinger) WaitWorkers() {
	p.workers.Wait()
}

// Close stops the pinger and closes its sockets without waiting for goroutines.
// Call after Wait, or when Start was never called.
func (p *Pinger) Close() {
	p.Stop() // reuse the idempotent done-channel guard
	if p.connV4 != nil {
		_ = p.connV4.Close()
	}
	if p.connV6 != nil {
		_ = p.connV6.Close()
	}
}
