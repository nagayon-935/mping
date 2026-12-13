package pinger

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
)

func TestPinger_ASNLookupDirect(t *testing.T) {
	mockLookup := func(query string) ([]string, error) {
		if strings.Contains(query, "8.8.8.8") || query == "AS15169.asn.cymru.com" {
			if strings.Contains(query, "origin") {
				return []string{"15169 | 8.8.8.0/24 | US | arin | 1992-12-01"}, nil
			}
			return []string{"15169 | US | arin | 2000-03-30 | GOOGLE - Google LLC, US"}, nil
		}
		if strings.Contains(query, "1.1.1.1") {
			return []string{"NA | 1.1.1.0/24 | US | arin | 1992-12-01"}, nil
		}
		if strings.Contains(query, "origin6") {
			return []string{"15169 | 2001:4860:4860::/48 | US | arin | 2005-01-01"}, nil
		}
		return nil, fmt.Errorf("not found")
	}

	p := NewPingerWithOptions(nil, Options{
		AsnEnabled: true,
		LookupTXT:  mockLookup,
	})
	p.asnJitter = func() time.Duration { return 0 }

	// Test IPv4 lookup — backward-compat string method
	asn := p.getASN("8.8.8.8")
	if asn != "AS15169" {
		t.Errorf("expected AS15169, got %q", asn)
	}

	// Test cache
	asn = p.getASN("8.8.8.8")
	if asn != "AS15169" {
		t.Errorf("expected cached AS15169, got %q", asn)
	}

	// Test NA
	asn = p.getASN("1.1.1.1")
	if asn != "" {
		t.Errorf("expected empty string for NA, got %q", asn)
	}

	// Test empty/invalid
	if p.getASN("") != "" {
		t.Error("expected empty string for empty IP")
	}
	if p.getASN("invalid") != "" {
		t.Error("expected empty string for invalid IP")
	}

	// Test error from LookupTXT
	if p.getASN("0.0.0.0") != "" {
		t.Error("expected empty string on lookup error")
	}
}

func TestGetASNInfo_ExtractsCountryAndOrg(t *testing.T) {
	mockLookup := func(query string) ([]string, error) {
		switch {
		case strings.Contains(query, "origin"):
			return []string{"15169 | 8.8.8.0/24 | US | arin | 1992-12-01"}, nil
		case query == "AS15169.asn.cymru.com":
			return []string{"15169 | US | arin | 2000-03-30 | GOOGLE - Google LLC, US"}, nil
		}
		return nil, fmt.Errorf("not found")
	}
	p := NewPingerWithOptions(nil, Options{AsnEnabled: true, LookupTXT: mockLookup})
	p.asnJitter = func() time.Duration { return 0 }

	info := p.getASNInfo("8.8.8.8")
	if info.Number != "AS15169" {
		t.Errorf("Number: want AS15169, got %q", info.Number)
	}
	if info.Country != "US" {
		t.Errorf("Country: want US, got %q", info.Country)
	}
	if info.Org != "Google LLC" {
		t.Errorf("Org: want Google LLC, got %q", info.Org)
	}
}

// TestGetASNInfo_OrgLookupFails_StillReturnsCountry covers every way the
// second (org name) lookup can come back empty-handed: the ASN and country
// from the origin lookup are kept and Org is left empty.
func TestGetASNInfo_OrgLookupFails_StillReturnsCountry(t *testing.T) {
	tests := []struct {
		name string
		txts []string
		err  error
	}{
		{"lookup error", nil, fmt.Errorf("asn lookup fail")},
		{"empty answer", nil, nil},
		{"answer without fields", []string{"15169"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockLookup := func(query string) ([]string, error) {
				if strings.Contains(query, "origin") {
					return []string{"15169 | 8.8.8.0/24 | JP | arin | 1992-12-01"}, nil
				}
				return tt.txts, tt.err
			}
			p := NewPingerWithOptions(nil, Options{AsnEnabled: true, LookupTXT: mockLookup})
			p.asnJitter = func() time.Duration { return 0 }

			info := p.getASNInfo("8.8.8.8")
			if info != (ASNInfo{Number: "AS15169", Country: "JP"}) {
				t.Errorf("info = %+v, want AS15169 in JP with no org", info)
			}
		})
	}
}

