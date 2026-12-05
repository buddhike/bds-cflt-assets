// Package pipeline orchestrates the PIMS demo end to end: it provisions
// Confluent Cloud, starts the local services, installs the schema,
// registers Debezium, seeds one record per table, enables Tableflow and starts the
// monitor of Tableflow's freshness metrics, reporting progress step by step. It also
// owns the simulator, which nothing starts but a person.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"pims/internal/compose"
	"pims/internal/config"
	"pims/internal/console"
	"pims/internal/history"
	"pims/internal/latency"
	"pims/internal/query"
	"pims/internal/sim"
	"pims/internal/simstate"
	"pims/internal/terraform"
)

// ErrBusy is returned when a setup is already in progress.
var ErrBusy = errors.New("another setup is in progress")

// ErrNotReady is returned when the simulator is used before setup has
// prepared the database.
var ErrNotReady = errors.New("run setup first")

// ErrQueryBusy is returned when a query is run while another is running.
var ErrQueryBusy = errors.New("a query is already running")

// ErrClosed is returned once the pipeline is closed.
var ErrClosed = errors.New("pipeline is shutting down")

// ErrStateUnavailable is returned when a start cannot record itself in the instance's
// simulation state table. The simulator is not started: without the record two people could
// each start one. The text is fixed on purpose: the cause is an AWS error, which names the role,
// the account and the table, so the store logs it privately and it never reaches an answer or
// the UI's log panel.
var ErrStateUnavailable = errors.New("the simulator was not started: the simulation state table could not be reached")

// ErrStartCancelled is returned by a start that a stop cancelled while it was claiming or while the
// engine was still reading the database. Nothing was started, and the claim is given back.
var ErrStartCancelled = errors.New("the start was cancelled by a stop")

// ErrStateNotRecorded is returned when a stop stopped the engine but could not write that to the
// state table. The cost has stopped. The text is fixed, for the reason above.
var ErrStateNotRecorded = errors.New("the simulator stopped, but the stop could not be recorded in the state table")

// DefaultRate is the event rate the Simulate page offers. Nothing runs until a person starts it.
const DefaultRate = 2.0

// StepID identifies a setup step.
type StepID string

// Setup steps in execution order.
const (
	StepDocker    StepID = "docker"
	StepCloud     StepID = "cloud"
	StepServices  StepID = "services"
	StepSchema    StepID = "schema"
	StepConnector StepID = "connector"
	StepSeed      StepID = "seed"
	StepSchemas   StepID = "schemas"
	StepTableflow StepID = "tableflow"
	StepLatency   StepID = "latency"
)

// Steps lists every setup step with its display title.
var Steps = []struct {
	ID    StepID
	Title string
}{
	{StepDocker, "Check Docker"},
	{StepCloud, "Provision Confluent Cloud"},
	{StepServices, "Start MySQL, Kafka Connect and DuckDB"},
	{StepSchema, "Install MySQL schema"},
	{StepConnector, "Start Debezium connector"},
	{StepSeed, "Write one record to each table"},
	{StepSchemas, "Wait for topic schemas"},
	{StepTableflow, "Enable Tableflow"},
	{StepLatency, "Start Tableflow metrics monitor"},
}

// Step statuses.
const (
	StatusPending = "pending"
	StatusRunning = "running"
	StatusDone    = "done"
	StatusFailed  = "failed"
)

// StepState is a step's progress, sent to the UI.
type StepState struct {
	ID         StepID    `json:"id"`
	Title      string    `json:"title"`
	Status     string    `json:"status"`
	Detail     string    `json:"detail,omitempty"`
	StartedAt  time.Time `json:"startedAt,omitzero"`
	FinishedAt time.Time `json:"finishedAt,omitzero"`
}

// Database is what PrepareDB hands back: what reads and writes the clinic's
// records over one connection pool, and the way to close that pool.
type Database struct {
	// Store is the simulator's.
	Store sim.Store
	// Console serves the UI's console. Without one the console is not ready.
	Console console.Service
	// History is where the Initialise step writes the clinic's past. Without one Initialise is
	// not available.
	History history.Sink
	// Closer releases the connection pool.
	Closer io.Closer
}

