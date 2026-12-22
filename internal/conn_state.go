package wsgw

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// connPhase is where a connection is in its lifecycle. It is in the registry in all phases but the last.
//
// These are the states of docs/backpressure.md 2.2 in wsgw-jakarta, where phaseConnecting is called
// awaiting_registration, and phaseOpen registered: the container hands over the WebSocket there, in a callback.
type connPhase int

const (
	// phaseConnecting: the app may already know the connection's id, but the WebSocket isn't accepted yet.
	phaseConnecting connPhase = iota
	// phaseOpen: the WebSocket is accepted, and pushes can be written to it.
	phaseOpen
	// phaseAwaitingTermination: a push gave up waiting for the connection to open. The WebSocket is closed with 1013
	// when it is accepted.
	phaseAwaitingTermination
	// phaseGone: the app refused the connection, the WebSocket couldn't be accepted, or the connection has ended.
	phaseGone
)

// connState tracks which phase of its lifecycle a connection is in, and lets pushes wait for it to open.
type connState struct {
	mux   sync.Mutex
	phase connPhase
	// connectingDone is closed when the phase leaves phaseConnecting, whatever the outcome.
	connectingDone chan struct{}
	// pushWaited is set when a push had to wait for the connection to open.
	pushWaited bool
}

func newConnState() *connState {
	return &connState{
		phase:          phaseConnecting,
		connectingDone: make(chan struct{}),
	}
}

// open moves the connection from phaseConnecting to phaseOpen. It returns errOpenedTooLate if a push gave up waiting for
// it. Any other error means that open was called at the wrong time: twice, or after the connection has ended.
// pushWaited tells whether a push had to wait for the connection to open.
func (s *connState) open() (pushWaited bool, err error) {
	s.mux.Lock()
	defer s.mux.Unlock()
	switch s.phase {
	case phaseConnecting:
		s.phase = phaseOpen
		close(s.connectingDone)
		return s.pushWaited, nil
	case phaseAwaitingTermination:
		return false, errOpenedTooLate
	default:
		return false, fmt.Errorf("can't open the connection in phase %d", s.phase)
	}
}

// giveUpOpening flags a connection that is still connecting for termination. It reports whether it did.
func (s *connState) giveUpOpening() bool {
	s.mux.Lock()
	defer s.mux.Unlock()
	if s.phase != phaseConnecting {
		return false
	}
	s.phase = phaseAwaitingTermination
	close(s.connectingDone)
	return true
}

func (s *connState) end() {
	s.mux.Lock()
	defer s.mux.Unlock()
	if s.phase == phaseConnecting {
		close(s.connectingDone)
	}
	s.phase = phaseGone
}

func (s *connState) current() connPhase {
	s.mux.Lock()
	defer s.mux.Unlock()
	return s.phase
}

// awaitOpen waits until the connection isn't connecting any more, for at most timeout, and returns the phase it is in
// by then. If it times out, it flags the connection for termination: gaveUp is true only for the call that did so.
func (s *connState) awaitOpen(ctx context.Context, timeout time.Duration) (phase connPhase, gaveUp bool, err error) {
	s.mux.Lock()
	phase = s.phase
	if phase == phaseConnecting {
		s.pushWaited = true
	}
	s.mux.Unlock()
	if phase != phaseConnecting {
		return phase, false, nil
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-s.connectingDone:
	case <-timer.C:
		gaveUp = s.giveUpOpening()
	case <-ctx.Done():
		return phase, false, ctx.Err()
	}
	return s.current(), gaveUp, nil
}
