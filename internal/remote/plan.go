package remote

import (
	"errors"
	"fmt"
)

// Plan is what a probe has been told to measure.
type Plan struct {
	Start   Start
	Targets []Target
}

// PlanBuilder assembles a Plan from the commands a probe reads. The zero
// value is ready to use.
type PlanBuilder struct {
	targets []Target
	ids     map[uint32]bool
	started bool
}

// Add takes the next command. It returns the plan on the Start that
// completes it, and nil for every other command.
func (b *PlanBuilder) Add(m Message) (*Plan, error) {
	switch m := m.(type) {
	case *Heartbeat:
		return nil, nil
	case *Targets:
		return nil, b.addTargets(m.Targets)
	case *Start:
		if b.started {
			return nil, errors.New("started twice")
		}
		if len(b.targets) == 0 {
			return nil, errors.New("started without targets")
		}
		b.started = true
		return &Plan{Start: *m, Targets: b.targets}, nil
	default:
		return nil, fmt.Errorf("unexpected %s", m.kind())
	}
}

func (b *PlanBuilder) addTargets(targets []Target) error {
	if b.started {
		return errors.New("targets after start")
	}
	if len(b.targets)+len(targets) > MaxTargets {
		return fmt.Errorf("more than %d targets", MaxTargets)
	}
	if b.ids == nil {
		b.ids = make(map[uint32]bool)
	}
	for _, t := range targets {
		if b.ids[t.ID] {
			return fmt.Errorf("target ID %d used twice", t.ID)
		}
		b.ids[t.ID] = true
		b.targets = append(b.targets, t)
	}
	return nil
}
