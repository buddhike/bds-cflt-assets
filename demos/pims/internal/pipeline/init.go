package pipeline

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/go-sql-driver/mysql"

	"pims/internal/history"
	"pims/internal/simstate"
)

// Errors of the Initialise step. Their texts are fixed and reach the browser as they are.
var (
	// ErrInitialised is the answer to an Initialise after the history was loaded.
	ErrInitialised = errors.New("already initialised: the history is loaded")
	// ErrInitRunning is the answer to an Initialise while the history is loading.
	ErrInitRunning = errors.New("the history is already loading")
	// ErrInitNotReady is the answer to an Initialise before setup has registered Debezium and enabled Tableflow.
	ErrInitNotReady = errors.New("initialise is available once setup has finished")
	// ErrSimulationRunning is the answer to an Initialise while the simulator runs.
	ErrSimulationRunning = errors.New("stop the simulation before you initialise")
	// ErrInitUnfinished is the answer to a simulation start while a history was begun and not finished.
	ErrInitUnfinished = errors.New("finish the history first: press Initialise to carry on loading it before you start a simulation")
	// ErrInitStateUnavailable is returned when the claim cannot be recorded. Nothing is loaded
	// that was not recorded. Fixed on purpose, as ErrStateUnavailable is: the cause names AWS resources.
	ErrInitStateUnavailable = errors.New("the history was not loaded: the simulation state table could not be reached")
)

// Messages of a load that did not finish. They are the only text of a failure that reaches the UI
// and the log panel: the cause goes to the process log only.
const (
	// InitFailedMessage is what a failed load says.
	InitFailedMessage = "The history could not be loaded. Press Initialise to carry on from where it stopped. If it keeps failing, restart the demo's task to begin with an empty database."
	// InitStoppedMessage is what a stopped load says.
	InitStoppedMessage = "The load was stopped. Press Initialise to carry on from where it stopped."
)

// Initialise statuses, as the UI sees them.
const (
	InitNotStarted = "not_started"
	InitLoading    = "loading"
	InitStopped    = "stopped"
	InitFailed     = "failed"
	InitDone       = "done"
)

// Event names of the load, which the server sends on to the browser.
const (
	EventInitProgress = "init:progress"
	EventInitDone     = "init:done"
	EventInitFailed   = "init:failed"
)

// InitState is where the Initialise step is, for the UI.
type InitState struct {
	Status string `json:"status"`
	// Ready is whether setup has finished, so the step may be started.
	Ready bool `json:"ready"`
	// Phase is "planning" or "loading" while a load runs.
	Phase  string `json:"phase,omitempty"`
	Rows   int64  `json:"rows"`
	Total  int64  `json:"total"`
	Month  int    `json:"month"`
	Months int    `json:"months"`
	// ElapsedMs is the time spent loading, over every run of it, and grows while one runs.
	ElapsedMs int64 `json:"elapsedMs"`
	// From and To are the first and last day of the history (2006-01-02), once it is known.
	From    string `json:"from,omitempty"`
	To      string `json:"to,omitempty"`
	Message string `json:"message,omitempty"`
}

// InitEvent is one thing the load tells the browser.
type InitEvent struct {
	Name  string
	State InitState
}

// initProgressEvery (a variable for tests) is how often progress is sent. A load writes thousands of rows a second.
var initProgressEvery = 400 * time.Millisecond

// initRecordTimeout bounds one write of the claim made on the way out, which nobody is waiting for.
const initRecordTimeout = 3 * time.Second

// initDBTimeout bounds the one read of the tables that a press makes while it holds the simulator's lock.
const initDBTimeout = 10 * time.Second

// initStopWait is how long a stop waits for a load to wind down. The load ends between two
// statements, which take milliseconds, so the wait is a margin; the control hook has 10 seconds.
const initStopWait = 3 * time.Second

