package pipeline

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"

	"pims/internal/anomaly"
	"pims/internal/sim"
	"pims/internal/simstate"
)

// Errors of the "Normal day?" scenario. Their texts are fixed and reach the browser as they are.
var (
	// ErrScenarioRunning is the answer to a start while a scenario runs: the one run is everybody's.
	ErrScenarioRunning = errors.New("already running: the scenario is playing, and this page shows it")
	// ErrScenarioActive is the answer to a simulation or an Initialise while a scenario runs.
	ErrScenarioActive = errors.New("stop the Normal day scenario first")
	// ErrScenarioSimulating is the answer to a scenario start while the simulator runs.
	ErrScenarioSimulating = errors.New("stop the simulation before you start the scenario")
	// ErrScenarioNoHistory is the answer to a scenario start before the history is loaded: the check
	// compares the day with it.
	ErrScenarioNoHistory = errors.New("initialise the history first: the scenario is measured against it")
	// ErrNoScenario is the answer to a check or a toggle when no scenario runs.
	ErrNoScenario = errors.New("no scenario is running: press Start Tuesday")
	// ErrScenarioUnavailable is the answer when this instance cannot play the scenario.
	ErrScenarioUnavailable = errors.New("the scenario is not available here")
	// ErrScenarioStateUnavailable is returned when the claim cannot be recorded. Fixed on purpose, as
	// ErrStateUnavailable is: the cause names AWS resources.
	ErrScenarioStateUnavailable = errors.New("the scenario was not started: the simulation state table could not be reached")
	// ErrCheckFailed is what a check that could not run says. The cause is in the process log only.
	ErrCheckFailed = errors.New("the check could not run: the tables did not answer, and it will try again")
	// ErrCheckCancelled is what a check that was cut short says: the scenario ended, or the server is
	// shutting down. A context's own text ("context canceled") never reaches a client.
	ErrCheckCancelled = errors.New("the check was stopped before it finished")
)

// The messages a scenario that ended by itself gives, the only text of a failure that reaches the UI.
const (
	// ScenarioFailedMessage is what a scenario that stopped on database errors says.
	ScenarioFailedMessage = "The scenario stopped: the clinic's database stopped answering."
	// CheckFailedMessage is what a report of a check that could not run says.
	CheckFailedMessage = "The check could not read the tables. It will try again."
)

// Scenario statuses, as the UI sees them.
const (
	ScenarioIdle     = "idle"
	ScenarioPlaying  = "running"
	ScenarioStopped  = "stopped"
	ScenarioFinished = "finished"
	ScenarioFailed   = "failed"
)

// Event names of the scenario, which the server sends on to the browser.
const (
	EventScenario      = "scenario"
	EventAnomalyResult = "anomaly:result"
)

// The check's pace and the lag it allows for. They are variables for tests.
var (
	// AnomalyEvery is how long the check loop waits between one check ending and the next beginning.
	AnomalyEvery = 20 * time.Second
	// anomalyFresh is how old a check may be and still be handed to someone who asks for one.
	anomalyFresh = 5 * time.Second
	// anomalyBackoff is how long a check that failed is handed to someone who asks for one, so a press
	// repeated against tables that do not answer does not run a full scan each time.
	anomalyBackoff = 10 * time.Second
	// anomalyTimeout bounds one check of the loop. A scan of the tables can take minutes on a slow link.
	anomalyTimeout = 3 * time.Minute
	// TableflowLag is the time Tableflow takes to commit a row to Iceberg, which the check allows for:
	// it reads the clinic as of the scenario's clock that long ago.
	TableflowLag = 3 * time.Minute
	// scenarioWarmup is how long after the start the check waits before it reads anything: the day's
	// appointments are written in a burst, and a commit that took half of it would show half-reminded
	// patients as a failure.
	scenarioWarmup = TableflowLag + time.Minute
	// scenarioStopWait is how long a stop waits for the run to wind down.
	scenarioStopWait = 2 * time.Second
	// scenarioBookTimeout bounds the start's one burst of writes.
	scenarioBookTimeout = 60 * time.Second
)

// ScenarioState is where the scenario is, for the UI. It is the one run's, whoever asks.
type ScenarioState struct {
	sim.ScenarioStats
	// Status is idle, running, stopped, finished or failed.
	Status string `json:"status"`
	// Available says whether Start Tuesday would be accepted now, and Reason why not if it would not.
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	// FailAt is when the failure would begin on the scenario's clock, and StartedAt when the clock began
	// (wall time). Clock was read at ServerTime, so a browser can carry it on at Speed between events.
	FailAt     time.Time `json:"failAt,omitzero"`
	StartedAt  time.Time `json:"startedAt,omitzero"`
	ServerTime time.Time `json:"serverTime"`
	// CheckEverySeconds is how often the server checks.
	CheckEverySeconds int    `json:"checkEverySeconds"`
	Message           string `json:"message,omitempty"`
}

