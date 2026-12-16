package remote

import (
	"errors"
	"io"
	"sync"
	"time"
)

var errQueueOverflow = errors.New("the connection is too slow: results are piling up")

// maxRoutesPerTurn caps how many route snapshots are written alongside one
// ping batch so a large route backlog cannot hold up ping events.
const maxRoutesPerTurn = 16

// sender writes a probe's reports from one goroutine, so that a connection
// that stalls never holds up the measurement: a ping worker waiting to write
// would miss replies and report them as lost. Results are kept in order and
// never dropped; when they cannot be delivered the session fails.
type sender struct {
	w          io.Writer
	batchDelay time.Duration // how long results wait for others to share a line
	maxQueued  int
	maxStall   time.Duration

	failed chan error    // receives the first failure
	done   chan struct{} // closed when run returns
	wake   chan struct{}

	mu         sync.Mutex
	messages   []Message // everything but results; sent before them
	held       []Message // target metadata queued before Ready
	events     []Event
	routes     map[uint32]*Route // latest queued snapshot per target
	routeOrder []uint32          // FIFO order of targets in routes
	// released is set by Ready: the measurement starts before it is
	// announced, and neither results nor metadata may precede that.
	released     bool
	finishing    bool
	last         *Error
	broken       bool
	writingSince time.Time // zero while no write is in progress
}

func newSender(w io.Writer) *sender {
	return &sender{
		w:          w,
		batchDelay: 100 * time.Millisecond,
		maxQueued:  1 << 17, // 16 s of MaxTargets at one ping per second
		maxStall:   15 * time.Second,
		failed:     make(chan error, 1),
		done:       make(chan struct{}),
		wake:       make(chan struct{}, 1),
	}
}

func (s *sender) wakeUp() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// send queues a message other than results.
func (s *sender) send(m Message) {
	s.mu.Lock()
	_, isMeta := m.(*TargetMeta)
	_, isReady := m.(*Ready)
	if isMeta && !s.released {
		s.held = append(s.held, m)
	} else {
		s.messages = append(s.messages, m)
	}
	if isReady {
		s.released = true
		s.messages, s.held = append(s.messages, s.held...), nil
	}
	s.mu.Unlock()
	s.wakeUp()
}

// add queues a result without blocking.
func (s *sender) add(e Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken {
		return
	}
	if len(s.events) >= s.maxQueued || !s.writingSince.IsZero() && time.Since(s.writingSince) > s.maxStall {
		s.failLocked(errQueueOverflow)
		return
	}
	s.events = append(s.events, e)
	if len(s.events) == MaxPerLine {
		s.wakeUp()
	}
}

// addRoute queues a route snapshot without blocking. A newer snapshot for a
// target already queued replaces it in place.
func (s *sender) addRoute(r *Route) {
	s.mu.Lock()
	if s.broken || s.finishing {
		s.mu.Unlock()
		return
	}
	if s.routes == nil {
		s.routes = make(map[uint32]*Route)
	}
	if _, queued := s.routes[r.ID]; !queued {
		s.routeOrder = append(s.routeOrder, r.ID)
	}
	s.routes[r.ID] = r
	wake := s.released
	s.mu.Unlock()
	if wake {
		s.wakeUp()
	}
}

// finish has run write what is queued, then last unless nil, and return.
// Queued route snapshots are dropped; ping events and last are not.
func (s *sender) finish(last *Error) {
	s.mu.Lock()
	s.finishing, s.last = true, last
	s.routes, s.routeOrder = nil, nil
	s.mu.Unlock()
	s.wakeUp()
}

func (s *sender) failLocked(err error) {
	s.broken = true
	s.events = nil
	s.routes, s.routeOrder = nil, nil
	select {
	case s.failed <- err:
	default:
	}
}

// run writes until finish is called or a write fails.
func (s *sender) run() {
	defer close(s.done)
	ticker := time.NewTicker(s.batchDelay)
	defer ticker.Stop()
	for {
		select {
		case <-s.wake:
		case <-ticker.C:
		}
		for more := true; more; {
			var messages []Message
			var finished bool
			messages, more, finished = s.take()
			for _, m := range messages {
				if err := s.write(m); err != nil {
					s.mu.Lock()
					s.failLocked(err)
					s.mu.Unlock()
					return
				}
			}
			if finished {
				return
			}
		}
	}
}

// take removes what to write next: the queued messages and one batch of
// results. It reports whether another full batch is waiting, and whether
// this was everything before finishing.
func (s *sender) take() (out []Message, more, finished bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, s.messages = s.messages, nil
	if s.released {
		if n := min(len(s.events), MaxPerLine); n > 0 {
			out = append(out, &Ping{Events: s.events[:n:n]})
			if s.events = s.events[n:]; len(s.events) == 0 {
				s.events = nil // let the written batches go
			}
		}
		if !s.finishing {
			if n := min(len(s.routeOrder), maxRoutesPerTurn); n > 0 {
				for _, id := range s.routeOrder[:n] {
					out = append(out, s.routes[id])
					delete(s.routes, id)
				}
				rem := copy(s.routeOrder, s.routeOrder[n:])
				if rem == 0 {
					s.routeOrder = nil
				} else {
					s.routeOrder = s.routeOrder[:rem]
				}
			}
		}
	}
	if !s.finishing {
		return out, s.released && (len(s.events) >= MaxPerLine || len(s.routeOrder) > 0), false
	}
	if len(s.events) > 0 && s.released {
		return out, true, false
	}
	if s.last != nil {
		out = append(out, s.last)
	}
	return out, false, true
}

func (s *sender) write(m Message) error {
	line, err := Encode(m)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.writingSince = time.Now()
	s.mu.Unlock()
	_, err = s.w.Write(line)
	s.mu.Lock()
	s.writingSince = time.Time{}
	s.mu.Unlock()
	return err
}