// Deps are the operations the pipeline sequences. server.NewDeps wires the real
// implementations; tests substitute fakes.
type Deps struct {
	CheckDocker func(ctx context.Context) error
	Provision   func(ctx context.Context, c config.Credentials, o terraform.ApplyOptions) (terraform.Outputs, error)
	StartLocal  func(ctx context.Context, out terraform.Outputs) (compose.MySQLSecrets, error)
	PrepareDB   func(ctx context.Context, s compose.MySQLSecrets) (Database, error)
	StartCDC    func(ctx context.Context, out terraform.Outputs, s compose.MySQLSecrets) error
	WaitSchemas func(ctx context.Context, out terraform.Outputs) error
	// DisableTableflow turns Tableflow off on the topics before their owner deletes
	// them. The server sets it.
	DisableTableflow func(ctx context.Context) error
	// NewQuerier returns the reader of Tableflow's freshness metrics. The
	// Metrics API takes a Cloud API key, so it gets the operator's.
	NewQuerier func(c config.Credentials, out terraform.Outputs) (latency.Querier, error)
	// RunQuery runs the operator's SQL in the DuckDB container, with the
	// Tableflow catalog attached when out says Tableflow is enabled.
	RunQuery     func(ctx context.Context, out terraform.Outputs, sql string) (query.Result, error)
	PollInterval time.Duration
	// Seed seeds the simulator's generator; zero picks a time-based seed.
	Seed uint64
	// SimState records whether a simulation runs, so one start wins and the rest are told.
	// Nil keeps the record in the process, which is all a single task needs.
	SimState simstate.Store
	// Now is the clock the Initialise step takes the simulator's start date from; time.Now when nil.
	Now func() time.Time
	// Wall is the wall clock that paces the "Normal day?" scenario's own clock; time.Now when nil. Tests move it.
	Wall func() time.Time
	// HistoryScale lets a test make the history smaller. It is nil in the server.
	HistoryScale func(*history.Config)
	// PrivateLog receives what must stay out of the activity log (the cause of a failed load).
	// Nothing is logged there when it is nil.
	PrivateLog *slog.Logger
	// Titles replaces the display title of a step. The defaults name steps that
	// run Docker and Terraform; the server overrides them for the ECS task,
	// where Launchpad and the task provide those.
	Titles map[StepID]string
}

// Pipeline runs setup and owns the simulator and monitor.
type Pipeline struct {
	deps      Deps
	log       *slog.Logger
	onStep    func(StepState)
	onLatency func(latency.Result)

	busy      sync.Mutex // held for the duration of Setup
	queryBusy sync.Mutex // held while a query runs

	mu          sync.Mutex
	steps       map[StepID]StepState
	sim         *sim.Simulator
	dbCloser    io.Closer
	console     console.Service
	stopMonitor context.CancelFunc
	monitorDone chan struct{}
	outputs     *terraform.Outputs
	// closed is set by Close so nothing new (simulator, monitor, connection)
	// starts while resources are being released.
	closed bool
	// simMu orders a start (the claim, then the engine, then undoing the claim if the
	// engine fails) with a stop (the engine, then the record), so the record and the
	// engine never disagree for longer than one call. It is taken before mu, never after.
	// A stop does not wait for it for long: see StopSimulation.
	simMu sync.Mutex
	// starting abandons the claim of the start in flight, if there is one. A stop calls it,
	// and the engine's own Stop cancels a load. Guarded by mu.
	starting context.CancelFunc

	// The Initialise step (init.go). All guarded by mu.
	init       initState
	initHook   func(stage string) // for tests: called at points of StartInit
	onInit     func(InitEvent)
	sink       history.Sink
	generation string
	seedValue  uint64

	// The "Normal day?" scenario (scenario.go). Guarded by mu.
	scn        *scnRun
	store      sim.Store
	onScenario func(ScenarioEvent)
	scnHook    func(stage string) // for tests: called at points of StartScenario and SetScenarioFail
}