// ScenarioEvent is one thing the scenario tells the browser: its state, or a check's result.
type ScenarioEvent struct {
	Name   string
	State  ScenarioState
	Report *anomaly.Report
}

// scnRun is the scenario's run in this process, and what the checks of it know.
type scnRun struct {
	run *sim.ScenarioRun
	// Guarded by Pipeline.mu.
	rec simstate.ScenarioRecord
	// loopPanicked says the check loop died of a panic: the run's end is then a failure.
	loopPanicked bool
	failMu       sync.Mutex // serialises the failure toggle: store, run and rec change together
	ended        bool
	finished     bool
	failed       bool
	endOnce      chan struct{} // closed once the end has been handled
	recErr       error
	loop         context.CancelFunc
	loopDone     chan struct{}
	report       *anomaly.Report
	reportAt     time.Time
	flight       *checkFlight
	first        *firstFlag
}

type checkFlight struct {
	done chan struct{}
	rep  anomaly.Report
	err  error
}

type firstFlag struct{ clock, asOf time.Time }

// SetScenarioHook sets where the scenario's events go. It is called from background goroutines and
// must not block. Call it before setup.
func (p *Pipeline) SetScenarioHook(fn func(ScenarioEvent)) {
	p.mu.Lock()
	p.onScenario = fn
	p.mu.Unlock()
}

func (p *Pipeline) wall() time.Time {
	if p.deps.Wall != nil {
		return p.deps.Wall()
	}
	return time.Now()
}

func (p *Pipeline) emitScenario(name string, rep *anomaly.Report) {
	p.mu.Lock()
	fn := p.onScenario
	p.mu.Unlock()
	if fn != nil {
		fn(ScenarioEvent{Name: name, State: p.ScenarioState(), Report: rep})
	}
}

// scenarioActive reports whether a scenario plays here. Guarded by simMu by whoever decides on it.
func (p *Pipeline) scenarioActive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.scn != nil && !p.scn.ended
}

func (p *Pipeline) scenarioStore() (simstate.ScenarioStore, bool) {
	s, ok := p.deps.SimState.(simstate.ScenarioStore)
	return s, ok
}

// ScenarioState returns where the scenario is: the run's, or idle.
func (p *Pipeline) ScenarioState() ScenarioState {
	p.mu.Lock()
	sr := p.scn
	ready, reason := p.scenarioReadyLocked()
	p.mu.Unlock()
	st := ScenarioState{Status: ScenarioIdle, Available: ready, Reason: reason, ServerTime: p.wall(), CheckEverySeconds: int(AnomalyEvery.Seconds())}
	st.Speed = sim.DefaultScenarioSpeed
	if sr == nil {
		return st
	}
	stats := sr.run.Stats()
	p.mu.Lock()
	ended, finished, failed := sr.ended, sr.finished, sr.failed
	p.mu.Unlock()
	st.ScenarioStats = stats
	st.StartedAt = sr.run.Start()
	st.FailAt = sr.run.Day().Add(sim.ScenarioFailClock)
	switch {
	case !ended:
		st.Status, st.Available, st.Reason = ScenarioPlaying, false, ErrScenarioRunning.Error()
	case failed:
		st.Status, st.Message = ScenarioFailed, ScenarioFailedMessage
	case finished:
		st.Status = ScenarioFinished
	default:
		st.Status = ScenarioStopped
	}
	return st
}

// scenarioReadyLocked says whether the scenario could start now, from what the process knows. The
// caller must hold p.mu. The start itself checks again, against the store.
func (p *Pipeline) scenarioReadyLocked() (bool, string) {
	switch {
	case p.sim == nil || p.closed || p.steps[StepConnector].Status != StatusDone || p.steps[StepTableflow].Status != StatusDone:
		return false, ErrInitNotReady.Error()
	case p.scn != nil && !p.scn.ended:
		return false, ErrScenarioRunning.Error()
	case p.init.run != nil:
		return false, ErrInitRunning.Error()
	case p.init.rec.Status != simstate.InitDone:
		return false, ErrScenarioNoHistory.Error()
	case p.sim.Stats().Running:
		return false, ErrScenarioSimulating.Error()
	}
	return true, ""
}

