package server

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"time"

	"lightninginv/internal/protocol"
)

// Which loads run is kept in the table (catalogstore.Simulation), so that a second Start is
// ignored and its settings are not applied.
//
//   - A start is a claim first: the table marks the load as running if it was not, and says
//     whether this caller did it. Only the winner starts the engine. A loser is answered
//     {started: false, running: true} and nothing it asked for is applied.
//   - If the engine cannot be started after a claim (the catalogue's size cannot be saved), the
//     claim is given back.
//   - A stop changes the engine at once, under mu, and records that the table has not been told.
//     The write that tells it follows, and is retried (by the next start, and by the loop of Run)
//     until it succeeds. A table that cannot be reached never keeps a load running, and a start
//     settles that first, so a stop that was not written cannot make the next start look like a
//     second one.
//   - If the table cannot be reached, a start fails: it is not started on the engine's word alone.
//   - A claim whose answer never came back may have been written all the same (a timeout, a lost
//     connection, or an SDK retry that then found its own write). So any error of a claim owes a
//     release of what it asked for, which is settled before the next claim. And a claim that is
//     lost for a load this task is not running is its own stale write, not another task's (there is
//     one control task): it is released and claimed once more, with a warning.
//   - A stop's answer never waits for the table. The write that tells it is settled in the
//     background (settleSoon) and by the loop of Run.
//   - A task that is given a table marks every load as to be released when it starts: whatever a
//     task before it left as running, this one is not running it.
//
// Locks: simMu, then saveMu, then mu. The table is never called with mu held.

// loadEvents names the live events in the table. A query scenario is named by its own name.
const loadEvents = "events"

// allLoads is every load that can be claimed.
func allLoads() []string { return append([]string{loadEvents}, protocol.Scenarios...) }

// errSim is what the browser is told when a start cannot be recorded. What the table said is in
// the log.
var errSim = fmt.Errorf("%w: could not record that the load is running, so nothing was started; try again", ErrUpstream)

// claim asks the table for the loads and returns the ones this caller won. Releases that are still
// owed are settled first, so a stop that was never written is not mistaken for a second start. The
// caller holds simMu.
//
// A claim is one conditional write, and an answer that never comes back (a timeout, a connection
// lost, an SDK retry that finds its own write and fails the condition) does not say whether it was
// written. Both outcomes are made safe:
//   - An error owes a release of everything the claim asked for. A release is idempotent, and it is
//     settled before the next claim, so a write that did go through cannot leave the table saying
//     "running" while the engine is stopped.
//   - A claim that is lost for a load this task is not running was lost to its own earlier write:
//     there is one control task, and a stale "running" is released and claimed once more, with a
//     warning. A load that this task is running stays a lost claim, and its start is ignored.
func (s *Service) claim(names []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), saveTimeout)
	defer cancel()
	if err := s.releaseOwed(ctx); err != nil {
		return nil, errSim
	}
	won, err := s.claimOnce(ctx, names)
	if err != nil {
		return nil, err
	}
	var stale []string
	for _, n := range names {
		if !slices.Contains(won, n) && !s.runningHere(n) {
			stale = append(stale, n)
		}
	}
	if len(stale) == 0 {
		return won, nil
	}
	slog.Warn("The simulation's table says a load runs that this task is not running: releasing it and claiming again", "loads", stale)
	s.mu.Lock()
	for _, n := range stale {
		s.release[n] = true
	}
	s.mu.Unlock()
	// If the rest fails the request fails, and what it did win is not started: it is owed back too.
	if err := s.releaseOwed(ctx); err != nil {
		s.owe(won...)
		return nil, errSim
	}
	again, err := s.claimOnce(ctx, stale)
	if err != nil {
		s.owe(won...)
		return nil, err
	}
	return append(won, again...), nil
}

// owe records that the table must be told these loads are not running. mu is not held.
func (s *Service) owe(names ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range names {
		s.release[n] = true
	}
}

// claimOnce is one call to the table. Any error owes a release of the loads it asked for.
func (s *Service) claimOnce(ctx context.Context, names []string) ([]string, error) {
	won, err := s.o.Sim.Claim(ctx, names)
	if err != nil {
		s.owe(names...)
		s.logSimFailure("claim", err)
		return nil, errSim
	}
	return won, nil
}