// New returns a Pipeline. onStep and onLatency are called from background
// goroutines and must not block.
func New(deps Deps, log *slog.Logger, onStep func(StepState), onLatency func(latency.Result)) *Pipeline {
	if deps.SimState == nil {
		deps.SimState = simstate.NewMemory()
	}
	p := &Pipeline{deps: deps, log: log.With("component", "pipeline"), onStep: onStep, onLatency: onLatency}
	p.resetSteps()
	return p
}

func (p *Pipeline) resetSteps() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.steps = make(map[StepID]StepState, len(Steps))
	for _, s := range Steps {
		p.steps[s.ID] = StepState{ID: s.ID, Title: p.stepTitle(s.ID), Status: StatusPending}
	}
}

// StepStates returns every step's state in execution order.
func (p *Pipeline) StepStates() []StepState {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]StepState, 0, len(Steps))
	for _, s := range Steps {
		out = append(out, p.steps[s.ID])
	}
	return out
}

func (p *Pipeline) update(id StepID, status, detail string) {
	p.mu.Lock()
	s := p.steps[id]
	s.Status, s.Detail = status, detail
	now := time.Now().UTC()
	switch status {
	case StatusRunning:
		s.StartedAt, s.FinishedAt = now, time.Time{}
	case StatusDone, StatusFailed:
		s.FinishedAt = now
	}
	p.steps[id] = s
	p.mu.Unlock()
	if p.onStep != nil {
		p.onStep(s)
	}
}

func (p *Pipeline) stepTitle(id StepID) string {
	if t, ok := p.deps.Titles[id]; ok {
		return t
	}
	for _, s := range Steps {
		if s.ID == id {
			return s.Title
		}
	}
	return string(id)
}

// run executes one step, recording its outcome.
func (p *Pipeline) run(id StepID, fn func() (string, error)) error {
	p.update(id, StatusRunning, "")
	title := p.stepTitle(id)
	p.log.Info("Setup step started", "step", id, "title", title)
	detail, err := fn()
	if err != nil {
		p.update(id, StatusFailed, err.Error())
		p.log.Error("Setup step failed", "step", id, "error", err)
		return fmt.Errorf("%s: %w", title, err)
	}
	p.update(id, StatusDone, detail)
	p.log.Info("Setup step finished", "step", id)
	return nil
}

// Setup brings every component up. It is idempotent: running it again,
// for example after a restart or a failed step, resumes where things are.
func (p *Pipeline) Setup(ctx context.Context, creds config.Credentials) error {
	if !p.busy.TryLock() {
		return ErrBusy
	}
	defer p.busy.Unlock()
	if err := creds.Validate(); err != nil {
		return err
	}
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return ErrClosed
	}
	p.resetSteps()

	var (
		out     terraform.Outputs
		secrets compose.MySQLSecrets
	)
	steps := []struct {
		id StepID
		fn func() (string, error)
	}{
		{StepDocker, func() (string, error) { return "", p.deps.CheckDocker(ctx) }},
		{StepCloud, func() (string, error) {
			o, err := p.deps.Provision(ctx, creds, terraform.ApplyOptions{})
			if err != nil {
				return "", err
			}
			out = o
			p.mu.Lock()
			p.outputs = &o
			p.mu.Unlock()
			return fmt.Sprintf("Environment %s, cluster %s", o.EnvironmentID, o.KafkaClusterID), nil
		}},
		{StepServices, func() (string, error) {
			s, err := p.deps.StartLocal(ctx, out)
			if err != nil {
				return "", err
			}
			secrets = s
			return "", nil
		}},
		{StepSchema, func() (string, error) {
			db, err := p.deps.PrepareDB(ctx, secrets)
			if err != nil {
				return "", err
			}
			// A simulation can only be started once the store is attached, so this is
			// the moment, once per task, that nothing can have claimed the record yet.
			p.mu.Lock()
			first := p.sim == nil
			p.mu.Unlock()
			if first {
				p.setGeneration(secrets.Generation)
				if err := p.ResetSimulationState(ctx); err != nil {
					// Not fatal: a start that finds a stale record resets it itself, and one
					// that cannot reach the table fails with the reason.
					p.log.Warn("Could not reset the simulation state", "error", err)
				}
			}
			if err := p.attachStore(db); err != nil {
				return "", err
			}
			if first {
				// Whether the history is already loaded, for the Initialise page.
				p.loadInitRecord(ctx)
			}
			return "practices, patients, appointments, visits", nil
		}},
		{StepConnector, func() (string, error) { return "", p.deps.StartCDC(ctx, out, secrets) }},
		{StepSeed, func() (string, error) {
			// Debezium registers a topic's schema with its first record, so each table
			// gets one before Tableflow is enabled. This is not a simulation.
			return p.seed(ctx)
		}},
		{StepSchemas, func() (string, error) { return "", p.deps.WaitSchemas(ctx, out) }},
		{StepTableflow, func() (string, error) {
			o, err := p.deps.Provision(ctx, creds, terraform.ApplyOptions{EnableTableflow: true})
			if err == nil {
				out = o
				// The query window attaches the catalog as soon as Tableflow
				// is on, even if a later step fails.
				p.mu.Lock()
				p.outputs = &o
				p.mu.Unlock()
			}
			return "Iceberg tables with Confluent managed storage", err
		}},
		{StepLatency, func() (string, error) { return "", p.startMonitor(creds, out) }},
	}
	for _, s := range steps {
		if err := p.run(s.id, s.fn); err != nil {
			return err
		}
	}
	p.mu.Lock()
	p.outputs = &out
	p.mu.Unlock()
	p.log.Info("PIMS demo is ready")
	return nil
}