// initRun is a load that is running in this process.
type initRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// initState is the Initialise step's state in this process: what the claim says, and a running
// load's progress. Guarded by Pipeline.mu.
type initState struct {
	rec     InitRecord
	run     *initRun
	baseMs  int64 // the time spent by the runs before this one
	failed  bool
	stopped bool
	prog    history.Progress
	began   time.Time // when the current run began, for the elapsed time
	sent    time.Time
}

// InitRecord is simstate's, under the name the pipeline's callers use.
type InitRecord = simstate.InitRecord

func (p *Pipeline) now() time.Time {
	if p.deps.Now != nil {
		return p.deps.Now()
	}
	return time.Now()
}

// SetInitHook sets where the load's events go. It is called from the load's goroutine and must
// not block. Call it before setup.
func (p *Pipeline) SetInitHook(fn func(InitEvent)) {
	p.mu.Lock()
	p.onInit = fn
	p.mu.Unlock()
}

func (p *Pipeline) initStore() (simstate.InitStore, bool) {
	s, ok := p.deps.SimState.(simstate.InitStore)
	return s, ok
}

// initReadyLocked reports whether setup has got as far as Debezium and Tableflow, which
// the history needs: the rows are for them to carry. The caller must hold p.mu.
func (p *Pipeline) initReadyLocked() bool {
	return p.sim != nil && !p.closed && p.steps[StepConnector].Status == StatusDone && p.steps[StepTableflow].Status == StatusDone
}

// loadInitRecord reads the claim once per task, when setup attaches the database. A record of an
// earlier task names a database that is gone and counts as none. One left "loading" by this
// task's own earlier process is a load that stopped.
func (p *Pipeline) loadInitRecord(ctx context.Context) {
	store, ok := p.initStore()
	if !ok {
		return
	}
	rec, err := store.InitRecord(ctx)
	if err != nil {
		p.log.Warn("Could not read whether the history was loaded")
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !rec.Usable(p.generation) {
		rec = InitRecord{}
	}
	p.init.rec = rec
}

// initStateLocked is the state as the UI sees it. The caller must hold p.mu.
func (p *Pipeline) initStateLocked() InitState {
	st := InitState{Ready: p.initReadyLocked(), Status: InitNotStarted, ElapsedMs: p.init.rec.ElapsedMs}
	rec := p.init.rec
	switch {
	case p.init.run != nil:
		st.Status = InitLoading
		st.Phase = p.init.prog.Phase
		st.Rows, st.Total, st.Month, st.Months = p.init.prog.Rows, p.init.prog.Total, p.init.prog.Month, p.init.prog.Months
		st.ElapsedMs = p.init.baseMs + time.Since(p.init.began).Milliseconds()
	case rec.Status == simstate.InitDone:
		st.Status = InitDone
		st.Rows, st.Total, st.Month, st.Months = rec.Rows, rec.Rows, rec.Months, rec.Months
	case rec.Status != "":
		// Loading with no load here, or stopped: either way it is unfinished.
		st.Status = InitStopped
		st.Rows, st.Month = rec.Rows, rec.Months
		st.Total, st.Months = p.init.prog.Total, p.init.prog.Months
		if p.init.failed {
			st.Status, st.Message = InitFailed, InitFailedMessage
		} else if p.init.stopped {
			st.Message = InitStoppedMessage
		}
	}
	if rec.Start != "" {
		if start, err := time.Parse(time.DateOnly, rec.Start); err == nil {
			last := start.AddDate(0, 0, -1)
			st.To = last.Format(time.DateOnly)
			st.From = last.AddDate(-p.historyYears(), 0, 1).Format(time.DateOnly)
		}
	}
	return st
}

// InitState returns where the Initialise step is.
func (p *Pipeline) InitState() InitState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.initStateLocked()
}

func (p *Pipeline) emitInit(name string) {
	p.mu.Lock()
	fn, st := p.onInit, p.initStateLocked()
	p.mu.Unlock()
	if fn != nil {
		fn(InitEvent{Name: name, State: st})
	}
}