// AnomalyReport returns the latest check of the scenario, or nil.
func (p *Pipeline) AnomalyReport() *anomaly.Report {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.scn == nil || p.scn.report == nil {
		return nil
	}
	r := *p.scn.report
	return &r
}

// firstTuesday is the first Tuesday on or after day.
func firstTuesday(day time.Time) time.Time {
	day = midnight(day)
	return day.AddDate(0, 0, int(time.Tuesday-day.Weekday()+7)%7)
}

// StartScenario starts the "Normal day?" scenario: a person's press of Start Tuesday, which nothing
// else makes. It is a simulation and follows the simulator's rules. It takes simMu, so it never runs
// beside the simulator or the history load, it needs the history to be loaded, and it is claimed in
// the instance's state item first, so of many presses one wins and the rest are told
// (ErrScenarioRunning). It plays the first Tuesday on or after the simulator's start date that no
// earlier run played.
//
// A start that fails or is stopped while it books still consumes its Tuesday: the claim keeps the day
// (releaseScenario), so the next press plays the following one. The rows it had written stay in the
// tables, and being a Tuesday of the clinic's own they are part of the baseline (the median of the
// prior 26 same-weekday days) of every later scenario Tuesday. A handful of half-booked days among
// twenty-six moves a median not at all, and a scenario never rewrites a day it did not finish.
func (p *Pipeline) StartScenario(ctx context.Context, fail bool, speed float64) (ScenarioState, error) {
	p.simMu.Lock()
	defer p.simMu.Unlock()
	s, err := p.simulator()
	if err != nil {
		return ScenarioState{}, err
	}
	p.mu.Lock()
	switch {
	case p.scn != nil && !p.scn.ended:
		p.mu.Unlock()
		return ScenarioState{}, ErrScenarioRunning
	case p.init.run != nil:
		p.mu.Unlock()
		return ScenarioState{}, ErrInitRunning
	}
	store, gen, ready := p.store, p.generation, p.initReadyLocked()
	p.mu.Unlock()
	if s.Stats().Running {
		return ScenarioState{}, ErrScenarioSimulating
	}
	sstore, ok1 := p.initStore()
	scnStore, ok2 := p.scenarioStore()
	ss, ok3 := store.(sim.ScenarioStore)
	if !ok1 || !ok2 || !ok3 {
		return ScenarioState{}, ErrScenarioUnavailable
	}
	if !ready {
		return ScenarioState{}, ErrInitNotReady
	}

	// The claim is made on a context a stop can cancel, and the booking runs on it too.
	cctx, abandon := context.WithCancel(context.WithoutCancel(ctx))
	p.mu.Lock()
	p.starting = abandon
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.starting = nil
		p.mu.Unlock()
		abandon()
	}()

	irec, err := sstore.InitRecord(cctx)
	if err != nil {
		return ScenarioState{}, p.scenarioStateDown(cctx)
	}
	if !irec.Usable(gen) || irec.Status != simstate.InitDone {
		return ScenarioState{}, ErrScenarioNoHistory
	}
	from0, err := time.Parse(time.DateOnly, irec.Start)
	if err != nil {
		return ScenarioState{}, ErrScenarioNoHistory
	}
	speed = min(max(speedOrDefault(speed), sim.MinScenarioSpeed), sim.MaxScenarioSpeed)
	// A record that says running with no run here is stale (a task that ended, or a reply that was
	// lost): starts are serialised by simMu, so it is taken over, as the simulator's is. The record can
	// also be that of a run that has just ended and is writing its end: losing the write to that is not
	// another run, so the record is read once more before the answer is "already running".
	var (
		day  time.Time
		next simstate.ScenarioRecord
	)
	for attempt := 0; ; attempt++ {
		srec, err := scnStore.ScenarioRecord(cctx)
		if err != nil {
			return ScenarioState{}, p.scenarioStateDown(cctx)
		}
		p.scenarioStage("claim-read")
		from := from0
		if prev, err := time.Parse(time.DateOnly, srec.Day); err == nil && srec.Usable(gen) && !prev.Before(from) {
			from = prev.AddDate(0, 0, 1)
		}
		day = firstTuesday(from)
		next = simstate.ScenarioRecord{Status: simstate.ScenarioRunning, Generation: gen, Run: newRunID(), Day: day.Format(time.DateOnly), Fail: fail, Speed: speed}
		won, err := scnStore.SetScenario(cctx, srec, next)
		if cctx.Err() != nil {
			p.releaseScenario(scnStore, next)
			return ScenarioState{}, ErrStartCancelled
		}
		if err != nil {
			return ScenarioState{}, p.scenarioStateDown(cctx)
		}
		if won {
			break
		}
		if attempt == 1 {
			return ScenarioState{}, ErrScenarioRunning
		}
	}

	// The check loop's context exists before the run does, so a run that ends at once can cancel it.
	lctx, lcancel := context.WithCancel(context.Background())
	sr := &scnRun{rec: next, endOnce: make(chan struct{}), loop: lcancel, loopDone: make(chan struct{})}
	bctx, bcancel := context.WithTimeout(cctx, scenarioBookTimeout)
	run, err := sim.StartScenario(bctx, ss, p.log, sim.ScenarioConfig{
		Day: day, Fail: fail, Speed: speed, Seed: p.initSeed(), Now: p.wall,
		OnEnd: func(finished bool, err error) { p.scenarioEnded(sr, scnStore, finished, err) },
		OnPanic: func(v any, stack []byte) {
			// The value can hold anything the database handed it: the process log only.
			p.private().Error("The scenario panicked", "panic", fmt.Sprint(v), "stack", string(stack))
		},
	})
	bcancel()
	if err != nil {
		lcancel()
		p.releaseScenario(scnStore, next)
		switch {
		case cctx.Err() != nil, errors.Is(err, sim.ErrScenarioStopped):
			return ScenarioState{}, ErrStartCancelled
		case errors.Is(err, sim.ErrScenarioNoRoom):
			return ScenarioState{}, err
		}
		p.logScenarioFailure("The scenario's day could not be booked", err)
		return ScenarioState{}, ErrScenarioDatabase
	}
	sr.run = run
	// The clock began after the booking, so the record's start is written now. It only informs.
	started := next
	started.StartedMs = run.Start().UnixMilli()
	if ok, err := scnStore.SetScenario(cctx, next, started); err == nil && ok {
		next = started
	}
	p.scenarioStage("booked")
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		lcancel()
		close(sr.loopDone)
		run.Stop()
		return ScenarioState{}, ErrClosed
	}
	// A stop that came during the last step looked for a run before this one was installed, found none,
	// and (the lock being held by this start) may have given up waiting for it: it cancelled this start's
	// context, so look at that under the lock that installs the run, and install nothing. The run's
	// own end handler gives the claim back.
	if cctx.Err() != nil {
		p.mu.Unlock()
		lcancel()
		close(sr.loopDone)
		run.Stop()
		return ScenarioState{}, ErrStartCancelled
	}
	sr.rec = next
	p.scn = sr
	p.mu.Unlock()
	go p.anomalyLoop(lctx, sr)
	p.log.Info("Scenario started", "day", day.Format(time.DateOnly), "fail", fail, "speed", speed)
	p.emitScenario(EventScenario, nil)
	return p.ScenarioState(), nil
}

