package pinger

import (
	"context"
	"strings"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
)

// ptrLookupTimeout bounds each PTR (reverse DNS) query, since net.Resolver
// applies no per-call deadline unless its context supplies one. A var (not
// const) so tests can shrink it instead of waiting 3s. Mirrors asnLookupTimeout.
var ptrLookupTimeout = 3 * time.Second

// lookupPTR performs a (potentially slow) reverse DNS (PTR) lookup for ipStr
// and records the result on t, unless t has left that address since. ctx is
// the target's resolution context, so removing the target cancels it; the
// pinger lifetime cancels its DNS calls too, and Wait joins the goroutine
// before the target statistics are reused.
func (p *Pinger) lookupPTR(ctx context.Context, t *stats.TargetStats, ipStr string) {
	select {
	case <-p.done:
		return
	default:
	}
	name := p.getPTRContext(ctx, ipStr)
	if name != "" && ctx.Err() == nil {
		t.SetPTRForIP(ipStr, name)
	}
}

func (p *Pinger) getPTR(ipStr string) string {
	return p.getPTRContext(context.Background(), ipStr)
}

// getPTRContext is getPTR that gives up when ctx is cancelled.
func (p *Pinger) getPTRContext(ctx context.Context, ipStr string) string {
	p.ptrMu.RLock()
	name, found := p.ptrCache[ipStr]
	p.ptrMu.RUnlock()
	if found {
		return name
	}

	if j := p.ptrJitter(); j > 0 {
		select {
		case <-time.After(j):
		case <-p.done:
			return ""
		case <-ctx.Done():
			return ""
		}
	}

	names, err := lookupBoundedContext(ctx, p, ptrLookupTimeout, "ptr", ipStr, p.lookupAddrContext, p.lookupAddr)
	if err != nil || len(names) == 0 {
		return ""
	}

	name = strings.TrimSuffix(names[0], ".")
	if name == "" {
		return ""
	}

	p.ptrMu.Lock()
	p.ptrCache[ipStr] = name
	p.ptrMu.Unlock()
	return name
}