// checkHistoryFinished refuses a simulation start while the claim is usable here and not done: a
// load that is stopped, failed or cut off by a restart is part written, and the simulator's numbers
// would meet the rest of it. The claim is read from the store, not from memory, so a read that
// failed at setup cannot let one through; a store that cannot be read fails the start closed.
func (p *Pipeline) checkHistoryFinished(ctx context.Context) error {
	store, ok := p.initStore()
	if !ok {
		return nil
	}
	rec, err := store.InitRecord(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ErrStartCancelled
		}
		return p.stateDown()
	}
	p.mu.Lock()
	gen := p.generation
	p.mu.Unlock()
	if rec.Usable(gen) && rec.Status != simstate.InitDone {
		return ErrInitUnfinished
	}
	return nil
}

// initActive reports whether a load runs here. Guarded by simMu by whoever decides on it.
func (p *Pipeline) initActive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.init.run != nil
}

// StartInit claims the Initialise step and starts loading the history in the background. It is
// what a person's press of Initialise calls, and nothing else does.
//
// The claim is written first, to the instance's DynamoDB item, as one conditional write (an
// absent record, or the one the call read, becomes "loading"): of two presses at once one wins and
// the other is told (ErrInitRunning or ErrInitialised), and a load that finished is never run
// again. A load that was stopped, failed, or was cut off by a restart of this server is
// resumed from the last month it finished, with the same seed and the same start date. A record of
// an earlier task is ignored: its database is gone.
//
// It takes simMu, as StartSimulation does, so a load and a simulation never run together: the
// simulator numbers medical records from the highest there is, and would meet the history's.
func (p *Pipeline) StartInit(ctx context.Context) error {
	p.simMu.Lock()
	defer p.simMu.Unlock()
	p.initStage("locked")
	s, err := p.simulator()
	if err != nil {
		return err
	}
	store, ok := p.initStore()
	if !ok {
		return ErrInitStateUnavailable
	}
	p.mu.Lock()
	ready, running, sink, gen := p.initReadyLocked(), p.init.run != nil, p.sink, p.generation
	p.mu.Unlock()
	switch {
	case running:
		return ErrInitRunning
	case !ready || sink == nil:
		return ErrInitNotReady
	case s.Stats().Running:
		return ErrSimulationRunning
	case p.scenarioActive():
		return ErrScenarioActive
	}
	// The claim is made on a context a stop can cancel.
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

	rec, err := store.InitRecord(cctx)
	if err != nil {
		return p.initStateDown(cctx)
	}
	fresh := !rec.Usable(gen) // no usable claim: a stop that undoes this one leaves none, not an empty history
	next := InitRecord{Status: simstate.InitLoading, Generation: gen, Start: rec.Start, Seed: rec.Seed, Months: rec.Months, Rows: rec.Rows, ElapsedMs: rec.ElapsedMs, Run: newRunID()}
	switch {
	case rec.Usable(gen) && rec.Status == simstate.InitDone:
		p.remember(rec)
		return ErrInitialised
	case rec.Usable(gen):
		// Stopped, or loading in a process that is gone: resume it.
	default:
		// None, or the record of another task: start. The start date is the day the simulator
		// would start now, or the day of the first row already in the tables (the seed's), if
		// that is earlier, so the history never meets a row that is there.
		qctx, qcancel := context.WithTimeout(cctx, initDBTimeout)
		earliest, err := sink.Earliest(qctx)
		qcancel()
		if err != nil {
			if cctx.Err() != nil {
				return ErrStartCancelled
			}
			// The activity log is shown to everyone who opens the demo, and the database's message can
			// quote what it was given: it gets the error's number, and the cause goes to the process log.
			attrs := []any{}
			var me *mysql.MySQLError
			if errors.As(err, &me) {
				attrs = append(attrs, "mysql_error", me.Number)
			}
			p.log.Warn("Could not read the tables before the history was loaded", attrs...)
			p.private().Warn("Could not read the tables before the history was loaded", append(attrs, "error", err)...)
			return ErrInitDatabase
		}
		start := midnight(p.now().UTC())
		if !earliest.IsZero() && midnight(earliest).Before(start) {
			start = midnight(earliest)
		}
		next = InitRecord{Status: simstate.InitLoading, Generation: gen, Start: start.Format(time.DateOnly), Seed: p.initSeed(), Run: next.Run}
	}
	won, err := store.SetInit(cctx, rec, next)
	switch {
	case cctx.Err() != nil:
		p.releaseInit(next, fresh)
		return ErrStartCancelled
	case err != nil:
		return p.initStateDown(cctx)
	case !won:
		// Someone else moved the claim between the read and the write: say what it is now.
		if now, err := store.InitRecord(cctx); err == nil && now.Usable(gen) && now.Status == simstate.InitDone {
			p.remember(now)
			return ErrInitialised
		}
		return ErrInitRunning
	}
	runCtx, cancel := context.WithCancel(context.Background())
	run := &initRun{cancel: cancel, done: make(chan struct{})}
	p.initStage("claimed")
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		cancel()
		p.releaseInit(next, fresh)
		return ErrClosed
	}
	// A stop that came after the claim was written, and looked for a load before this one was
	// installed, found none: it cancelled this start's context, so look at that under the same
	// lock that installs the load, and begin nothing.
	if cctx.Err() != nil {
		p.mu.Unlock()
		cancel()
		p.releaseInit(next, fresh)
		return ErrStartCancelled
	}
	p.init.rec, p.init.run = next, run
	p.init.failed, p.init.stopped = false, false
	p.init.prog = history.Progress{Phase: history.PhasePlanning, Rows: next.Rows, Month: next.Months}
	p.init.began, p.init.sent, p.init.baseMs = time.Now(), time.Time{}, next.ElapsedMs
	p.mu.Unlock()
	p.log.Info("Loading the history started", "from_month", next.Months, "start", next.Start)
	p.emitInit(EventInitProgress)
	go p.loadHistory(runCtx, run, store, sink, next)
	return nil
}