func (p *Pipeline) attachStore(db Database) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		_ = db.Closer.Close()
		return ErrClosed
	}
	if p.sim != nil {
		// Re-running setup: keep the existing simulator, console and connection.
		_ = db.Closer.Close()
		return nil
	}
	seed := p.deps.Seed
	if seed == 0 {
		seed = uint64(time.Now().UnixNano())
	}
	p.sim = sim.New(db.Store, p.log, seed)
	p.sink, p.seedValue, p.store = db.History, seed, db.Store
	// Setup starts nothing, so the rate the Simulate page opens at is the default, not the
	// simulator's own zero value. A start sets its own.
	p.sim.SetRate(DefaultRate)
	p.dbCloser = db.Closer
	p.console = db.Console
	return nil
}

func (p *Pipeline) startMonitor(creds config.Credentials, out terraform.Outputs) error {
	q, err := p.deps.NewQuerier(creds, out)
	if err != nil {
		return err
	}
	p.stopLatencyMonitor()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m := latency.NewMonitor(q, p.deps.PollInterval, p.log)
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		cancel()
		return ErrClosed
	}
	p.stopMonitor, p.monitorDone = cancel, done
	p.mu.Unlock()
	go func() {
		defer close(done)
		m.Run(ctx, func(r latency.Result) {
			if p.onLatency != nil {
				p.onLatency(r)
			}
		})
	}()
	return nil
}

func (p *Pipeline) stopLatencyMonitor() {
	p.mu.Lock()
	cancel, done := p.stopMonitor, p.monitorDone
	p.stopMonitor, p.monitorDone = nil, nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

func (p *Pipeline) simulator() (*sim.Simulator, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, ErrClosed
	}
	if p.sim == nil {
		return nil, ErrNotReady
	}
	return p.sim, nil
}

// Console returns the console's backend. It is ready once setup has installed
// the schema.
func (p *Pipeline) Console() (console.Service, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, ErrClosed
	}
	if p.console == nil {
		return nil, ErrNotReady
	}
	return p.console, nil
}