// scenarioStage is a test's way to stop a call at a point; nil in the running program.
func (p *Pipeline) scenarioStage(stage string) {
	p.mu.Lock()
	fn := p.scnHook
	p.mu.Unlock()
	if fn != nil {
		fn(stage)
	}
}

// ErrScenarioDatabase is returned when the scenario's day could not be booked.
var ErrScenarioDatabase = errors.New("the scenario was not started: the clinic's database did not answer")

func speedOrDefault(s float64) float64 {
	if s == 0 {
		return sim.DefaultScenarioSpeed
	}
	return s
}

func (p *Pipeline) scenarioStateDown(ctx context.Context) error {
	if ctx.Err() != nil {
		return ErrStartCancelled
	}
	p.log.Warn("The simulation state table did not answer")
	return ErrScenarioStateUnavailable
}

// logScenarioFailure logs a failure the way the load's is: the activity log gets only what the UI
// would, with a MySQL error's number, and the process log gets the cause.
func (p *Pipeline) logScenarioFailure(msg string, err error) {
	attrs := []any{}
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		attrs = append(attrs, "mysql_error", me.Number)
	}
	p.log.Warn(msg, attrs...)
	p.private().Warn(msg, append(attrs, "error", err)...)
}

// releaseScenario gives back a claim the run never used: the record goes to stopped, keeping the day.
func (p *Pipeline) releaseScenario(store simstate.ScenarioStore, claimed simstate.ScenarioRecord) {
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	back := claimed
	back.Status = simstate.ScenarioStopped
	_, _ = store.SetScenario(ctx, claimed, back)
}