// initStage is a test's way to stop the start at a point; nil in the running program.
func (p *Pipeline) initStage(stage string) {
	if p.initHook != nil {
		p.initHook(stage)
	}
}

// newRunID names a load, for the claim's owner token.
func newRunID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// ErrInitDatabase is returned when the clinic's database did not answer before the load began.
var ErrInitDatabase = errors.New("the history was not loaded: the clinic's database did not answer")

func midnight(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// initSeed is the seed the history is generated from: the simulator's, so one demo has one seed.
func (p *Pipeline) initSeed() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seedValue
}

func (p *Pipeline) remember(rec InitRecord) {
	p.mu.Lock()
	p.init.rec = rec
	p.mu.Unlock()
}

// rememberFor is remember for a load's own goroutine: it changes what the process knows only while
// that load is the one installed, so a goroutine that outlived its place cannot rewrite the next one's.
func (p *Pipeline) rememberFor(run *initRun, rec InitRecord) {
	p.mu.Lock()
	if p.init.run == run {
		p.init.rec = rec
	}
	p.mu.Unlock()
}

// initStateDown reports that the state table did not answer, or that a stop ended the start.
func (p *Pipeline) initStateDown(ctx context.Context) error {
	if ctx.Err() != nil {
		return ErrStartCancelled
	}
	p.log.Warn("The simulation state table did not answer")
	return ErrInitStateUnavailable
}