// seed writes the one record each table needs before Tableflow can be enabled. It never
// touches the simulation's state: it does not claim, and it counts nothing.
func (p *Pipeline) seed(ctx context.Context) (string, error) {
	s, err := p.simulator()
	if err != nil {
		return "", err
	}
	res, err := s.Seed(ctx)
	switch {
	case errors.Is(err, sim.ErrAlreadyRunning):
		// A person started the simulator while setup was still going. It writes to every table.
		return "The simulator is running and writes to the tables itself", nil
	case err != nil:
		return "", err
	case res.Total() == 0:
		return "Every table already had a record", nil
	}
	detail := fmt.Sprintf("%d patient, %d appointment, %d visit", res.Patients, res.Appointments, res.Visits)
	if res.Practices > 0 {
		detail = fmt.Sprintf("%d practice, ", res.Practices) + detail
	}
	return detail, nil
}

// StartSimulation starts generating events at rate events per second, and reports whether
// this call did. The simulation runs until StopSimulation or Close, independent of ctx's
// lifetime beyond startup.
//
// The start is claimed in the simulation state table first, and only the winner starts the
// engine, so a second start, from another tab or another person, changes nothing: it
// returns false and its rate is not applied. If the engine does not start, the claim is
// given back. If the table cannot be reached the start fails (ErrStateUnavailable): the
// instance never starts a load it could not record.
func (p *Pipeline) StartSimulation(ctx context.Context, rate float64) (bool, error) {
	p.simMu.Lock()
	defer p.simMu.Unlock()
	s, err := p.simulator()
	if err != nil {
		return false, err
	}
	if p.initActive() {
		return false, ErrInitRunning
	}
	if p.scenarioActive() {
		return false, ErrScenarioActive
	}
	// The claim is made on a context a stop can cancel, and detached from the request's: the
	// engine outlives the request, and a start that is waiting must not outlive a stop. (A stop
	// cancels the engine's load itself, through the simulator.)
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

	// A history that is begun and not finished is not for the simulator to write beside: its
	// numbers would meet the rest of the history's, which the load would then drop.
	if err := p.checkHistoryFinished(cctx); err != nil {
		return false, err
	}

	store := p.deps.SimState
	won, err := store.Claim(cctx)
	if cctx.Err() == nil && err != nil {
		return false, p.stateDown()
	}
	if cctx.Err() == nil && !won {
		if s.Stats().Running {
			return false, nil
		}
		// The record says a simulation runs and none does here: the engine ended by itself
		// (after repeated database errors), a stop could not be recorded, or an earlier claim
		// was made and its answer lost. Starts are serialised by simMu, so this is a stale
		// record, not a start in flight.
		p.log.Warn("The simulation state said running but no simulation is, so it was reset")
		if err := store.Release(cctx); err != nil && cctx.Err() == nil {
			return false, p.stateDown()
		}
		if won, err = store.Claim(cctx); err != nil && cctx.Err() == nil {
			return false, p.stateDown()
		}
		if cctx.Err() == nil && !won {
			return false, nil
		}
	}
	// A stop that came while the claim was in flight: the claim may have gone through, whatever
	// the call said, so give it back, and start nothing.
	if cctx.Err() != nil {
		p.release("Could not give the simulation claim back after a stop cancelled the start")
		return false, ErrStartCancelled
	}
	// Detach from the caller's context: a request context ends when the
	// request returns, but the simulation should keep running.
	if err := s.Start(context.WithoutCancel(ctx), rate); err != nil {
		p.release("Could not give the simulation claim back after the simulator failed to start")
		if cctx.Err() != nil {
			return false, ErrStartCancelled // the stop cancelled the load
		}
		return false, err
	}
	return true, nil
}

// stateDown logs that the state table did not answer, in words that name no AWS resource, and
// returns the error for the caller to hand on. The store has logged the cause, privately.
func (p *Pipeline) stateDown() error {
	p.log.Warn("The simulation state table did not answer")
	return ErrStateUnavailable
}

// releaseTimeout bounds recording a stop on the way out, which nobody is waiting for. With the
// engine's stop (at most an event's time limit) and stopLockWait it keeps a stop inside the 10
// seconds Launchpad gives the control hook.
const releaseTimeout = 2 * time.Second

// stopLockWait (a variable for tests) is how long a stop waits for a start in flight to let go
// of simMu before it goes on without it. The start has been told to stop by then, so it ends on
// its own; the wait only keeps the two from interleaving when it ends at once.
var stopLockWait = time.Second

