// Package simstate keeps the one fact the simulator's users must agree on: whether a
// simulation is running. It lives in a DynamoDB table of this instance (tf/state.tf), so
// the answer survives a replaced task and does not depend on which tab asked.
//
// A start is a claim: a conditional write that sets running from absent or false to true.
// Whoever wins starts the engine, and anyone else is told it is running already and
// changes nothing. Settings are deliberately not kept here (see docs/specs/launchpad.md).
package simstate

import (
	"context"
	"sync"
)

// Store is the simulation's state, in a place every start can see.
type Store interface {
	// Claim records "running" if it is not recorded already. It reports whether this call
	// did, so exactly one of several concurrent starts gets true. An error means the state
	// could not be read or written: the caller must not start.
	Claim(ctx context.Context) (claimed bool, err error)
	// Release records "stopped". It is safe to repeat.
	Release(ctx context.Context) error
	// Reset records "stopped" whatever was there, and reports whether it was "running". A
	// task calls it as it starts: nothing runs in a new task, so a recorded "running" is a
	// leftover of one that ended without saying so.
	Reset(ctx context.Context) (wasRunning bool, err error)
}

// Memory is a Store that keeps the state in the process. Tests use it, and it can stand
// in for DynamoDB where there is none.
type Memory struct {
	mu      sync.Mutex
	running bool
	// err, if set, is returned by every call, as an unreachable table would.
	err error
	// onClaim, if set, runs at the start of Claim, with the lock released.
	onClaim func()
}

// NewMemory returns an empty store: nothing is running.
func NewMemory() *Memory { return &Memory{} }

// SetRunning sets the recorded state, for example to a leftover from a task that is gone.
func (m *Memory) SetRunning(v bool) {
	m.mu.Lock()
	m.running = v
	m.mu.Unlock()
}

// Running is the recorded state.
func (m *Memory) Running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running
}

// FailWith makes every later call return err. A nil err restores the store.
func (m *Memory) FailWith(err error) {
	m.mu.Lock()
	m.err = err
	m.mu.Unlock()
}

// BeforeClaim registers a function Claim runs first, so a test can make something happen
// between a start's decision to claim and the claim itself.
func (m *Memory) BeforeClaim(fn func()) {
	m.mu.Lock()
	m.onClaim = fn
	m.mu.Unlock()
}

func (m *Memory) Claim(context.Context) (bool, error) {
	m.mu.Lock()
	hook := m.onClaim
	m.mu.Unlock()
	if hook != nil {
		hook()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return false, m.err
	}
	if m.running {
		return false, nil
	}
	m.running = true
	return true, nil
}

func (m *Memory) Release(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.running = false
	return nil
}

func (m *Memory) Reset(context.Context) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return false, m.err
	}
	was := m.running
	m.running = false
	return was, nil
}