// releaseInit gives back a claim a stop cancelled the start of: the load never began, so nothing was
// written. A claim that resumed an unfinished load goes back to stopped, where it was resumable; a fresh
// one (there was no usable claim) goes back to none, because a stopped record with no months written
// would refuse the simulator (ErrInitUnfinished) for a history that does not exist. What the process
// remembers follows what the store was left with.
func (p *Pipeline) releaseInit(claimed InitRecord, fresh bool) {
	store, ok := p.initStore()
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), initRecordTimeout)
	defer cancel()
	back := claimed
	back.Status = simstate.InitStopped
	if fresh {
		back = InitRecord{}
	}
	if won, err := store.SetInit(ctx, claimed, back); err == nil && won {
		p.mu.Lock()
		if p.init.run == nil { // a load installed since is the newer word
			p.init.rec = back
		}
		p.mu.Unlock()
	}
}

// loadHistory is the load. It runs until it is done, stopped or has failed, and then writes the
// claim to say which, and tells the browser.
func (p *Pipeline) loadHistory(ctx context.Context, run *initRun, store simstate.InitStore, sink history.Sink, rec InitRecord) {
	defer close(run.done)
	start, _ := time.Parse(time.DateOnly, rec.Start)
	cfg := history.Config{Seed: rec.Seed, SimStart: start}
	if p.deps.HistoryScale != nil {
		p.deps.HistoryScale(&cfg)
	}
	base := rec.ElapsedMs
	began := time.Now()
	elapsed := func() int64 { return base + time.Since(began).Milliseconds() }

	cur := rec
	set := func(next InitRecord) bool {
		ctx, cancel := context.WithTimeout(context.Background(), initRecordTimeout)
		defer cancel()
		won, err := store.SetInit(ctx, cur, next)
		if err != nil || !won {
			return false
		}
		cur = next
		p.rememberFor(run, next)
		return true
	}

	// A panic in the load (a bug in the generator or the sink) must not take the process down, nor leave
	// the run installed for ever with a claim that says loading: it ends the load as a failure.
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		// A panic after the load was recorded as done (in a hook that tells the browser, say) is no
		// failure of the load: the history is there, and the record must not be taken back to stopped.
		wasDone := cur.Status == simstate.InitDone
		final := cur
		if !wasDone {
			final.Status = simstate.InitStopped
			final.ElapsedMs = elapsed()
			if !set(final) {
				p.rememberFor(run, final)
			}
		}
		p.mu.Lock()
		if p.init.run == run {
			p.init.run = nil
			p.init.failed, p.init.stopped = !wasDone, false
		}
		p.mu.Unlock()
		// The panic's value can hold anything the generator or the database handed it.
		p.log.Error("Loading the history failed", "months_written", final.Months, "reason", "internal error")
		p.private().Error("Loading the history panicked", "months_written", final.Months, "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
		p.emitInit(EventInitFailed)
	}()

	plan, err := history.Run(ctx, history.Options{
		Config: cfg, Sink: sink, DoneMonths: rec.Months,
		OnProgress: func(pr history.Progress) {
			p.mu.Lock()
			p.init.prog = pr
			due := time.Since(p.init.sent) >= initProgressEvery || pr.Rows == pr.Total
			if due {
				p.init.sent = time.Now()
			}
			p.mu.Unlock()
			if due {
				p.emitInit(EventInitProgress)
			}
		},
		OnMonth: func(ctx context.Context, months int, rows int64) error {
			next := cur
			next.Months, next.Rows, next.ElapsedMs = months, rows, elapsed()
			cctx, cancel := context.WithTimeout(ctx, initRecordTimeout)
			defer cancel()
			won, err := store.SetInit(cctx, cur, next)
			if err != nil || !won {
				// The claim could not be written: carry on and the next month's resume would
				// redo this one, which is harmless, but a claim someone else has changed is not ours.
				if err == nil {
					return errInitClaimLost
				}
				return errInitClaimUnwritten
			}
			cur = next
			p.rememberFor(run, next)
			return nil
		},
	})

	final := cur
	final.ElapsedMs = elapsed()
	var failed bool
	switch {
	case err == nil:
		final.Status, final.Months, final.Rows = simstate.InitDone, len(plan.MonthRows), plan.Total
	default:
		final.Status = simstate.InitStopped
		failed = ctx.Err() == nil
		if errors.Is(err, history.ErrShortfall) {
			// Every month was written and the tables are still short. A press that resumed from the
			// last month would only count again; starting over rewrites the lot, which fills a gap
			// a transient failure left and changes nothing else.
			final.Months, final.Rows = 0, 0
		}
	}
	// The run stays installed until the final write is made (or has lost): a press, a start of the
	// simulator and a stop all see a load that is still ending, and a load that ended cannot be
	// followed by another whose record this one then overwrites.
	if !set(final) {
		p.rememberFor(run, final) // the claim is not what it was (or could not be written): this process still knows
		p.log.Warn("Could not record how the history load ended")
	}
	p.mu.Lock()
	if p.init.run == run {
		p.init.run = nil
		p.init.failed, p.init.stopped = failed, !failed && err != nil
		if err == nil {
			p.init.prog = history.Progress{Phase: history.PhaseLoading, Rows: plan.Total, Total: plan.Total, Month: len(plan.MonthRows), Months: len(plan.MonthRows)}
		}
	}
	p.mu.Unlock()
	switch {
	case err == nil:
		p.log.Info("Loading the history finished", "rows", plan.Total, "elapsed_ms", final.ElapsedMs)
		p.emitInit(EventInitDone)
	case failed:
		p.logInitFailure(err, final.Months)
		p.emitInit(EventInitFailed)
	default:
		p.log.Info("Loading the history was stopped", "months_written", final.Months)
		p.emitInit(EventInitFailed)
	}
}

