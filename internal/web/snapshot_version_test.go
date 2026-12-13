package web

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/nagayon-935/mping/internal/stats"
)

// versionedProvider swaps its target list under a separate publish version,
// like the supervisor's targetSnap: the stats generation may already have
// moved before the new list is published.
type versionedProvider struct {
	fakeProvider
	version atomic.Uint64
}

func (v *versionedProvider) PublishVersion() uint64 { return v.version.Load() }

func TestSnapshotCacheRebuildsWhenTargetsArePublishedWithoutNewGeneration(t *testing.T) {
	a, b := stats.NewTargetStats("a.example"), stats.NewTargetStats("b.example")
	p := &versionedProvider{fakeProvider: fakeProvider{targets: []*stats.TargetStats{a, b}}}
	src := NewSource()
	src.Set(p)
	cache := newSnapshotCache(src, func() uint64 { return 1 }) // generation stays put

	before, _, err := cache.get()
	if err != nil || !bytes.Contains(before, []byte("b.example")) {
		t.Fatalf("first snapshot = %s, %v", before, err)
	}

	// The target is deleted: the list is published after the generation moved.
	p.targets = []*stats.TargetStats{a}
	p.version.Add(1)

	after, _, err := cache.get()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(after, []byte("b.example")) {
		t.Fatalf("stale target list served after publish: %s", after)
	}
}

// The ETag must change with the publish version too: otherwise a frontend
// that already holds the pre-delete snapshot gets 304 and keeps serving it.
func TestSnapshotETagChangesWhenTargetsArePublished(t *testing.T) {
	a, b := stats.NewTargetStats("a.example"), stats.NewTargetStats("b.example")
	p := &versionedProvider{fakeProvider: fakeProvider{targets: []*stats.TargetStats{a, b}}}
	src := NewSource()
	src.Set(p)
	h := handleSnapshot(newSnapshotCache(src, func() uint64 { return 1 }))

	first := httptest.NewRecorder()
	h(first, httptest.NewRequest(http.MethodGet, "/api/v1/snapshot", nil))
	tag := first.Header().Get("ETag")

	p.targets = []*stats.TargetStats{a}
	p.version.Add(1)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/snapshot", nil)
	req.Header.Set("If-None-Match", tag)
	second := httptest.NewRecorder()
	h(second, req)
	if second.Code != http.StatusOK || bytes.Contains(second.Body.Bytes(), []byte("b.example")) {
		t.Fatalf("after publish: status %d (ETag %q → %q), body %s; want 200 without b.example",
			second.Code, tag, second.Header().Get("ETag"), second.Body.String())
	}
}