// stopWaitBudget (a variable for tests) is the most time a stop spends in all on waiting: for the
// history load to wind down, for the scenario, and for a start in flight to let go of simMu. Each wait
// has its own limit too, but they share this one, so the worst case is the budget and then the write
// of the record (releaseTimeout), 7 seconds in all, inside the 9 the control hook allows. Stopping the
// engine itself is not waited on by a clock: it ends within an event's time limit once cancelled.
var stopWaitBudget = 5 * time.Second

// release records that no simulation runs, as best it can: it is for paths that have
// something else to report.
func (p *Pipeline) release(failure string) {
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	if err := p.deps.SimState.Release(ctx); err != nil {
		p.log.Warn(failure) // the cause is the store's to log: it can name AWS resources
	}
}

// ResetSimulationState records that nothing runs. A task that has just started has no
// simulation, so a record left running by the task before it is stale: the demo never
// resumes a load nobody asked for.
func (p *Pipeline) ResetSimulationState(ctx context.Context) error {
	was, err := simstate.ResetStale(ctx, p.deps.SimState)
	if err != nil {
		return p.stateDown()
	}
	if was {
		p.log.Warn("A simulation was recorded as running by an earlier task and is now recorded as stopped")
	}
	return nil
}

// SetRate changes the simulator's event rate.
func (p *Pipeline) SetRate(rate float64) error {
	s, err := p.simulator()
	if err != nil {
		return err
	}
	s.SetRate(rate)
	return nil
}