// scenarioEnded handles a run's end, from the run's own goroutine, once: it stops the check loop,
// records that nothing plays, and tells the browser.
func (p *Pipeline) scenarioEnded(sr *scnRun, store simstate.ScenarioStore, finished bool, err error) {
	p.mu.Lock()
	if sr.ended {
		p.mu.Unlock()
		return
	}
	if err == nil && sr.loopPanicked {
		err = sim.ErrScenarioPanicked
	}
	sr.ended, sr.finished, sr.failed = true, finished, err != nil
	rec, loop := sr.rec, sr.loop
	p.mu.Unlock()
	// Whatever happens below (a panic in the store or in the hook that tells the browser), the end is
	// handled once and anyone waiting on it is let go: a stop must not spend its budget on a handler that died.
	handled := false
	defer func() {
		if handled {
			return
		}
		p.mu.Lock()
		if sr.recErr == nil {
			sr.recErr = errEndNotRecorded
		}
		close(sr.endOnce)
		p.mu.Unlock()
	}()
	if loop != nil {
		loop()
	}
	if err != nil {
		p.logScenarioFailure(ScenarioFailedMessage, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	back := rec
	back.Status = simstate.ScenarioStopped
	_, werr := store.SetScenario(ctx, rec, back)
	cancel()
	if werr != nil {
		p.log.Warn("The simulation state table did not take the end of the scenario")
	}
	p.mu.Lock()
	sr.recErr = werr
	close(sr.endOnce)
	handled = true
	p.mu.Unlock()
	p.emitScenario(EventScenario, nil)
}

// errEndNotRecorded is what a scenario's end handler leaves when it died before it could say.
var errEndNotRecorded = errors.New("the end of the scenario was not recorded")

// retryEndRecord tries once more to write the end of a run whose first write failed, and forgets the failure
// if the record is (now) not running that run. It reports whether the state is recorded.
func (p *Pipeline) retryEndRecord(sr *scnRun) (ok bool) {
	store, has := p.scenarioStore()
	if !has {
		return false
	}
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	cur, err := store.ScenarioRecord(ctx)
	if err != nil {
		return false
	}
	p.mu.Lock()
	mine := sr.rec
	p.mu.Unlock()
	if cur.Run == mine.Run && cur.Status == simstate.ScenarioRunning {
		back := cur
		back.Status = simstate.ScenarioStopped
		if won, err := store.SetScenario(ctx, cur, back); err != nil || !won {
			return false
		}
	}
	p.mu.Lock()
	sr.recErr = nil
	p.mu.Unlock()
	return true
}

// stopScenario stops a scenario and waits at most wait in all for it to wind down (one deadline for the
// run's stop and for the check loop's end, not one each), and reports whether one was running. When it
// was, the error is ErrStateNotRecorded unless the run's end was handled and its write to the state
// table succeeded: a stop that outran the wait has stopped the run, but nobody saw the record change.
func (p *Pipeline) stopScenario(wait time.Duration) (was bool, err error) {
	p.mu.Lock()
	sr := p.scn
	if sr == nil || sr.run == nil {
		p.mu.Unlock()
		return false, nil
	}
	ended := sr.ended
	p.mu.Unlock()
	// A run that ended on its own may still be writing its end to the state table: a stop that comes then
	// is no stop of anything, but it must not say the state is recorded before it is.
	if !ended {
		go sr.run.Stop() // cancels the run and waits for its end handler, which records the stop and cancels the loop
	}
	recorded := func() bool {
		select {
		case <-sr.endOnce:
			return true
		default:
			return false
		}
	}
	// Looked at before the clock is: a stop that has worked is not a failure because its budget was spent.
	if !recorded() {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		select {
		case <-sr.endOnce:
		case <-ctx.Done():
		}
		if !ended {
			// The loop ends with the query it is in; it only matters that it was told to, so it gets what is left.
			select {
			case <-sr.loopDone:
			case <-ctx.Done():
			}
		}
	}
	if !recorded() {
		return !ended, ErrStateNotRecorded
	}
	p.mu.Lock()
	failed := sr.recErr != nil
	p.mu.Unlock()
	// The end's own write failed: once more, so a table that has come back is not blamed for ever.
	if failed && !p.retryEndRecord(sr) {
		return !ended, ErrStateNotRecorded
	}
	return !ended, nil
}

// SetScenarioFail turns the demo practice's failure at 08:00 on or off, for everyone. It is recorded
// in the state item first, and can change until the scenario clock reaches 08:00 (sim.ErrScenarioTooLate).
func (p *Pipeline) SetScenarioFail(ctx context.Context, fail bool) (ScenarioState, error) {
	p.mu.Lock()
	sr := p.scn
	if sr == nil || sr.ended {
		p.mu.Unlock()
		return ScenarioState{}, ErrNoScenario
	}
	p.mu.Unlock()
	scnStore, ok := p.scenarioStore()
	if !ok {
		return ScenarioState{}, ErrScenarioUnavailable
	}
	// The record, the run and the process's copy of the record must end up agreeing, and the store's
	// condition does not look at the toggle (only at the run), so two presses at once could write in one
	// order and set the run in the other. One at a time, each reading the record as the one before left it.
	sr.failMu.Lock()
	defer sr.failMu.Unlock()
	p.mu.Lock()
	if sr.ended {
		p.mu.Unlock()
		return ScenarioState{}, ErrNoScenario
	}
	rec := sr.rec
	p.mu.Unlock()
	if sr.run.Stats().Locked {
		return ScenarioState{}, sim.ErrScenarioTooLate
	}
	next := rec
	next.Fail = fail
	won, err := scnStore.SetScenario(ctx, rec, next)
	switch {
	case err != nil:
		return ScenarioState{}, p.scenarioStateDown(ctx)
	case !won:
		return ScenarioState{}, ErrNoScenario
	}
	p.mu.Lock()
	sr.rec = next
	p.mu.Unlock()
	p.scenarioStage("fail-recorded")
	if err := sr.run.SetFail(fail); err != nil {
		// If the put-back itself fails the record keeps a toggle the run did not take. That is harmless: the
		// clock is past 08:00, where the run locks the toggle and plays from its own copy, so the record's
		// Fail only informs (and the end handler writes the record as the process knows it).
		// The clock passed 08:00 between the look and the change: put the record back, to what it was
		// when this call began (nothing else wrote it meanwhile), whatever became of the caller's context.
		bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
		defer cancel()
		if ok, _ := scnStore.SetScenario(bctx, next, rec); ok {
			p.mu.Lock()
			sr.rec = rec
			p.mu.Unlock()
		}
		return ScenarioState{}, err
	}
	p.log.Info("The scenario's failure was changed", "fail", fail)
	p.emitScenario(EventScenario, nil)
	return p.ScenarioState(), nil
}

// anomalyLoop is the one check loop of a scenario: it checks, waits AnomalyEvery from the end of the
// check, and checks again, until the scenario ends. Browsers never poll the query.
func (p *Pipeline) anomalyLoop(ctx context.Context, sr *scnRun) {
	defer close(sr.loopDone)
	// A panic in a check ends the scenario as a failure, as one in the run does: the loop is part of it,
	// and a scenario with no check is not worth playing. The cause and stack are for the process log.
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		p.private().Error("The scenario's check loop panicked", "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
		p.log.Error("The scenario's check failed", "reason", "internal error")
		// End the run first and wait for it: its end handler (not this goroutine) marks the scenario ended,
		// as failed, once the run has stopped writing, so nothing is admitted while it still does.
		p.mu.Lock()
		sr.loopPanicked = true
		p.mu.Unlock()
		sr.run.Stop()
		// If the run had already ended by itself the end handler has run without knowing of the panic.
		p.mu.Lock()
		changed := !sr.failed
		sr.failed, sr.finished = true, false
		p.mu.Unlock()
		if changed {
			p.emitScenario(EventScenario, nil)
		}
	}()
	every := AnomalyEvery
	t := time.NewTimer(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		cctx, cancel := context.WithTimeout(ctx, anomalyTimeout)
		_, err := p.runCheck(cctx, sr)
		cancel()
		switch {
		case err == nil || ctx.Err() != nil:
		case errors.Is(err, ErrQueryBusy):
			p.log.Debug("A scheduled check was skipped because a query of the DuckDB page is running")
		default:
			p.log.Debug("A scheduled check did not complete")
		}
		t.Reset(every)
	}
}

// CheckAnomaly is what "Check now" calls: the cached result if it is under a few seconds old, else a
// fresh check, shared with a check already running so that viewers cannot pile up behind the one query
// (ErrQueryBusy is only for a query of the DuckDB page).
func (p *Pipeline) CheckAnomaly(ctx context.Context) (anomaly.Report, error) {
	p.mu.Lock()
	sr := p.scn
	if sr == nil || sr.ended {
		p.mu.Unlock()
		return anomaly.Report{}, ErrNoScenario
	}
	if sr.report != nil {
		age := p.wall().Sub(sr.reportAt)
		switch {
		case sr.report.Status != "error" && age < anomalyFresh:
			r := *sr.report
			p.mu.Unlock()
			return r, nil
		case sr.report.Status == "error" && age < anomalyBackoff:
			// The tables did not answer a moment ago: say so again without another scan.
			r := *sr.report
			p.mu.Unlock()
			return r, ErrCheckFailed
		}
	}
	p.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, anomalyTimeout)
	defer cancel()
	return p.runCheck(cctx, sr)
}

// runCheck runs one check, or joins the one in flight, and keeps and announces the result. The flight
// is given up by a deferred function, so a check that panics cannot leave later ones waiting on it.
func (p *Pipeline) runCheck(ctx context.Context, sr *scnRun) (anomaly.Report, error) {
	for {
		p.mu.Lock()
		f := sr.flight
		if f == nil {
			break // the lock is held: this call leads
		}
		p.mu.Unlock()
		select {
		case <-f.done:
			// The one that led was cut short (its own context ended, which says nothing about this one's):
			// ask again, as leader or as a joiner of the next.
			if errors.Is(f.err, ErrCheckCancelled) && ctx.Err() == nil {
				continue
			}
			return f.rep, f.err
		case <-ctx.Done():
			return anomaly.Report{}, checkContextErr(ctx)
		}
	}
	f := &checkFlight{done: make(chan struct{})}
	sr.flight = f
	p.mu.Unlock()

	completed := false
	defer func() {
		p.mu.Lock()
		if !completed { // a panic is on its way: whoever joined gets the fixed failure
			f.rep, f.err = anomaly.Report{}, ErrCheckFailed
		}
		sr.flight = nil
		var out *anomaly.Report
		if completed && (f.err == nil || errors.Is(f.err, ErrCheckFailed)) {
			r := f.rep
			sr.report, sr.reportAt = &r, p.wall()
			out = &r
		}
		p.mu.Unlock()
		close(f.done)
		if out != nil && ctx.Err() == nil {
			p.emitScenario(EventAnomalyResult, out)
		}
	}()
	f.rep, f.err = p.doCheck(ctx, sr)
	completed = true
	return f.rep, f.err
}

// checkContextErr is what a check says when its own context ended: a fixed sentence either way. A
// context that ran out of time is a check that failed; one that was cancelled is a check that was stopped.
func checkContextErr(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ErrCheckFailed
	}
	return ErrCheckCancelled
}