func TestGetASNInfo_CachesFullInfo(t *testing.T) {
	callCount := 0
	mockLookup := func(query string) ([]string, error) {
		callCount++
		if strings.Contains(query, "origin") {
			return []string{"64512 | 10.0.0.0/8 | DE | ripe | 2000-01-01"}, nil
		}
		return []string{"64512 | EXAMPLE - Example Corp, DE | 2000-01-01"}, nil
	}
	p := NewPingerWithOptions(nil, Options{AsnEnabled: true, LookupTXT: mockLookup})
	p.asnJitter = func() time.Duration { return 0 }

	_ = p.getASNInfo("10.0.0.1")
	countAfterFirst := callCount
	_ = p.getASNInfo("10.0.0.1") // should hit cache
	if callCount != countAfterFirst {
		t.Errorf("second call should use cache; want %d calls, got %d", countAfterFirst, callCount)
	}
}

func TestGetASNInfo_NA_ReturnsEmpty(t *testing.T) {
	mockLookup := func(query string) ([]string, error) {
		return []string{"NA | 1.1.1.0/24 | US | arin | 1992-12-01"}, nil
	}
	p := NewPingerWithOptions(nil, Options{AsnEnabled: true, LookupTXT: mockLookup})
	p.asnJitter = func() time.Duration { return 0 }

	info := p.getASNInfo("1.1.1.1")
	if info.Number != "" || info.Country != "" || info.Org != "" {
		t.Errorf("NA response should return empty ASNInfo, got %+v", info)
	}
}

// TestPinger_LookupASN verifies lookupASN sets the target's ASN field on a
// successful lookup, and that a lookup for an address the target has since
// moved away from does not label the new address with the old one's ASN.
func TestPinger_LookupASN(t *testing.T) {
	tests := []struct {
		name     string
		targetIP string // address the target currently uses; "" leaves the default
		lookupIP string
		txt      string
		wantASN  string
	}{
		{name: "sets ASN on the target", lookupIP: "8.8.8.8", txt: "15169 | 8.8.8.0/24 | US | arin | 1992-12-01", wantASN: "AS15169"},
		{name: "drops the result for an address no longer in use", targetIP: "192.0.2.2", lookupIP: "192.0.2.1", txt: "64500 | 192.0.2.0/24 | JP | apnic | 2000-01-01", wantASN: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			target := stats.NewTargetStats("example.test")
			if tt.targetIP != "" {
				target.SetIP(tt.targetIP)
			}
			p := NewPingerWithOptions(nil, Options{AsnEnabled: true, LookupTXT: func(string) ([]string, error) {
				return []string{tt.txt}, nil
			}})
			p.asnJitter = func() time.Duration { return 0 }

			// Act
			p.lookupASN(context.Background(), target, tt.lookupIP)

			// Assert
			if asn := target.GetView().ASN; asn != tt.wantASN {
				t.Fatalf("ASN = %q, want %q", asn, tt.wantASN)
			}
		})
	}
}

// TestResolveTarget_TracksASNGoroutineInWaitGroup verifies that
// resolveTarget's ASN lookup goroutine is added to p.wg, so Wait() blocks
// until the (slow, uncancellable) DNS lookup finishes rather than letting
// it outlive the pinger.
func TestResolveTarget_TracksASNGoroutineInWaitGroup(t *testing.T) {
	started := make(chan struct{})
	var startOnce sync.Once
	release := make(chan struct{})
	mockLookup := func(query string) ([]string, error) {
		startOnce.Do(func() { close(started) })
		<-release
		return []string{"15169 | 8.8.8.0/24 | US | arin | 1992-12-01"}, nil
	}
	target := stats.NewTargetStats("8.8.8.8")
	p := NewPingerWithOptions(nil, Options{
		AsnEnabled: true,
		LookupTXT:  mockLookup,
		ResolveIPAddr: func(network, address string) (*net.IPAddr, error) {
			return &net.IPAddr{IP: net.ParseIP("8.8.8.8")}, nil
		},
	})
	p.asnJitter = func() time.Duration { return 0 }

	p.resolveTarget(target)

	select {
	case <-started:
	case <-time.After(1 * time.Second):
		t.Fatal("ASN lookup goroutine never started")
	}

	waitDone := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(waitDone)
	}()

	select {
	case <-waitDone:
		t.Fatal("wg.Wait() returned before the in-flight ASN lookup finished")
	case <-time.After(50 * time.Millisecond):
		// expected: Wait() is still blocked on the lookup goroutine.
	}

	close(release)

	select {
	case <-waitDone:
		// success: Wait() unblocked once the lookup goroutine finished.
	case <-time.After(1 * time.Second):
		t.Fatal("wg.Wait() did not return after the ASN lookup completed")
	}
}

