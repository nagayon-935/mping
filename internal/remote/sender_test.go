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
}
