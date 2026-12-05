package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pims/internal/compose"
	"pims/internal/config"
	"pims/internal/console"
	"pims/internal/latency"
	"pims/internal/query"
	"pims/internal/sim"
	"pims/internal/simstate"
	"pims/internal/terraform"
)

var creds = config.Credentials{AWSRegion: "us-east-1", APIKey: "k", APISecret: "s"}

// recorder captures the order of operations the pipeline performs.
type recorder struct {
	mu    sync.Mutex
	calls []string
}

func (r *recorder) add(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, s)
}

func (r *recorder) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

type nopStore struct{}

func (nopStore) Load(context.Context, time.Time) (sim.Snapshot, error) { return sim.Snapshot{}, nil }
func (nopStore) InsertPatient(context.Context, sim.Patient) (int64, error) {
	return 1, nil
}
func (nopStore) UpdatePatientContact(context.Context, int64, sim.ContactChange) error { return nil }
func (nopStore) InsertAppointment(context.Context, sim.Appointment) (int64, error) {
	return 1, nil
}
func (nopStore) EnsurePractice(context.Context, sim.Practice) (bool, error)            { return true, nil }
func (nopStore) CancelAppointment(context.Context, int64) error                        { return nil }
func (nopStore) SendReminder(context.Context, int64, time.Time, time.Time) error       { return nil }
func (nopStore) ConfirmAppointment(context.Context, int64, time.Time, time.Time) error { return nil }
func (nopStore) SetAppointmentStatus(context.Context, int64, string) error             { return nil }
func (nopStore) CheckIn(context.Context, sim.Visit) (int64, error)                     { return 1, nil }
func (nopStore) CompleteVisit(context.Context, sim.Visit, time.Time, string) error {
	return nil
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

type fakeQuerier struct{}

func (fakeQuerier) Query(context.Context) (latency.Result, error) {
	return latency.Result{Event: []latency.Sample{{Table: "patients", Time: time.Now(), Ms: 1000}}}, nil
}

func fakeDeps(r *recorder) Deps {
	return Deps{
		CheckDocker: func(context.Context) error { r.add("docker"); return nil },
		Provision: func(_ context.Context, _ config.Credentials, o terraform.ApplyOptions) (terraform.Outputs, error) {
			if o.EnableTableflow {
				r.add("tableflow")
			} else {
				r.add("provision")
			}
			return terraform.Outputs{EnvironmentID: "env-1", KafkaClusterID: "lkc-1", Topics: []string{"patients"}, TableflowEnabled: o.EnableTableflow}, nil
		},
		StartLocal: func(context.Context, terraform.Outputs) (compose.MySQLSecrets, error) {
			r.add("up")
			return compose.MySQLSecrets{Generation: "g1"}, nil
		},
		PrepareDB: func(context.Context, compose.MySQLSecrets) (Database, error) {
			r.add("schema")
			return Database{Store: nopStore{}, Closer: closerFunc(func() error { r.add("db-close"); return nil })}, nil
		},
		StartCDC:    func(context.Context, terraform.Outputs, compose.MySQLSecrets) error { r.add("cdc"); return nil },
		WaitSchemas: func(context.Context, terraform.Outputs) error { r.add("schemas"); return nil },
		NewQuerier: func(c config.Credentials, o terraform.Outputs) (latency.Querier, error) {
			if c != creds || o.KafkaClusterID != "lkc-1" {
				return nil, fmt.Errorf("monitor got credentials %v and cluster %q", c, o.KafkaClusterID)
			}
			r.add("monitor")
			return fakeQuerier{}, nil
		},
		RunQuery: func(_ context.Context, o terraform.Outputs, sql string) (query.Result, error) {
			r.add(fmt.Sprintf("query tableflow=%t %s", o.TableflowEnabled, sql))
			return query.Result{Columns: []string{"a"}, TotalRows: 1}, nil
		},
		PollInterval: time.Hour,
		Seed:         1,
	}
}

func TestSetupRunsStepsInOrder(t *testing.T) {
	r := &recorder{}
	var latencyResults sync.WaitGroup
	latencyResults.Add(1)
	var once sync.Once
	p := New(fakeDeps(r), slog.New(slog.DiscardHandler), nil, func(latency.Result) { once.Do(latencyResults.Done) })
	defer p.Close()

	if err := p.Setup(context.Background(), creds); err != nil {
		t.Fatalf("Setup() = %v", err)
	}
	want := []string{"docker", "provision", "up", "schema", "cdc", "schemas", "tableflow", "monitor"}
	if got := r.list(); !slices.Equal(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	for _, s := range p.StepStates() {
		if s.Status != StatusDone {
			t.Errorf("step %s = %s, want done", s.ID, s.Status)
		}
	}
	if p.SimStats().Running {
		t.Fatal("the simulator must be off once setup is done")
	}
	if got := stepDetail(p, StepSeed); got != "1 practice, 1 patient, 1 appointment, 1 visit" {
		t.Errorf("seed step detail = %q", got)
	}
	latencyResults.Wait() // the monitor polls immediately
}

// tableStore is a store that counts the rows written and reports what it holds from Load, as
// MySQLStore's does, so a second seed can see the first.
type tableStore struct {
	nopStore
	mu                     sync.Mutex
	patients, appts, visit int
	practice               bool
	// failWrites makes every write fail, as a stopped MySQL does.
	failWrites atomic.Bool
	// failLoad makes Load fail, so a start cannot begin.
	failLoad atomic.Bool
	// hangLoad makes Load wait until its context ends, as a database that is slow to answer does.
	// loaded is told when a Load has begun.
	hangLoad atomic.Bool
	loaded   chan struct{}
}

func (t *tableStore) Load(ctx context.Context, _ time.Time) (sim.Snapshot, error) {
	if t.hangLoad.Load() {
		if t.loaded != nil {
			t.loaded <- struct{}{}
		}
		<-ctx.Done()
		return sim.Snapshot{}, ctx.Err()
	}
	if t.failLoad.Load() {
		return sim.Snapshot{}, errors.New("mysql is gone")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var snap sim.Snapshot
	for i := range t.patients {
		snap.Patients = append(snap.Patients, int64(i+1))
	}
	if t.appts > 0 {
		snap.Booked = []sim.Appointment{{ID: 1}}
		snap.Scheduled = []sim.Appointment{{ID: 1}}
	}
	if t.visit > 0 {
		snap.Latest = time.Now()
	}
	return snap, nil
}

// EnsurePractice adds the first practice, as the seed's patient needs one.
func (t *tableStore) EnsurePractice(context.Context, sim.Practice) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	first := !t.practice
	t.practice = true
	return first, nil
}

func (t *tableStore) InsertPatient(context.Context, sim.Patient) (int64, error) {
	if t.failWrites.Load() {
		return 0, errors.New("mysql is gone")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.patients++
	return int64(t.patients), nil
}

func (t *tableStore) InsertAppointment(context.Context, sim.Appointment) (int64, error) {
	if t.failWrites.Load() {
		return 0, errors.New("mysql is gone")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.appts++
	return int64(t.appts), nil
}

func (t *tableStore) CheckIn(context.Context, sim.Visit) (int64, error) {
	if t.failWrites.Load() {
		return 0, errors.New("mysql is gone")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.visit++
	return int64(t.visit), nil
}

func (t *tableStore) rows() [3]int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return [3]int{t.patients, t.appts, t.visit}
}

// spyState is a simulation state store that counts what is asked of it.
type spyState struct {
	*simstate.Memory
	claims, releases atomic.Int32
	// scnGate, when set, holds every write of the scenario's claim until it is closed, whatever the
	// caller's context says: a state table that does not answer in time.
	scnGate atomic.Pointer[chan struct{}]
	// scnMode makes SetScenario fail (1) or panic (2).
	scnMode atomic.Int32
}

func (s *spyState) SetScenario(ctx context.Context, expect, next simstate.ScenarioRecord) (bool, error) {
	if g := s.scnGate.Load(); g != nil {
		<-*g
	}
	switch s.scnMode.Load() {
	case 1:
		return false, simstate.ErrUnavailable
	case 2:
		panic("state table exploded")
	}
	return s.Memory.SetScenario(ctx, expect, next)
}

func (s *spyState) Claim(ctx context.Context) (bool, error) {
	s.claims.Add(1)
	return s.Memory.Claim(ctx)
}

func (s *spyState) Release(ctx context.Context) error {
	s.releases.Add(1)
	return s.Memory.Release(ctx)
}

// simRig is a pipeline over a tableStore and a spyState, with setup already done.
func simRig(t *testing.T) (*Pipeline, *tableStore, *spyState) {
	t.Helper()
	store, state := &tableStore{}, &spyState{Memory: simstate.NewMemory()}
	deps := fakeDeps(&recorder{})
	deps.PrepareDB = func(context.Context, compose.MySQLSecrets) (Database, error) {
		return Database{Store: store, Closer: closerFunc(func() error { return nil })}, nil
	}
	deps.SimState = state
	p := New(deps, slog.New(slog.DiscardHandler), nil, nil)
	t.Cleanup(p.Close)
	if err := p.Setup(context.Background(), creds); err != nil {
		t.Fatal(err)
	}
	return p, store, state
}

func stepDetail(p *Pipeline, id StepID) string {
	for _, s := range p.StepStates() {
		if s.ID == id {
			return s.Detail
		}
	}
	return ""
}

func TestSetupSeedsOneRecordPerTableAndStartsNoSimulation(t *testing.T) {
	var runningWhileWaiting bool
	var p *Pipeline
	store, state := &tableStore{}, &spyState{Memory: simstate.NewMemory()}
	deps := fakeDeps(&recorder{})
	deps.PrepareDB = func(context.Context, compose.MySQLSecrets) (Database, error) {
		return Database{Store: store, Closer: closerFunc(func() error { return nil })}, nil
	}
	deps.SimState = state
	deps.WaitSchemas = func(context.Context, terraform.Outputs) error {
		runningWhileWaiting = p.SimStats().Running
		if got := store.rows(); got != [3]int{1, 1, 1} {
			t.Errorf("rows when the schemas are awaited = %v: every topic needs its first record by then", got)
		}
		return nil
	}
	p = New(deps, slog.New(slog.DiscardHandler), nil, nil)
	t.Cleanup(p.Close)
	if err := p.Setup(context.Background(), creds); err != nil {
		t.Fatalf("Setup() = %v", err)
	}
	if runningWhileWaiting || p.SimStats().Running {
		t.Error("setup started the simulator: nothing may start by itself")
	}
	if state.claims.Load() != 0 || state.releases.Load() != 0 {
		t.Errorf("setup touched the simulation state: %d claims, %d releases", state.claims.Load(), state.releases.Load())
	}
	if running, _ := state.Running(context.Background()); running {
		t.Error("setup left the simulation recorded as running")
	}
	if got := p.SimStats(); got.Events != 0 || got.Rate != DefaultRate {
		t.Errorf("the seed changed the simulator's counters, or the rate the page opens at is not the default: %+v", got)
	}
}

func TestSeedCameBeforeTheSchemasAreAwaited(t *testing.T) {
	r := &recorder{}
	deps := fakeDeps(r)
	deps.WaitSchemas = func(context.Context, terraform.Outputs) error { r.add("schemas"); return nil }
	p := New(deps, slog.New(slog.DiscardHandler), func(s StepState) {
		if s.Status == StatusRunning {
			r.add("step " + string(s.ID))
		}
	}, nil)
	t.Cleanup(p.Close)
	if err := p.Setup(context.Background(), creds); err != nil {
		t.Fatal(err)
	}
	var seed, schemas = slices.Index(r.list(), "step seed"), slices.Index(r.list(), "step schemas")
	if seed < 0 || schemas < 0 || seed > schemas || slices.Index(r.list(), "step simulate") >= 0 {
		t.Fatalf("calls = %v: the seed must run, and before the wait for schemas", r.list())
	}
}

func TestRetryingSetupAddsNoRecords(t *testing.T) {
	p, store, _ := simRig(t)
	if err := p.Setup(context.Background(), creds); err != nil {
		t.Fatal(err)
	}
	if got := store.rows(); got != [3]int{1, 1, 1} {
		t.Fatalf("rows after a second setup = %v, want one record per table still", got)
	}
	if got := stepDetail(p, StepSeed); got != "Every table already had a record" {
		t.Errorf("seed step detail = %q", got)
	}
}

func TestSetupDoesNotStopASimulatorAPersonStarted(t *testing.T) {
	p, _, _ := simRig(t)
	ctx := context.Background()
	if started, err := p.StartSimulation(ctx, 5); !started || err != nil {
		t.Fatalf("StartSimulation = %v, %v", started, err)
	}
	// The retry's seed finds the simulator running and leaves it alone.
	if err := p.Setup(ctx, creds); err != nil {
		t.Fatal(err)
	}
	if !p.SimStats().Running {
		t.Error("setup stopped a simulator the operator had started")
	}
}

func TestOnlyTheFirstStartRunsAndTheLoserIsToldSo(t *testing.T) {
	p, _, state := simRig(t)
	ctx := context.Background()
	started, err := p.StartSimulation(ctx, 5)
	if err != nil || !started {
		t.Fatalf("first start = %v, %v", started, err)
	}
	started, err = p.StartSimulation(ctx, 150)
	if err != nil || started {
		t.Fatalf("second start = %v, %v: it must be ignored without an error", started, err)
	}
	if got := p.SimStats(); !got.Running || got.Rate != 5 {
		t.Errorf("the loser changed the simulation: %+v, want it still running at 5", got)
	}
	if state.claims.Load() != 2 {
		t.Errorf("%d claims, want one per start", state.claims.Load())
	}
}

func TestAStartAfterAStopIsAFreshClaim(t *testing.T) {
	p, _, state := simRig(t)
	ctx := context.Background()
	_, _ = p.StartSimulation(ctx, 5)
	was, err := p.StopSimulation()
	if !was || err != nil {
		t.Fatalf("StopSimulation = %v, %v", was, err)
	}
	if running, _ := state.Running(ctx); running {
		t.Error("a stop did not record running=false")
	}
	if started, err := p.StartSimulation(ctx, 7); !started || err != nil {
		t.Fatalf("start after stop = %v, %v", started, err)
	}
	if got := p.SimStats().Rate; got != 7 {
		t.Errorf("rate = %v, want the winner's 7", got)
	}
}

func TestAFailedEngineStartGivesTheClaimBack(t *testing.T) {
	p, store, state := simRig(t)
	ctx := context.Background()
	store.failLoad.Store(true)
	started, err := p.StartSimulation(ctx, 5)
	if err == nil || started {
		t.Fatalf("start with a database that will not load = %v, %v", started, err)
	}
	if running, _ := state.Running(ctx); running {
		t.Fatal("the claim was kept after the engine failed to start: nobody could start the simulator again")
	}
	store.failLoad.Store(false)
	if started, err := p.StartSimulation(ctx, 5); !started || err != nil {
		t.Fatalf("start after the database came back = %v, %v", started, err)
	}
}

func TestAStartFailsClosedWhenTheStateTableCannotBeReached(t *testing.T) {
	p, _, state := simRig(t)
	state.Err = errors.New("dial tcp: i/o timeout")
	started, err := p.StartSimulation(context.Background(), 5)
	if started || !errors.Is(err, ErrStateUnavailable) {
		t.Fatalf("StartSimulation = %v, %v, want ErrStateUnavailable", started, err)
	}
	// The cause is the store's to log. It can name the role and the table, so it is not in the error.
	if strings.Contains(err.Error(), "i/o timeout") || err.Error() != ErrStateUnavailable.Error() {
		t.Errorf("the error is %q, want exactly the fixed sentence %q", err, ErrStateUnavailable)
	}
	if p.SimStats().Running {
		t.Fatal("a simulation started that could not be recorded")
	}
}

func TestAStopSaysWhetherAnythingRanAndCanBeRepeated(t *testing.T) {
	p, _, _ := simRig(t)
	if was, err := p.StopSimulation(); was || err != nil {
		t.Fatalf("stop with nothing running = %v, %v", was, err)
	}
	_, _ = p.StartSimulation(context.Background(), 5)
	if was, err := p.StopSimulation(); !was || err != nil {
		t.Fatalf("stop = %v, %v", was, err)
	}
	if was, err := p.StopSimulation(); was || err != nil {
		t.Fatalf("second stop = %v, %v: it must be a no-op", was, err)
	}
}

func TestAStopThatCannotBeRecordedStillStopsTheEngine(t *testing.T) {
	p, _, state := simRig(t)
	_, _ = p.StartSimulation(context.Background(), 5)
	state.Err = errors.New("boom-cause-xyz")
	was, err := p.StopSimulation()
	if !errors.Is(err, ErrStateNotRecorded) || !was {
		t.Fatalf("stop = %v, %v, want ErrStateNotRecorded", was, err)
	}
	if strings.Contains(err.Error(), "boom-cause-xyz") {
		t.Errorf("the error repeats the store's cause: %q", err)
	}
	if p.SimStats().Running {
		t.Error("the engine kept running because the table was down: the cost must stop first")
	}
}

func TestARecordLeftRunningByAnEarlierTaskIsReset(t *testing.T) {
	p, _, state := simRig(t)
	state.Set(true)
	if err := p.ResetSimulationState(context.Background()); err != nil {
		t.Fatal(err)
	}
	if running, _ := state.Running(context.Background()); running {
		t.Error("the stale record was kept")
	}
	state.Err = errors.New("boom-cause-xyz")
	if err := p.ResetSimulationState(context.Background()); !errors.Is(err, ErrStateUnavailable) || strings.Contains(err.Error(), "boom-cause-xyz") {
		t.Errorf("ResetSimulationState = %v, want the fixed ErrStateUnavailable", err)
	}
}

func TestSetupResetsARecordAnEarlierTaskLeftRunning(t *testing.T) {
	state := &spyState{Memory: simstate.NewMemory()}
	state.Set(true)
	deps := fakeDeps(&recorder{})
	deps.SimState = state
	p := New(deps, slog.New(slog.DiscardHandler), nil, nil)
	t.Cleanup(p.Close)
	if err := p.Setup(context.Background(), creds); err != nil {
		t.Fatal(err)
	}
	if running, _ := state.Running(context.Background()); running {
		t.Fatal("a new task kept the running record an earlier task left: it would refuse every start")
	}
	if started, err := p.StartSimulation(context.Background(), 5); !started || err != nil {
		t.Fatalf("start = %v, %v", started, err)
	}
	// A second setup in the same task must not reset the live simulation's record.
	if err := p.Setup(context.Background(), creds); err != nil {
		t.Fatal(err)
	}
	if running, _ := state.Running(context.Background()); !running {
		t.Error("a retried setup cleared the record of a simulation that is running")
	}
}

func TestSetupGoesOnWhenTheStateTableCannotBeReached(t *testing.T) {
	state := &spyState{Memory: simstate.NewMemory()}
	state.Err = errors.New("no route to host")
	deps := fakeDeps(&recorder{})
	deps.SimState = state
	p := New(deps, slog.New(slog.DiscardHandler), nil, nil)
	t.Cleanup(p.Close)
	if err := p.Setup(context.Background(), creds); err != nil {
		t.Fatalf("Setup() = %v: the table is for simulations, and setup runs none", err)
	}
}

func TestAStaleClaimDoesNotBlockAStartForever(t *testing.T) {
	// The record says running, but no engine does here: a stop that could not be recorded, or
	// an engine that ended by itself.
	p, _, state := simRig(t)
	state.Set(true)
	started, err := p.StartSimulation(context.Background(), 5)
	if err != nil || !started {
		t.Fatalf("StartSimulation = %v, %v", started, err)
	}
}

func TestAnEngineThatEndsByItselfCanBeStartedAgain(t *testing.T) {
	p, store, state := simRig(t)
	ctx := context.Background()
	if started, err := p.StartSimulation(ctx, sim.MaxRate); !started || err != nil {
		t.Fatalf("start = %v, %v", started, err)
	}
	store.failWrites.Store(true) // the simulator gives up after repeated database errors
	deadline := time.Now().Add(20 * time.Second)
	for p.SimStats().Running {
		if time.Now().After(deadline) {
			t.Fatal("the simulator never gave up")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if running, _ := state.Running(ctx); !running {
		t.Fatal("the record was released by the engine's end: the test no longer shows a stale claim")
	}
	store.failWrites.Store(false)
	if started, err := p.StartSimulation(ctx, 5); !started || err != nil {
		t.Fatalf("start after the engine ended = %v, %v: the demo would need a new task", started, err)
	}
}

func TestClosingRecordsThatTheSimulationStopped(t *testing.T) {
	p, _, state := simRig(t)
	ctx := context.Background()
	_, _ = p.StartSimulation(ctx, 5)
	p.Close()
	if running, _ := state.Running(ctx); running {
		t.Error("a closed pipeline left the simulation recorded as running")
	}
}

func TestSetupStopsAtFailedStep(t *testing.T) {
	r := &recorder{}
	deps := fakeDeps(r)
	deps.StartCDC = func(context.Context, terraform.Outputs, compose.MySQLSecrets) error {
		return errors.New("access denied for user debezium")
	}
	var steps []StepState
	var mu sync.Mutex
	p := New(deps, slog.New(slog.DiscardHandler), func(s StepState) { mu.Lock(); steps = append(steps, s); mu.Unlock() }, nil)
	defer p.Close()

	err := p.Setup(context.Background(), creds)
	if err == nil {
		t.Fatal("Setup() = nil, want error")
	}
	if slices.Contains(r.list(), "tableflow") {
		t.Fatal("tableflow must not be enabled after a failed step")
	}
	states := map[StepID]string{}
	for _, s := range p.StepStates() {
		states[s.ID] = s.Status
	}
	if states[StepConnector] != StatusFailed || states[StepTableflow] != StatusPending {
		t.Fatalf("states = %v", states)
	}
}

func TestSetupRejectsConcurrentRunsAndBadCredentials(t *testing.T) {
	r := &recorder{}
	block := make(chan struct{})
	deps := fakeDeps(r)
	deps.CheckDocker = func(context.Context) error { <-block; return nil }
	p := New(deps, slog.New(slog.DiscardHandler), nil, nil)
	defer p.Close()

	done := make(chan error, 1)
	go func() { done <- p.Setup(context.Background(), creds) }()
	// Wait for the first Setup to hold the lock.
	for p.busy.TryLock() {
		p.busy.Unlock()
		time.Sleep(time.Millisecond)
	}
	if err := p.Setup(context.Background(), creds); !errors.Is(err, ErrBusy) {
		t.Fatalf("concurrent Setup() = %v, want ErrBusy", err)
	}
	close(block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := p.Setup(context.Background(), config.Credentials{}); !errors.Is(err, config.ErrInvalidCredentials) {
		t.Fatalf("Setup(empty) = %v, want ErrInvalidCredentials", err)
	}
}

func TestSimulatorNeedsSetup(t *testing.T) {
	p := New(fakeDeps(&recorder{}), slog.New(slog.DiscardHandler), nil, nil)
	if _, err := p.StartSimulation(context.Background(), 1); !errors.Is(err, ErrNotReady) {
		t.Fatalf("StartSimulation() = %v, want ErrNotReady", err)
	}
	if _, err := p.StopSimulation(); !errors.Is(err, ErrNotReady) {
		t.Fatalf("StopSimulation() = %v, want ErrNotReady", err)
	}
}

func TestCloseDuringSetupStartsNothingNew(t *testing.T) {
	r := &recorder{}
	deps := fakeDeps(r)
	release := make(chan struct{})
	deps.StartLocal = func(context.Context, terraform.Outputs) (compose.MySQLSecrets, error) {
		<-release // Close happens while services are starting
		return compose.MySQLSecrets{Generation: "g1"}, nil
	}
	p := New(deps, slog.New(slog.DiscardHandler), nil, nil)

	done := make(chan error, 1)
	go func() { done <- p.Setup(context.Background(), creds) }()
	for !slices.Contains(r.list(), "provision") {
		time.Sleep(time.Millisecond)
	}
	p.Close()
	close(release)

	if err := <-done; !errors.Is(err, ErrClosed) {
		t.Fatalf("Setup() after Close = %v, want ErrClosed", err)
	}
	if !slices.Contains(r.list(), "db-close") {
		t.Fatal("connection opened after Close must be closed again")
	}
	if p.SimStats().Running {
		t.Fatal("simulator started after Close")
	}
}

func TestQueryNeedsSetup(t *testing.T) {
	r := &recorder{}
	p := New(fakeDeps(r), slog.New(slog.DiscardHandler), nil, nil)
	if _, err := p.Query(context.Background(), "SELECT 1"); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Query() = %v, want ErrNotReady", err)
	}
	if got := p.QueryInfo(); got.Catalog != "" || len(got.Tables) != 0 {
		t.Fatalf("QueryInfo() = %+v before setup, want none", got)
	}
	if len(r.list()) != 0 {
		t.Fatalf("calls = %v, want none", r.list())
	}
}

func TestQueryRunsWithTheOutputsOfSetup(t *testing.T) {
	r := &recorder{}
	p := New(fakeDeps(r), slog.New(slog.DiscardHandler), nil, nil)
	defer p.Close()
	if err := p.Setup(context.Background(), creds); err != nil {
		t.Fatal(err)
	}
	res, err := p.Query(context.Background(), "SELECT 1")
	if err != nil || res.TotalRows != 1 {
		t.Fatalf("Query() = %+v, %v", res, err)
	}
	if got := r.list(); got[len(got)-1] != "query tableflow=true SELECT 1" {
		t.Fatalf("calls = %v, want the query to see Tableflow enabled", got)
	}
	want := QueryInfo{Catalog: "tableflow", Namespace: "lkc-1", Tables: []string{"patients"}}
	if got := p.QueryInfo(); got.Catalog != want.Catalog || got.Namespace != want.Namespace || !slices.Equal(got.Tables, want.Tables) {
		t.Fatalf("QueryInfo() = %+v, want %+v", got, want)
	}
}

// A setup that fails after Tableflow is enabled leaves its tables there to
// query.
func TestQuerySeesTableflowAfterALaterStepFails(t *testing.T) {
	r := &recorder{}
	deps := fakeDeps(r)
	deps.NewQuerier = func(config.Credentials, terraform.Outputs) (latency.Querier, error) {
		return nil, errors.New("metrics api unreachable")
	}
	p := New(deps, slog.New(slog.DiscardHandler), nil, nil)
	defer p.Close()
	if err := p.Setup(context.Background(), creds); err == nil {
		t.Fatal("Setup() = nil, want the monitor failure")
	}
	if _, err := p.Query(context.Background(), "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	if got := r.list(); got[len(got)-1] != "query tableflow=true SELECT 1" {
		t.Fatalf("calls = %v, want the query to see Tableflow enabled", got)
	}
	if p.QueryInfo().Catalog == "" {
		t.Fatal("QueryInfo() must offer the catalog once Tableflow is enabled")
	}
}

// Before Tableflow is enabled there are no tables, but plain DuckDB works.
func TestQueryBeforeTableflowIsPlainDuckDB(t *testing.T) {
	r := &recorder{}
	deps := fakeDeps(r)
	deps.WaitSchemas = func(context.Context, terraform.Outputs) error { return errors.New("no schemas yet") }
	p := New(deps, slog.New(slog.DiscardHandler), nil, nil)
	defer p.Close()
	if err := p.Setup(context.Background(), creds); err == nil {
		t.Fatal("Setup() = nil, want the schema wait to fail")
	}
	if _, err := p.Query(context.Background(), "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	if got := r.list(); got[len(got)-1] != "query tableflow=false SELECT 1" {
		t.Fatalf("calls = %v, want a query without Tableflow", got)
	}
	if got := p.QueryInfo(); got.Catalog != "" || len(got.Tables) != 0 {
		t.Fatalf("QueryInfo() = %+v, want none", got)
	}
}

func TestQueryStopsWithTheDemo(t *testing.T) {
	r := &recorder{}
	p := New(fakeDeps(r), slog.New(slog.DiscardHandler), nil, nil)
	if err := p.Setup(context.Background(), creds); err != nil {
		t.Fatal(err)
	}
	p.Close()
	if _, err := p.Query(context.Background(), "SELECT 1"); !errors.Is(err, ErrClosed) {
		t.Fatalf("Query() after close = %v, want ErrClosed", err)
	}
}

// Terraform's outputs are known long before the DuckDB container is up, and
// a re-run of setup stops the old container's step from counting.
func TestQueryWaitsForTheDuckDBContainer(t *testing.T) {
	r := &recorder{}
	deps := fakeDeps(r)
	release := make(chan struct{})
	deps.StartLocal = func(context.Context, terraform.Outputs) (compose.MySQLSecrets, error) {
		<-release
		return compose.MySQLSecrets{Generation: "g1"}, nil
	}
	p := New(deps, slog.New(slog.DiscardHandler), nil, nil)
	defer p.Close()
	done := make(chan error, 1)
	go func() { done <- p.Setup(context.Background(), creds) }()
	for { // wait until setup is in the step that starts the containers
		p.mu.Lock()
		running := p.steps[StepServices].Status == StatusRunning
		known := p.outputs != nil
		p.mu.Unlock()
		if running && known {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := p.Query(context.Background(), "SELECT 1"); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Query() while the containers start = %v, want ErrNotReady", err)
	}
	if got := p.QueryInfo(); got.Catalog != "" {
		t.Fatalf("QueryInfo() = %+v while the containers start, want none", got)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := p.Query(context.Background(), "SELECT 1"); err != nil {
		t.Fatalf("Query() after setup = %v", err)
	}
}

func TestQueryRunsOneAtATime(t *testing.T) {
	r := &recorder{}
	deps := fakeDeps(r)
	started, release := make(chan struct{}), make(chan struct{})
	deps.RunQuery = func(context.Context, terraform.Outputs, string) (query.Result, error) {
		close(started)
		<-release
		return query.Result{}, nil
	}
	p := New(deps, slog.New(slog.DiscardHandler), nil, nil)
	defer p.Close()
	if err := p.Setup(context.Background(), creds); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := p.Query(context.Background(), "SELECT 1"); done <- err }()
	<-started
	if _, err := p.Query(context.Background(), "SELECT 2"); !errors.Is(err, ErrQueryBusy) {
		t.Fatalf("second Query() = %v, want ErrQueryBusy", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// The guard is released once the first query ends.
	deps.RunQuery = func(context.Context, terraform.Outputs, string) (query.Result, error) { return query.Result{}, nil }
	p.deps = deps
	if _, err := p.Query(context.Background(), "SELECT 3"); err != nil {
		t.Fatalf("Query() after the first ended = %v", err)
	}
}

func TestTitlesCanBeOverridden(t *testing.T) {
	d := fakeDeps(&recorder{})
	d.Titles = map[StepID]string{StepDocker: "Wait for the task"}
	p := New(d, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	got := map[StepID]string{}
	for _, s := range p.StepStates() {
		got[s.ID] = s.Title
	}
	if got[StepDocker] != "Wait for the task" {
		t.Errorf("docker title = %q", got[StepDocker])
	}
	if got[StepCloud] != "Provision Confluent Cloud" {
		t.Errorf("a title without an override changed: %q", got[StepCloud])
	}
}

func TestDisableTableflowIsNothingWithoutADep(t *testing.T) {
	p := New(Deps{}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	if err := p.DisableTableflow(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// fakeConsole stands in for the console's backend: only which one it is matters here.
type fakeConsole struct{ console.Service }

func TestConsoleNeedsTheSchema(t *testing.T) {
	p := New(fakeDeps(&recorder{}), slog.New(slog.DiscardHandler), nil, nil)
	if _, err := p.Console(); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Console() = %v, want ErrNotReady", err)
	}
}

func TestConsoleIsReadyOnceTheSchemaIsInstalled(t *testing.T) {
	deps := fakeDeps(&recorder{})
	want := &fakeConsole{}
	deps.PrepareDB = func(context.Context, compose.MySQLSecrets) (Database, error) {
		return Database{Store: nopStore{}, Console: want, Closer: closerFunc(func() error { return nil })}, nil
	}
	// Setup stops after the schema step, and the console still works: the records
	// can be edited whether or not Debezium is up.
	deps.StartCDC = func(context.Context, terraform.Outputs, compose.MySQLSecrets) error {
		return errors.New("connect is down")
	}
	p := New(deps, slog.New(slog.DiscardHandler), nil, nil)
	defer p.Close()

	if err := p.Setup(context.Background(), creds); err == nil {
		t.Fatal("Setup() = nil, want the connector step to fail")
	}
	got, err := p.Console()
	if err != nil || got != console.Service(want) {
		t.Fatalf("Console() = %v, %v; want the one PrepareDB returned", got, err)
	}
}

func TestSetupAgainKeepsTheFirstConsoleAndConnection(t *testing.T) {
	var (
		mu     sync.Mutex
		made   []*fakeConsole
		closed []int
	)
	deps := fakeDeps(&recorder{})
	deps.PrepareDB = func(context.Context, compose.MySQLSecrets) (Database, error) {
		mu.Lock()
		defer mu.Unlock()
		i := len(made)
		c := &fakeConsole{}
		made = append(made, c)
		return Database{Store: nopStore{}, Console: c, Closer: closerFunc(func() error {
			mu.Lock()
			defer mu.Unlock()
			closed = append(closed, i)
			return nil
		})}, nil
	}
	p := New(deps, slog.New(slog.DiscardHandler), nil, nil)

	for range 2 {
		if err := p.Setup(context.Background(), creds); err != nil {
			t.Fatalf("Setup() = %v", err)
		}
	}
	if got, err := p.Console(); err != nil || got != console.Service(made[0]) {
		t.Fatalf("Console() = %v, %v; want the first one", got, err)
	}
	mu.Lock()
	if !slices.Equal(closed, []int{1}) {
		t.Errorf("closed pools = %v, want only the second", closed)
	}
	mu.Unlock()

	p.Close()
	if _, err := p.Console(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Console() after Close = %v, want ErrClosed", err)
	}
}

// gatedState is a simulation state store whose Claim, or Release, waits on a gate and ignores its
// context, as a call stuck below the SDK would.
type gatedState struct {
	*simstate.Memory
	claimGate, releaseGate chan struct{}
	claiming               chan struct{}
}

func (g *gatedState) Claim(ctx context.Context) (bool, error) {
	if g.claimGate != nil {
		g.claiming <- struct{}{}
		<-g.claimGate
	}
	return g.Memory.Claim(ctx)
}

// Release waits for its gate, and gives up when its context ends, as the DynamoDB store's calls do.
func (g *gatedState) Release(ctx context.Context) error {
	if g.releaseGate != nil {
		select {
		case <-g.releaseGate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return g.Memory.Release(ctx)
}

// stopWithin runs a stop and fails the test if it takes longer than d.
func stopWithin(t *testing.T, p *Pipeline, d time.Duration) (bool, error) {
	t.Helper()
	type result struct {
		was bool
		err error
	}
	done := make(chan result, 1)
	go func() { was, err := p.StopSimulation(); done <- result{was, err} }()
	select {
	case r := <-done:
		return r.was, r.err
	case <-time.After(d):
		t.Fatalf("a stop took longer than %v: it waited behind the start in flight", d)
		return false, nil
	}
}

func TestAStopDoesNotWaitBehindAStartThatIsStillLoading(t *testing.T) {
	p, store, state := simRig(t)
	store.loaded = make(chan struct{}, 1)
	store.hangLoad.Store(true)
	started := make(chan error, 1)
	go func() { _, err := p.StartSimulation(context.Background(), 5); started <- err }()
	<-store.loaded // the engine is reading the database, which takes as long as it takes

	was, err := stopWithin(t, p, 3*time.Second)
	if !was || err != nil {
		t.Errorf("stop = %v, %v: a start in flight is something stopped", was, err)
	}
	select {
	case err := <-started:
		if !errors.Is(err, ErrStartCancelled) {
			t.Errorf("the start ended with %v, want ErrStartCancelled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the start was not cancelled by the stop")
	}
	if p.SimStats().Running {
		t.Error("the engine started after the stop")
	}
	if running, _ := state.Running(context.Background()); running {
		t.Error("the stop left the claim held")
	}
	store.hangLoad.Store(false)
	if ok, err := p.StartSimulation(context.Background(), 5); !ok || err != nil {
		t.Errorf("a start after the cancelled one = %v, %v", ok, err)
	}
}

func TestAStopCancelsAStartThatIsStillClaiming(t *testing.T) {
	store, state := &tableStore{}, &gatedState{Memory: simstate.NewMemory(), claiming: make(chan struct{}, 1)}
	deps := fakeDeps(&recorder{})
	deps.PrepareDB = func(context.Context, compose.MySQLSecrets) (Database, error) {
		return Database{Store: store, Closer: closerFunc(func() error { return nil })}, nil
	}
	deps.SimState = state // setup claims nothing, so the gate is set only for the start
	p := New(deps, slog.New(slog.DiscardHandler), nil, nil)
	t.Cleanup(p.Close)
	if err := p.Setup(context.Background(), creds); err != nil {
		t.Fatal(err)
	}
	state.claimGate = make(chan struct{})
	started := make(chan error, 1)
	go func() { _, err := p.StartSimulation(context.Background(), 5); started <- err }()
	<-state.claiming // the claim is in flight, and stuck

	// A stop must not wait for it, even though the call below ignores its context.
	old := stopLockWait
	stopLockWait = 50 * time.Millisecond
	t.Cleanup(func() { stopLockWait = old })
	if was, err := stopWithin(t, p, 3*time.Second); !was || err != nil {
		t.Errorf("stop = %v, %v", was, err)
	}
	// The claim answers late, and wins. The start finds it was cancelled, gives the claim back and starts nothing.
	close(state.claimGate)
	select {
	case err := <-started:
		if !errors.Is(err, ErrStartCancelled) {
			t.Errorf("the start ended with %v, want ErrStartCancelled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the start never ended")
	}
	if p.SimStats().Running {
		t.Error("an engine started after the stop")
	}
	if running, _ := state.Running(context.Background()); running {
		t.Error("the late claim was kept: nobody could start the simulator again")
	}
}

func TestAStopThatCannotRecordItselfStillAnswersInTime(t *testing.T) {
	// The engine stops first and the record comes second, so a record that hangs is reported and
	// does not hold the stop for ever: it is bounded by the release timeout.
	store := &tableStore{}
	state := &gatedState{Memory: simstate.NewMemory()}
	deps := fakeDeps(&recorder{})
	deps.PrepareDB = func(context.Context, compose.MySQLSecrets) (Database, error) {
		return Database{Store: store, Closer: closerFunc(func() error { return nil })}, nil
	}
	deps.SimState = state
	p := New(deps, slog.New(slog.DiscardHandler), nil, nil)
	t.Cleanup(p.Close)
	if err := p.Setup(context.Background(), creds); err != nil {
		t.Fatal(err)
	}
	_, _ = p.StartSimulation(context.Background(), 5)
	state.releaseGate = make(chan struct{})
	t.Cleanup(func() { close(state.releaseGate) })
	was, err := stopWithin(t, p, 8*time.Second)
	if !was || !errors.Is(err, ErrStateNotRecorded) {
		t.Errorf("stop = %v, %v, want it reported as not recorded", was, err)
	}
	if p.SimStats().Running {
		t.Error("the engine kept running")
	}
}

func TestAClaimWhoseAnswerWasLostIsRecoveredByTheNextStart(t *testing.T) {
	// The claim commits, and the reply is lost: the caller sees an error, and the table says
	// running with no engine to match.
	lossy := &lossyState{Memory: simstate.NewMemory(), loseNext: true}
	deps := fakeDeps(&recorder{})
	deps.SimState = lossy
	p := New(deps, slog.New(slog.DiscardHandler), nil, nil)
	t.Cleanup(p.Close)
	if err := p.Setup(context.Background(), creds); err != nil {
		t.Fatal(err)
	}
	started, err := p.StartSimulation(context.Background(), 5)
	if started || !errors.Is(err, ErrStateUnavailable) {
		t.Fatalf("the start with a lost reply = %v, %v, want ErrStateUnavailable", started, err)
	}
	if running, _ := lossy.Running(context.Background()); !running {
		t.Fatal("the fake did not commit the claim: the test is not showing a lost reply")
	}
	if p.SimStats().Running {
		t.Fatal("an engine started on a claim that was not answered")
	}
	// The next start finds the record running and no engine here, resets it and claims again.
	if started, err := p.StartSimulation(context.Background(), 5); !started || err != nil {
		t.Fatalf("the next start = %v, %v: a lost reply would block starts until the task is replaced", started, err)
	}
	if !p.SimStats().Running {
		t.Error("the engine is not running after the recovered start")
	}
}

// lossyState commits a claim and then fails, once.
type lossyState struct {
	*simstate.Memory
	loseNext bool
}

func (l *lossyState) Claim(ctx context.Context) (bool, error) {
	won, err := l.Memory.Claim(ctx)
	if l.loseNext && won {
		l.loseNext = false
		return false, errors.New("read tcp: connection reset by peer")
	}
	return won, err
}