var (
	errInitClaimLost      = errors.New("the claim on the history load was lost")
	errInitClaimUnwritten = errors.New("the claim on the history load could not be written")
)

// logInitFailure logs why a load failed without the text of the error: that can be an AWS error,
// or the database's, which can quote a value. It logs the step and the database's error number.
func (p *Pipeline) logInitFailure(err error, months int) {
	attrs := []any{"months_written", months}
	var me *mysql.MySQLError
	switch {
	case errors.As(err, &me):
		attrs = append(attrs, "mysql_error", me.Number)
	case errors.Is(err, errInitClaimLost), errors.Is(err, errInitClaimUnwritten):
		attrs = append(attrs, "reason", err.Error())
	case errors.Is(err, history.ErrShortfall):
		attrs = append(attrs, "reason", history.ErrShortfall.Error()) // the counts are in the process log
	}
	p.log.Error("Loading the history failed", attrs...)
	// The cause stays in the process log.
	p.private().Error("Loading the history failed", append(attrs, "error", err)...)
}

// private is a logger for the process log only, if the pipeline was given one.
func (p *Pipeline) private() *slog.Logger {
	if p.deps.PrivateLog != nil {
		return p.deps.PrivateLog
	}
	return slog.New(slog.DiscardHandler)
}

// stopInit stops a load and waits a little for it to wind down. It reports whether one was running.
func (p *Pipeline) stopInit(wait time.Duration) bool {
	p.mu.Lock()
	run := p.init.run
	p.mu.Unlock()
	if run == nil {
		return false
	}
	run.cancel()
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-run.done:
	case <-t.C:
	}
	return true
}

func (p *Pipeline) setGeneration(g string) {
	if g == "" {
		g = "local"
	}
	p.mu.Lock()
	p.generation = g
	p.mu.Unlock()
}

// historyYears is how many years the history spans.
func (p *Pipeline) historyYears() int {
	var cfg history.Config
	if p.deps.HistoryScale != nil {
		p.deps.HistoryScale(&cfg)
	}
	if cfg.Years == 0 {
		return history.Years
	}
	return cfg.Years
}
