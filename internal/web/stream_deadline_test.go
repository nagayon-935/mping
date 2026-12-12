package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// deadlineWriter records the order of writes and write-deadline changes.
type deadlineWriter struct {
	mu     sync.Mutex
	header http.Header
	log    []string
}

func (w *deadlineWriter) Header() http.Header { return w.header }
func (w *deadlineWriter) WriteHeader(int)     {}
func (w *deadlineWriter) Flush()              {}
func (w *deadlineWriter) record(s string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, s)
}
func (w *deadlineWriter) Write(p []byte) (int, error) {
	w.record("write")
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

	deadline := time.After(2 * time.Second)
	for {
		if strings.Count(strings.Join(w.snapshot(), ","), "write") >= 2 { // event + heartbeat
			break
		}
		select {
		case <-deadline:
			t.Fatalf("no event and heartbeat written: %v", w.snapshot())
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	<-done

	log := w.snapshot()
	for i, e := range log {
		if e != "write" {
			continue
		}
		if i == 0 || log[i-1] != "deadline:set" {
			t.Fatalf("write #%d is not preceded by a deadline: %v", i, log)
		}
		if i+1 >= len(log) || log[i+1] != "deadline:clear" {
			t.Fatalf("write #%d is not followed by a deadline reset: %v", i, log)
		}
	}
}