// StopSimulation stops the simulator, then records that nothing runs, and reports whether a
// simulation was running or a start was in flight. Calling it again is safe, and says false. The
// record is written either way: it clears a claim the engine no longer holds.
//
// It does not wait behind a slow start. A start can hold simMu through a claim (5 seconds) and an
// engine load (30), and Launchpad gives the control hook 10 seconds in all, so the stop first
// abandons the start's claim and cancels the engine, which cancels a load in progress, and waits
// for simMu only for stopLockWait. If the start has still not let go, the stop goes on without
// the lock: the start has been told to end, finds it was cancelled when it does, and gives its
// claim back.
func (p *Pipeline) StopSimulation() (bool, error) {
	s, err := p.simulator()
	if err != nil {
		return false, err
	}
	// Every wait draws on one budget, so the sum of them cannot pass the control hook's deadline.
	until := time.Now().Add(stopWaitBudget)
	budget := func(limit time.Duration) time.Duration { return max(min(limit, time.Until(until)), 0) }
	p.mu.Lock()
	abandon := p.starting
	p.mu.Unlock()
	was := abandon != nil || s.Stats().Running // a start in flight is something stopped too
	if abandon != nil {
		abandon()
	}
	// A history load is long work too. It and a simulation never run together, so at most one
	// of the two stops takes any time.
	if p.stopInit(budget(initStopWait)) {
		was = true
	}
	// The scenario is a simulation too, and the Stop button and the control hook stop it for everyone.
	scnWas, scnErr := p.stopScenario(budget(scenarioStopWait))
	was = was || scnWas
	s.Stop() // cancels a load in progress, and stops a running engine
	if p.lockSim(budget(stopLockWait)) {
		defer p.simMu.Unlock()
		// A start that was between its claim and the engine when the stop came has finished by
		// now, and may have started the engine: stop it too.
		was = was || s.Stats().Running
		s.Stop()
		// A load whose start had not installed it when the first look was made is in by now.
		if p.stopInit(budget(initStopWait)) {
			was = true
		}
		// A scenario whose start had not installed it when the first look was made is in by now.
		if w, err := p.stopScenario(budget(scenarioStopWait)); w {
			was, scnErr = true, errors.Join(scnErr, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	if err := p.deps.SimState.Release(ctx); err != nil {
		p.log.Warn("The simulation state table did not take the stop")
		return was, ErrStateNotRecorded
	}
	if scnErr != nil {
		return was, ErrStateNotRecorded
	}
	return was, nil
}

// lockSim takes simMu, waiting up to wait for it, and reports whether it did.
func (p *Pipeline) lockSim(wait time.Duration) bool {
	if p.simMu.TryLock() {
		return true
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	tick := time.NewTicker(2 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-deadline.C:
			return false
		case <-tick.C:
			if p.simMu.TryLock() {
				return true
			}
		}
	}
}

// SimStats returns the simulator's counters, or zero values before setup.
func (p *Pipeline) SimStats() sim.Stats {
	s, err := p.simulator()
	if err != nil {
		return sim.Stats{}
	}
	return s.Stats()
}

// QueryInfo tells the UI what the query window can reach. It is empty until
// Tableflow is enabled, when queries run in plain DuckDB.
type QueryInfo struct {
	// Catalog is the DuckDB catalog the Tableflow tables are attached as.
	Catalog string `json:"catalog,omitempty"`
	// Namespace is the schema in Catalog that holds the tables.
	Namespace string   `json:"namespace,omitempty"`
	Tables    []string `json:"tables,omitempty"`
}

// queryOutputs returns the outputs to run queries with, which carry the
// Tableflow catalog credentials. They are those of a setup run in this
// session, and only once it has started the DuckDB container: Terraform's
// outputs are known long before that. The caller must hold p.mu.
func (p *Pipeline) queryOutputs() (*terraform.Outputs, error) {
	switch {
	case p.closed:
		return nil, ErrClosed
	case p.outputs == nil || p.steps[StepServices].Status != StatusDone:
		return nil, ErrNotReady
	}
	return p.outputs, nil
}

// QueryInfo returns where the Tableflow tables can be queried from.
func (p *Pipeline) QueryInfo() QueryInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.QueryInfoLocked()
}

// QueryInfoLocked is QueryInfo for a caller that holds p.mu.
func (p *Pipeline) QueryInfoLocked() QueryInfo {
	out, err := p.queryOutputs()
	if err != nil || !out.TableflowEnabled {
		return QueryInfo{}
	}
	return QueryInfo{Catalog: query.CatalogName, Namespace: out.KafkaClusterID, Tables: out.Topics}
}

// Query runs sql in the DuckDB container and returns the last result set.
// One query runs at a time.
func (p *Pipeline) Query(ctx context.Context, sql string) (query.Result, error) {
	p.mu.Lock()
	out, err := p.queryOutputs()
	p.mu.Unlock()
	if err != nil {
		return query.Result{}, err
	}
	if !p.queryBusy.TryLock() {
		return query.Result{}, ErrQueryBusy
	}
	defer p.queryBusy.Unlock()
	return p.deps.RunQuery(ctx, *out, sql)
}

// DisableTableflow turns Tableflow off, so the topics can be deleted by whoever owns them.
// It does nothing if the dep is not set. Call Close first: a setup that is still running
// could otherwise enable Tableflow again after this has disabled it.
func (p *Pipeline) DisableTableflow(ctx context.Context) error {
	if p.deps.DisableTableflow == nil {
		return nil
	}
	if err := p.deps.DisableTableflow(ctx); err != nil {
		return err
	}
	p.mu.Lock()
	if p.outputs != nil {
		p.outputs.TableflowEnabled = false // the query window must not attach a catalog that is gone
	}
	p.mu.Unlock()
	return nil
}

// shutdownLocal stops the monitor and simulator and closes the database.
func (p *Pipeline) shutdownLocal() {
	p.stopLatencyMonitor()
	p.stopInit(initStopWait)
	_, _ = p.stopScenario(scenarioStopWait)
	p.mu.Lock()
	s, closer := p.sim, p.dbCloser
	p.sim, p.dbCloser = nil, nil
	p.mu.Unlock()
	if s != nil {
		was := s.Stats().Running
		s.Stop()
		if was {
			p.release("Could not record that the simulation stopped")
		}
	}
	if closer != nil {
		if err := closer.Close(); err != nil {
			p.log.Warn("Could not close MySQL connection", "error", err)
		}
	}
}

// Close stops background work. It deletes nothing. A Setup still in progress
// will not start anything new after Close.
func (p *Pipeline) Close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.shutdownLocal()
}