// doCheck builds the report: it asks the tables, as of the scenario clock less Tableflow's lag, and adds
// what the scenario knows. A failed query gives an error report and ErrCheckFailed.
func (p *Pipeline) doCheck(ctx context.Context, sr *scnRun) (anomaly.Report, error) {
	wall := p.wall()
	params := anomaly.Params{Day: sr.run.Day(), AsOf: sr.run.ClockAt(wall.Add(-TableflowLag))}
	if wall.Sub(sr.run.Start()) < scenarioWarmup {
		rep := anomaly.Report{Status: "waiting", Message: "Waiting for Tableflow to deliver today's appointments, which takes about three minutes.",
			Day: params.Day.Format(time.DateOnly), AsOf: params.AsOf, Practices: []anomaly.Practice{}, SQL: anomaly.SQL(params),
			Threshold: anomaly.Threshold, MinBlock: anomaly.MinBlock, BaselineWeeks: anomaly.Weeks, HorizonMinutes: int(anomaly.Horizon.Minutes())}
		p.decorate(sr, &rep, wall)
		return rep, nil
	}
	p.mu.Lock()
	info := p.QueryInfoLocked()
	p.mu.Unlock()
	if info.Catalog == "" || info.Namespace == "" {
		return anomaly.Report{}, ErrNotReady
	}
	sql := anomaly.Render(anomaly.SQL(params), func(table string) string {
		return quoteIdent(info.Catalog) + "." + quoteName(info.Namespace) + "." + table
	})
	res, err := p.Query(ctx, sql)
	if err != nil {
		switch {
		case errors.Is(err, ErrQueryBusy), errors.Is(err, ErrNotReady), errors.Is(err, ErrClosed):
			return anomaly.Report{}, err
		case ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded):
			// Cut short by the end of the scenario or of the server, not by the tables.
			return anomaly.Report{}, ErrCheckCancelled
		}
		// What is left is a query that failed or outran its time limit: a failed check like any other. (An
		// abandoned DuckDB query goes on running in the container until its own limit.)
		// What DuckDB says can name the catalog, and the activity log is shown to everyone.
		p.private().Warn("The check could not run", "error", err)
		p.log.Warn("The check could not read the tables")
		rep := anomaly.Report{Status: "error", Message: CheckFailedMessage, Day: params.Day.Format(time.DateOnly), AsOf: params.AsOf,
			Practices: []anomaly.Practice{}, SQL: anomaly.SQL(params), Threshold: anomaly.Threshold, MinBlock: anomaly.MinBlock,
			BaselineWeeks: anomaly.Weeks, HorizonMinutes: int(anomaly.Horizon.Minutes())}
		p.decorate(sr, &rep, wall)
		return rep, ErrCheckFailed
	}
	rep, err := anomaly.Parse(res, params)
	if err != nil {
		p.private().Warn("The check's result was not understood", "error", err)
		p.log.Warn("The check's result was not understood")
		rep = anomaly.Report{Status: "error", Message: CheckFailedMessage, Day: params.Day.Format(time.DateOnly), AsOf: params.AsOf,
			Practices: []anomaly.Practice{}, SQL: anomaly.SQL(params), Threshold: anomaly.Threshold, MinBlock: anomaly.MinBlock,
			BaselineWeeks: anomaly.Weeks, HorizonMinutes: int(anomaly.Horizon.Minutes())}
		p.decorate(sr, &rep, wall)
		return rep, ErrCheckFailed
	}
	// A Tableflow commit that delivered only part of the day would be judged on a thin n, and a block that
	// has not all arrived looks like one that did not confirm: the day is judged once it is (nearly) all
	// there. The scenario booked every appointment before its clock began and cancelled none, so it knows
	// how many to expect.
	if want := sr.run.Stats().Appointments; rep.Status == "ok" && want > 0 {
		got := 0
		for _, pr := range rep.Practices {
			for _, b := range pr.Blocks {
				got += b.Appointments
			}
		}
		if float64(got) < scenarioCommitShare*float64(want) {
			rep.Status, rep.Flagged, rep.Practices = "waiting", 0, []anomaly.Practice{}
			rep.Message = fmt.Sprintf("Tableflow has delivered %d of today's %d appointments so far. The check waits for the rest.", got, want)
		}
	}
	p.decorate(sr, &rep, wall)
	return rep, nil
}

