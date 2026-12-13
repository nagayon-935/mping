package web

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"
)

// deadlineWriter records the order of writes, flushes and write-deadline changes.
type deadlineWriter struct {
	mu     sync.Mutex
	header http.Header
	log    []string
}

func (w *deadlineWriter) Header() http.Header { return w.header }
func (w *deadlineWriter) WriteHeader(int)     {}
func (w *deadlineWriter) Flush()              { w.record("flush") }
func (w *deadlineWriter) record(s string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, s)
}
func (w *deadlineWriter) Write(p []byte) (int, error) {
	switch {
	case bytes.Contains(p, []byte("event: snapshot")):
		w.record("write:event")
	case bytes.HasPrefix(p, []byte(":")):
		w.record("write:heartbeat")
	default:
		w.record("write")
	}
	return len(p), nil
}
func (w *deadlineWriter) SetWriteDeadline(t time.Time) error {
	if t.IsZero() {
		w.record("deadline:clear")
	} else {
		w.record("deadline:set")
	}
	return nil
}
func (w *deadlineWriter) snapshot() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.log...)
}

func TestStreamBoundsEachWriteWithADeadline(t *testing.T) {
	backend := handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"a"`)
		_, _ = w.Write([]byte(`{}`))
	})}
	fetcher := &snapshotFetcher{client: &http.Client{Transport: backend}}
	cfg := handlerConfig{streamInterval: time.Hour, heartbeatInterval: 10 * time.Millisecond}
	h := handleStream(context.Background(), fetcher, cfg)

	rctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stream", nil).WithContext(rctx)
	w := &deadlineWriter{header: http.Header{}}
	done := make(chan struct{})
	go func() { defer close(done); h(w, req) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	deadline := time.After(2 * time.Second)
	for {
		snap := w.snapshot()
		if slices.Contains(snap, "write:event") && slices.Contains(snap, "write:heartbeat") {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("no event and heartbeat written: %v", snap)
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	<-done

	log := w.snapshot()
	for i, e := range log {
		if e != "write:event" && e != "write:heartbeat" {
			continue
		}
		if i == 0 || log[i-1] != "deadline:set" {
			t.Fatalf("%s at #%d is not preceded by a deadline: %v", e, i, log)
		}
		if i+2 >= len(log) || log[i+1] != "flush" || log[i+2] != "deadline:clear" {
			t.Fatalf("%s at #%d is not followed by flush and deadline reset: %v", e, i, log)
		}
	}
}
