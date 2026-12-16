package remote

import (
	"bytes"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

// blockedWriter accepts nothing until it is released, like an ssh connection
// that has stalled.
type blockedWriter struct {
	release chan struct{}
	mu      sync.Mutex
	buf     bytes.Buffer
}

func (w *blockedWriter) Write(b []byte) (int, error) {
	<-w.release
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(b)
}

func readAll(t *testing.T, r io.Reader) []Message {
	t.Helper()
	var out []Message
	reader := NewReportReader(r)
	for {
		m, err := reader.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		out = append(out, m)
	}
}

func TestSenderHoldsResultsUntilReadyAndKeepsTheirOrder(t *testing.T) {
	// Arrange
	var buf bytes.Buffer
	s := newSender(&buf)
	go s.run()

	// Act: the measurement's first results can precede its Ready.
	s.send(&Hello{Protocol: ProtocolVersion, Version: "v1"})
	for i := range MaxPerLine + 10 {
		s.add(sent(time.Duration(i)))
	}
	s.send(&Ready{})
	s.finish(nil)
	<-s.done

	// Assert
	got := readAll(t, &buf)
	if len(got) < 3 {
		t.Fatalf("%d messages, want hello, ready and the results", len(got))
	}
	if _, ok := got[0].(*Hello); !ok {
		t.Fatalf("first message is %T, want hello", got[0])
	}
	if _, ok := got[1].(*Ready); !ok {
		t.Fatalf("second message is %T, want ready", got[1])
	}
	next := 0
	for _, m := range got[2:] {
		for _, e := range m.(*Ping).Events {
			if e.At != time.Duration(next) {
				t.Fatalf("event %d has time %d: results were lost or reordered", next, e.At)
			}
			next++
		}
	}
	if next != MaxPerLine+10 {
		t.Fatalf("%d results arrived, want %d", next, MaxPerLine+10)
	}
}

func TestSenderBatchesResults(t *testing.T) {
	var buf bytes.Buffer
	s := newSender(&buf)
	s.send(&Ready{})
	s.add(sent(1))
	s.add(sent(2))
	go s.run()
	s.finish(nil)
	<-s.done
	if got := readAll(t, &buf); len(got) != 2 {
		t.Fatalf("%d lines, want ready and one batch", len(got))
	}
}

// add runs under a target's lock, in the ping worker: it must never wait for
// the connection, and a stall must end the session instead of losing results.
func TestSenderFailsInsteadOfBlockingOrDropping(t *testing.T) {
	tests := map[string]func(s *sender){
		"too many results": func(s *sender) { s.maxQueued = 100 },
		"stalled too long": func(s *sender) { s.maxStall = 30 * time.Millisecond },
	}
	for name, limit := range tests {
		t.Run(name, func(t *testing.T) {
			// Arrange
			w := &blockedWriter{release: make(chan struct{})}
			s := newSender(w)
			s.batchDelay = time.Millisecond
			limit(s)
			go s.run()
			s.send(&Ready{})

			// Act
			deadline := time.After(5 * time.Second)
			for i := 0; ; i++ {
				s.add(sent(time.Duration(i)))
				select {
				case err := <-s.failed:
					// Assert
					if !errors.Is(err, errQueueOverflow) {
						t.Fatalf("failed with %v, want errQueueOverflow", err)
					}
					close(w.release)
					s.finish(&Error{Code: CodeOverflow, Message: "stalled"})
					<-s.done
					return
				case <-deadline:
					t.Fatal("never failed")
				case <-time.After(100 * time.Microsecond):
				}
			}
		})
	}
}

func TestSenderReportsAWriteError(t *testing.T) {
	pr, pw := io.Pipe()
	_ = pr.Close()
	s := newSender(pw)
	go s.run()
	s.send(&Ready{})
	select {
	case err := <-s.failed:
		if err == nil || errors.Is(err, errQueueOverflow) {
			t.Fatalf("failed with %v, want the write error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the write error was not reported")
	}
	<-s.done
	s.addRoute(&Route{ID: 1, At: 1, Error: "ignored"})
	s.mu.Lock()
	queued := len(s.routeOrder) + len(s.routes)
	s.mu.Unlock()
	if queued != 0 {
		t.Fatalf("queued %d routes on a broken sender, want 0", queued)
	}
}

func TestSenderReplacesQueuedRoutesInPlaceAndHoldsUntilReady(t *testing.T) {
	// Arrange: queue routes before Ready; update target 1 after 2 and 3.
	var buf bytes.Buffer
	s := newSender(&buf)
	s.send(&Hello{Protocol: ProtocolVersion, Version: "v1"})
	s.addRoute(&Route{ID: 1, At: 1, Error: "old-1"})
	s.addRoute(&Route{ID: 2, At: 2, Error: "v2"})
	s.addRoute(&Route{ID: 3, At: 3, Error: "v3"})
	s.addRoute(&Route{ID: 1, At: 4, Error: "new-1"})

	// Nothing sent before Ready.
	go s.run()
	s.send(&Ready{})

	// Wait until routes are written before calling finish (finish drops queued routes).
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		empty := len(s.routeOrder) == 0 && len(s.messages) == 0
		s.mu.Unlock()
		if empty {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("routes were never drained")
		}
		time.Sleep(time.Millisecond)
	}
	s.finish(nil)
	<-s.done

	// Assert: Hello, Ready, then targets 1 (new-1), 2, 3 in FIFO order.
	got := readAll(t, &buf)
	if len(got) != 5 {
		t.Fatalf("got %d messages (%+v), want 5", len(got), got)
	}
	if _, ok := got[0].(*Hello); !ok {
		t.Fatalf("got[0] = %T, want *Hello", got[0])
	}
	if _, ok := got[1].(*Ready); !ok {
		t.Fatalf("got[1] = %T, want *Ready", got[1])
	}
	want := []struct {
		id  uint32
		err string
	}{{1, "new-1"}, {2, "v2"}, {3, "v3"}}
	for i, w := range want {
		rt, ok := got[2+i].(*Route)
		if !ok || rt.ID != w.id || rt.Error != w.err {
			t.Fatalf("route %d = %+v, want id=%d err=%q", i, got[2+i], w.id, w.err)
		}
	}
}

func TestSenderRouteBacklogDoesNotDelayPingEvents(t *testing.T) {
	// Arrange: long batchDelay so draining the backlog must use `more`, not the ticker.
	// Intercept writes so we can inject a ping event after the first route write.
	pr, pw := io.Pipe()
	s := newSender(pw)
	s.batchDelay = 10 * time.Second
	s.send(&Ready{})
	const totalRoutes = 64
	for i := range totalRoutes {
		s.addRoute(&Route{ID: uint32(i + 1), At: time.Duration(i + 1), Error: "r"})
	}

	var got []Message
	done := make(chan struct{})
	go func() {
		defer close(done)
		r := NewReportReader(pr)
		injected := false
		for {
			m, err := r.Next()
			if err != nil {
				return
			}
			got = append(got, m)
			if !injected {
				if _, ok := m.(*Route); ok {
					injected = true
					s.add(sent(99))
				}
			}
			if len(got) == 1+totalRoutes+1 { // Ready + 64 routes + 1 Ping
				s.finish(nil)
			}
		}
	}()

	go s.run()
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Fatal("route backlog did not drain without waiting for batchDelay")
	}
	_ = pw.Close()
	<-done

	// Assert: the Ping arrived well before the end of the 64-route backlog.
	pingPos := -1
	routesBeforePing := 0
	for i, m := range got {
		if _, ok := m.(*Ping); ok {
			pingPos = i
			break
		}
		if _, ok := m.(*Route); ok {
			routesBeforePing++
		}
	}
	if pingPos < 0 {
		t.Fatalf("ping event never arrived (got %d messages)", len(got))
	}
	if routesBeforePing > maxRoutesPerTurn {
		t.Fatalf("ping waited behind %d routes, want at most %d", routesBeforePing, maxRoutesPerTurn)
	}
}

func TestSenderDropsQueuedRoutesOnFinishButKeepsEventsAndError(t *testing.T) {
	// Arrange: queue events and routes, then finish with an Error before run starts.
	var buf bytes.Buffer
	s := newSender(&buf)
	s.send(&Ready{})
	s.add(sent(1))
	for i := range 20 {
		s.addRoute(&Route{ID: uint32(i + 1), At: 1, Error: "drop me"})
	}
	s.finish(&Error{Code: CodeOverflow, Message: "bye"})

	// Act
	go s.run()
	<-s.done

	// Assert: Ready, Ping, Error — zero Routes.
	got := readAll(t, &buf)
	if len(got) != 3 {
		t.Fatalf("got %d messages (%+v), want Ready, Ping and Error", len(got), got)
	}
	if _, ok := got[0].(*Ready); !ok {
		t.Fatalf("got[0] = %T, want *Ready", got[0])
	}
	if _, ok := got[1].(*Ping); !ok {
		t.Fatalf("got[1] = %T, want *Ping", got[1])
	}
	if e, ok := got[2].(*Error); !ok || e.Code != CodeOverflow {
		t.Fatalf("got[2] = %+v, want *Error(queue_overflow)", got[2])
	}
}