// scenarioCommitShare is how much of the day's appointments the tables must hold before the check judges
// the day. Below it the answer is "waiting", as in the warm-up.
const scenarioCommitShare = 0.9

var plainIdent = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// quoteName writes a schema name as a quoted DuckDB identifier, with any double quote inside doubled so that
// no name can end the identifier early (the namespace is a Kafka cluster id, `lkc-…`, which needs the quotes).
func quoteName(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// quoteIdent writes a catalog name as it is when it is a plain word, and quoted (and escaped) when it is not.
func quoteIdent(name string) string {
	if plainIdent.MatchString(name) {
		return name
	}
	return quoteName(name)
}

// decorate adds what the page needs beside the query's rows: the clocks, the freshness note, when the
// failure began, and the live check set against an hourly one.
func (p *Pipeline) decorate(sr *scnRun, rep *anomaly.Report, wall time.Time) {
	clock := sr.run.ClockAt(wall)
	rep.CheckedAt, rep.Clock = wall, clock
	lag := clock.Sub(rep.AsOf)
	rep.LagMinutes = int(lag.Round(time.Minute).Minutes())
	rep.Freshness = fmt.Sprintf("Tableflow commits a row about %d minutes after MySQL, which is %d minutes on the scenario's clock at this speed, so this reads the clinic as of %s and not %s.",
		int(TableflowLag.Minutes()), rep.LagMinutes, rep.AsOf.Format("15:04"), clock.Format("15:04"))
	if st := sr.run.Stats(); st.Fail {
		began := sr.run.Day().Add(sim.ScenarioFailClock)
		if !clock.Before(began) {
			since := int(clock.Sub(began).Minutes())
			rep.FailureBeganAt, rep.SinceFailureMinutes = &began, &since
		}
	}
	rep.Contrast.HourlyNextAt = clock.Truncate(time.Hour).Add(time.Hour)
	p.mu.Lock()
	defer p.mu.Unlock()
	if rep.Status == "ok" && rep.Flagged > 0 && sr.first == nil {
		sr.first = &firstFlag{clock: clock, asOf: rep.AsOf}
	}
	if f := sr.first; f != nil {
		live, asOf := f.clock, f.asOf
		rep.Contrast.LiveFlaggedAt, rep.Contrast.LiveAsOf = &live, &asOf
		hourly := asOf.Truncate(time.Hour)
		if hourly.Before(asOf) {
			hourly = hourly.Add(time.Hour)
		}
		gap := int(hourly.Sub(live).Minutes())
		rep.Contrast.HourlyFlaggedAt, rep.Contrast.GapMinutes = &hourly, &gap
	}
}