// TestLookupASN_ReturnsEarlyAfterStop verifies lookupASN's early-exit guard:
// once p.done is closed, lookupASN must not perform a new DNS lookup.
func TestLookupASN_ReturnsEarlyAfterStop(t *testing.T) {
	called := false
	mockLookup := func(query string) ([]string, error) {
		called = true
		return []string{"15169 | 8.8.8.0/24 | US | arin | 1992-12-01"}, nil
	}
	target := stats.NewTargetStats("8.8.8.8")
	p := NewPingerWithOptions(nil, Options{AsnEnabled: true, LookupTXT: mockLookup})
	p.asnJitter = func() time.Duration { return 0 }
	p.Stop()

	p.lookupASN(context.Background(), target, "8.8.8.8")

	if called {
		t.Error("lookupASN invoked LookupTXT after Stop(); expected early return")
	}
	if got := target.GetView().ASN; got != "" {
		t.Errorf("ASN should remain unset after Stop(), got %q", got)
	}
}

// TestLookupTXTBoundedContextUnblocksOnStop verifies an in-flight Cymru lookup
// stops blocking as soon as Stop() closes p.done, instead of holding
// Wait() for the full asnLookupTimeout. resolveTarget registers ASN lookup
// goroutines on p.wg, so without this the shutdown path (supervisor's
// cur.Wait()) stalls for up to two lookup timeouts.
func TestLookupTXTBoundedContextUnblocksOnStop(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	entered := make(chan struct{})

	p := NewPingerWithOptions(nil, Options{
		LookupTXT: func(string) ([]string, error) {
			close(entered)
			<-release // simulates a DNS server that never answers
			return nil, nil
		},
	})

	returned := make(chan error, 1)
	go func() {
		_, err := p.lookupTXTBoundedContext(context.Background(), "1.0.0.10.origin.asn.cymru.com")
		returned <- err
	}()

	<-entered // the lookup goroutine is inside its blocking call
	p.Stop()

	select {
	case err := <-returned:
		if !errors.Is(err, errPingerStopped) {
			t.Fatalf("expected errPingerStopped, got %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("lookupTXTBoundedContext did not return within 1s of Stop()")
	}
}

// TestGetASNInfo_StopDuringOrgLookupDoesNotCache verifies that when Stop()
// closes p.done while the second (org) Cymru query is in flight, getASNInfo
// discards the result instead of caching a partial record: a real ASN/
// country from the completed origin query paired with a bogus empty Org
// that would be indistinguishable from a genuine "no org found" response.
func TestGetASNInfo_StopDuringOrgLookupDoesNotCache(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	orgEntered := make(chan struct{})

	mockLookup := func(query string) ([]string, error) {
		if strings.Contains(query, "origin") {
			return []string{"15169 | 8.8.8.0/24 | US | arin | 1992-12-01"}, nil
		}
		// org lookup: simulate a DNS server that never answers, so it is
		// still in flight when Stop() fires below.
		close(orgEntered)
		<-release
		return []string{"15169 | US | arin | 2000-03-30 | GOOGLE - Google LLC, US"}, nil
	}

	p := NewPingerWithOptions(nil, Options{LookupTXT: mockLookup})
	p.asnJitter = func() time.Duration { return 0 }

	returned := make(chan ASNInfo, 1)
	go func() {
		returned <- p.getASNInfo("8.8.8.8")
	}()

	<-orgEntered // origin lookup completed; the org lookup is in flight
	p.Stop()

	select {
	case info := <-returned:
		if info != (ASNInfo{}) {
			t.Fatalf("expected zero-value ASNInfo after Stop() mid-org-lookup, got %+v", info)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("getASNInfo did not return within 1s of Stop()")
	}

	p.asnMu.RLock()
	_, cached := p.asnCache["8.8.8.8"]
	p.asnMu.RUnlock()
	if cached {
		t.Error("expected no cache entry for 8.8.8.8 after Stop() aborted the org lookup")
	}
}

// TestLookupTXTBoundedContext_TimesOut verifies that a Cymru DNS query that never
// returns doesn't hang getASNInfo forever (the default net/Resolver-based
// lookupTXT has no timeout of its own).
func TestLookupTXTBoundedContext_TimesOut(t *testing.T) {
	orig := asnLookupTimeout
	asnLookupTimeout = 20 * time.Millisecond
	defer func() { asnLookupTimeout = orig }()

	blocked := make(chan struct{})
	defer close(blocked)
	p := NewPingerWithOptions(nil, Options{
		LookupTXT: func(query string) ([]string, error) {
			<-blocked
			return []string{"15169 | 8.8.8.0/24 | US | arin | 1992-12-01"}, nil
		},
	})

	txts, err := p.lookupTXTBoundedContext(context.Background(), "8.8.8.8.origin.asn.cymru.com")
	if err == nil {
		t.Fatal("expected a timeout error, got nil")
	}
	if txts != nil {
		t.Errorf("expected nil txts on timeout, got %v", txts)
	}
}

// TestGetASNInfo_JitterZero_ReturnsImmediately verifies that with jitter
// disabled (the deterministic test configuration), getASNInfo doesn't add
// any artificial delay before its first DNS query.
func TestGetASNInfo_JitterZero_ReturnsImmediately(t *testing.T) {
	p := NewPingerWithOptions(nil, Options{
		LookupTXT: func(query string) ([]string, error) {
			return []string{"15169 | 8.8.8.0/24 | US | arin | 1992-12-01"}, nil
		},
	})
	p.asnJitter = func() time.Duration { return 0 }

	start := time.Now()
	info := p.getASNInfo("8.8.8.8")
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Errorf("getASNInfo took %s with zero jitter, expected near-instant", elapsed)
	}
	if info.Number != "AS15169" {
		t.Errorf("Number: want AS15169, got %q", info.Number)
	}
}

func TestGetASNInfoForContext(t *testing.T) {
	t.Run("disabled returns the zero value", func(t *testing.T) {
		p := NewPingerWithOptions(nil, Options{AsnEnabled: false})
		if got := p.GetASNInfoForContext(context.Background(), "8.8.8.8"); got != (ASNInfo{}) {
			t.Errorf("GetASNInfoForContext with ASN disabled = %+v, want zero value", got)
		}
	})

	t.Run("enabled returns the looked-up info", func(t *testing.T) {
		lookup := func(query string) ([]string, error) {
			switch {
			case strings.Contains(query, "origin"):
				return []string{"15169 | 8.8.8.0/24 | US | arin | 1992-12-01"}, nil
			case query == "AS15169.asn.cymru.com":
				return []string{"15169 | US | arin | 2000-03-30 | GOOGLE - Google LLC, US"}, nil
			}
			return nil, fmt.Errorf("not found")
		}
		p := NewPingerWithOptions(nil, Options{AsnEnabled: true, LookupTXT: lookup})
		p.asnJitter = func() time.Duration { return 0 }

		info := p.GetASNInfoForContext(context.Background(), "8.8.8.8")

		if info.Number != "AS15169" || info.Country != "US" {
			t.Errorf("GetASNInfoForContext = %+v, want AS15169 / US", info)
		}
	})
}

func TestGetASNInfo_IPv6AndJitter(t *testing.T) {
	var queries []string
	p := NewPingerWithOptions(nil, Options{
		LookupTXT: func(q string) ([]string, error) {
			queries = append(queries, q)
			if strings.Contains(q, "origin6") {
				return []string{"15169 | 2001:4860::/32 | US | arin | 2005-01-01"}, nil
			}
			return []string{"15169"}, nil // org record without a description column
		},
	})

	t.Run("IPv6 uses the nibble-reversed origin6 zone", func(t *testing.T) {
		p.asnJitter = func() time.Duration { return time.Millisecond }
		info := p.getASNInfo("2001:4860:4860::8888")
		if info.Number != "AS15169" || info.Org != "" {
			t.Fatalf("info = %+v, want AS15169 with no org", info)
		}
		want := "8.8.8.8.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.6.8.4.0.6.8.4.1.0.0.2.origin6.asn.cymru.com"
		if queries[0] != want {
			t.Fatalf("origin query = %q, want %q", queries[0], want)
		}
	})

	t.Run("stopping during the jitter delay abandons the lookup", func(t *testing.T) {
		q := NewPingerWithOptions(nil, Options{LookupTXT: func(string) ([]string, error) {
			t.Error("lookup issued after Stop")
			return nil, nil
		}})
		q.asnJitter = func() time.Duration { return time.Hour }
		q.Stop()
		if info := q.getASNInfo("8.8.8.8"); info != (ASNInfo{}) {
			t.Fatalf("info = %+v, want zero value", info)
		}
	})
}

func TestGetASNInfo_SkipsPrivateAndCGNATByDefaultAndCachesOrgByASN(t *testing.T) {
	t.Run("default resolver skips non-public IPs without jitter or DNS", func(t *testing.T) {
		p := NewPingerWithOptions(nil, Options{AsnEnabled: true})
		p.asnJitter = func() time.Duration { return time.Hour } // would hang if not skipped before jitter
		for _, ip := range []string{"10.0.0.1", "172.16.0.1", "192.168.1.1", "127.0.0.1", "100.64.0.1", "169.254.1.1", "::1", "fe80::1", "fd00::1"} {
			start := time.Now()
			if got := p.getASNInfo(ip); got != (ASNInfo{}) {
				t.Fatalf("getASNInfo(%q) = %+v, want empty ASNInfo", ip, got)
			}
			if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
				t.Fatalf("getASNInfo(%q) took %v; non-public IPs must return before jitter/DNS", ip, elapsed)
			}
		}
	})

	t.Run("org lookup is cached across distinct IPs in the same ASN", func(t *testing.T) {
		orgQueries := 0
		p := NewPingerWithOptions(nil, Options{
			AsnEnabled: true,
			LookupTXT: func(q string) ([]string, error) {
				if q == "AS15169.asn.cymru.com" {
					orgQueries++
					return []string{"15169 | US | arin | 2000-03-30 | GOOGLE - Google LLC, US"}, nil
				}
				return []string{"15169 | 8.8.0.0/16 | US | arin | 1992-12-01"}, nil
			},
		})
		p.asnJitter = func() time.Duration { return 0 }

		a := p.getASNInfo("8.8.8.8")
		b := p.getASNInfo("8.8.4.4")
		if a.Org != "Google LLC" || b.Org != "Google LLC" {
			t.Fatalf("orgs = (%q, %q), want Google LLC for both", a.Org, b.Org)
		}
		if orgQueries != 1 {
			t.Fatalf("org TXT queries = %d, want 1 (second IP in AS15169 must reuse cached org)", orgQueries)
		}
	})
}

// TestLookupsForContext_StopWhenCallerCancels verifies the MTR hop annotator
// can abandon a slow ASN or PTR lookup: the call returns once the caller's
// context is cancelled, and the abandoned result is not cached.
func TestLookupsForContext_StopWhenCallerCancels(t *testing.T) {
	blockUntilCancelled := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	tests := []struct {
		name   string
		opts   Options
		lookup func(p *Pinger, ctx context.Context) string
		cached func(p *Pinger) bool
	}{
		{
			name: "ASN",
			opts: Options{LookupTXTContext: func(ctx context.Context, _ string) ([]string, error) { return nil, blockUntilCancelled(ctx) }},
			lookup: func(p *Pinger, ctx context.Context) string {
				return p.GetASNInfoForContext(ctx, "192.0.2.1").Number
			},
			cached: func(p *Pinger) bool { _, ok := p.asnCache["192.0.2.1"]; return ok },
		},
		{
			name: "PTR",
			opts: Options{LookupAddrContext: func(ctx context.Context, _ string) ([]string, error) { return nil, blockUntilCancelled(ctx) }},
			lookup: func(p *Pinger, ctx context.Context) string {
				return p.GetPTRForContext(ctx, "192.0.2.1")
			},
			cached: func(p *Pinger) bool { _, ok := p.ptrCache["192.0.2.1"]; return ok },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			p := NewPingerWithOptions(nil, tt.opts)
			p.AsnEnabled, p.PtrEnabled = true, true
			p.asnJitter = func() time.Duration { return 0 }
			p.ptrJitter = func() time.Duration { return 0 }
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan string, 1)

			// Act
			go func() { done <- tt.lookup(p, ctx) }()
			time.Sleep(20 * time.Millisecond)
			cancel()

			// Assert
			select {
			case got := <-done:
				if got != "" {
					t.Fatalf("got %q, want empty result for a cancelled lookup", got)
				}
			case <-time.After(time.Second):
				t.Fatal("lookup ignored the caller's cancellation")
			}
			if tt.cached(p) {
				t.Fatal("cancelled lookup was cached")
			}
		})
	}
}