// runningHere says whether this task's engine runs the load.
func (s *Service) runningHere(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if name == loadEvents {
		return s.events.running
	}
	return s.queries.scenarios[name]
}

// giveBack hands claims back after a start that did not happen, and tells the table. If that
// fails the release stays owed. The caller holds simMu and not mu.
func (s *Service) giveBack(names ...string) {
	s.owe(names...)
	ctx, cancel := context.WithTimeout(context.Background(), saveTimeout)
	defer cancel()
	_ = s.releaseOwed(ctx)
}

// settleReleases tells the table about the stops it has not been told, if there are any. A
// failure is logged and the release stays owed. The caller holds neither simMu nor mu.
func (s *Service) settleReleases() {
	s.mu.Lock()
	owed := len(s.release)
	s.mu.Unlock()
	if owed == 0 {
		return
	}
	s.simMu.Lock()
	defer s.simMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), saveTimeout)
	defer cancel()
	_ = s.releaseOwed(ctx)
}

// settleSoon tells the table about the stops it has not been told, without making the caller wait:
// a stop's answer must not depend on a table that may be slow or hanging (Launchpad gives the hook
// 10 s). It does the work in a goroutine and only if no start is talking to the table, which
// settles what is owed before it claims; the loop of Run retries every second in any case. One
// goroutine is queued at a time, and a stop that comes after it began starts another.
func (s *Service) settleSoon() {
	s.mu.Lock()
	if len(s.release) == 0 || s.settleQueued {
		s.mu.Unlock()
		return
	}
	s.settleQueued = true
	s.mu.Unlock()
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		s.mu.Lock()
		s.settleQueued = false
		s.mu.Unlock()
		if !s.simMu.TryLock() {
			return
		}
		defer s.simMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), saveTimeout)
		defer cancel()
		_ = s.releaseOwed(ctx)
	}()
}

// releaseOwed writes the releases that are owed. The caller holds simMu and not mu.
func (s *Service) releaseOwed(ctx context.Context) error {
	s.mu.Lock()
	var names []string
	for n := range s.release {
		names = append(names, n)
	}
	s.mu.Unlock()
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	if err := s.o.Sim.Release(ctx, names); err != nil {
		s.logSimFailure("release", err)
		return err
	}
	// A load is started only under simMu, which the caller holds, so none of these has started
	// again since the names were read.
	s.mu.Lock()
	for _, n := range names {
		delete(s.release, n)
	}
	s.mu.Unlock()
	return nil
}

// logSimFailure logs a failure to reach the simulation's state, at most once a minute: the loop
// retries every second, and a table that is down must not fill the log.
func (s *Service) logSimFailure(op string, err error) {
	s.mu.Lock()
	now := s.o.Now()
	quiet := now.Sub(s.lastSimLog) < time.Minute
	if !quiet {
		s.lastSimLog = now
	}
	s.mu.Unlock()
	if !quiet {
		slog.Error("Could not update the simulation's state", "operation", op, "error", oneLine(err.Error()))
	}
}

// simLoop retries the releases that are owed, every second, until ctx ends. It also does the first
// one, which is the reset of a task's start. It does nothing while none is owed.
func (s *Service) simLoop(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		s.settleReleases()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// StopSimulation stops the live events and every query scenario, by the path of the Stop buttons:
// the engine first (both, under one lock), then the table, in the background: the answer does not
// wait for it. It does
// not touch the catalogue load, which is seeding the table and not a simulation. Stopped is false
// for what was not running.
func (s *Service) StopSimulation() (events, queries LoadResult) {
	s.mu.Lock()
	events.Stopped = s.stopEventsLocked()
	var running []string
	for _, sc := range protocol.Scenarios {
		if s.queries.scenarios[sc] {
			running = append(running, sc)
		}
	}
	s.stopScenariosLocked(running)
	queries.Stopped = len(running) > 0
	s.mu.Unlock()
	s.settleSoon()
	return events, queries
}

// stoppedNames lists what a stop just ended, for a message: "the inventory events", "queries".
func stoppedNames(events, queries LoadResult) []string {
	var out []string
	if events.Stopped {
		out = append(out, "the inventory events")
	}
	if queries.Stopped {
		out = append(out, "the queries")
	}
	return out
}
