package pipeline

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pims/internal/compose"
	"pims/internal/history"
	"pims/internal/simstate"
	"pims/internal/terraform"
)

// loadSink is a history.Sink that remembers every id it was given, how often, and can hold a write.
type loadSink struct {
	mu       sync.Mutex
	ids      map[string]int // "table/id" to the number of times it was written
	rows     int
	earliest time.Time
	err      error         // returned by every write while set
	gate     chan struct{} // when set, a write waits for it to be closed or for the context to end
	writing  chan struct{} // receives once for the first write
	once     sync.Once
	sleep    time.Duration
	panicAt  bool  // a write panics
	drop     int64 // the id of a patient to skip, as INSERT IGNORE skips a clash
}

func newLoadSink() *loadSink {
	return &loadSink{ids: map[string]int{}, writing: make(chan struct{})}
}

func (s *loadSink) write(ctx context.Context, table string, ids []int64) error {
	if s.panicAt {
		panic("sink exploded: patient Jane Quotedname")
	}
	s.once.Do(func() { close(s.writing) })
	if s.gate != nil {
		select {
		case <-s.gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if s.sleep > 0 {
		time.Sleep(s.sleep)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	for _, id := range ids {
		s.ids[table+"/"+string(rune(id))]++
		s.rows++
	}
	return nil
}

func (s *loadSink) EnsurePractices(context.Context) error { return nil }
func (s *loadSink) WritePatients(ctx context.Context, rows []history.Patient) error {
	var ids []int64
	for _, r := range rows {
		if r.ID != s.drop {
			ids = append(ids, r.ID)
		}
	}
	return s.write(ctx, "p", ids)
}
func (s *loadSink) WriteAppointments(ctx context.Context, rows []history.Appointment) error {
	ids := make([]int64, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	return s.write(ctx, "a", ids)
}
func (s *loadSink) WriteVisits(ctx context.Context, rows []history.Visit) error {
	ids := make([]int64, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	return s.write(ctx, "v", ids)
}
func (s *loadSink) ReserveIDs(context.Context, int64, int64, int64) error { return nil }
func (s *loadSink) CountRows(context.Context, int64, int64, int64) (history.RowCounts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var c history.RowCounts
	for k := range s.ids {
		switch k[0] {
		case 'p':
			c.Patients++
		case 'a':
			c.Appointments++
		case 'v':
			c.Visits++
		}
	}
	return c, nil
}
func (s *loadSink) Earliest(context.Context) (time.Time, error) { return s.earliest, nil }

func (s *loadSink) written() (distinct, rows int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.ids), s.rows
}

// A history small enough to load in a moment.
func tiny(c *history.Config) { c.Years, c.TotalPatients, c.InitialPatients = 1, 600, 200 }

func tinyTotal(t *testing.T, seed uint64, start time.Time) history.Plan {
	t.Helper()
	cfg := history.Config{Seed: seed, SimStart: start}
	tiny(&cfg)
	pl, err := history.Count(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return pl
}

type initRig struct {
	p      *Pipeline
	sink   *loadSink
	state  *spyState
	store  *tableStore
	events *eventLog
	logs   *safeBuffer
	now    time.Time
}

type eventLog struct {
	mu sync.Mutex
	ev []InitEvent
}

func (e *eventLog) add(x InitEvent) {
	e.mu.Lock()
	e.ev = append(e.ev, x)
	e.mu.Unlock()
}

func (e *eventLog) list() []InitEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]InitEvent(nil), e.ev...)
}

func (e *eventLog) last(name string) (InitEvent, bool) {
	l := e.list()
	for i := len(l) - 1; i >= 0; i-- {
		if l[i].Name == name {
			return l[i], true
		}
	}
	return InitEvent{}, false
}

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *safeBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// newInitRig is a pipeline with setup done over a loadSink and a Memory state. generation is the
// task id its MySQL has; preload puts a claim in the state before setup, as an earlier process left it.
func newInitRig(t *testing.T, generation string, preload *InitRecord, mod func(*loadSink)) (*initRig, *safeBuffer) {
	t.Helper()
	old := initProgressEvery
	initProgressEvery = time.Millisecond
	t.Cleanup(func() { initProgressEvery = old })
	r := &initRig{sink: newLoadSink(), state: &spyState{Memory: simstate.NewMemory()}, store: &tableStore{}, events: &eventLog{}, now: time.Date(2026, 12, 5, 14, 30, 0, 0, time.UTC)}
	if mod != nil {
		mod(r.sink)
	}
	if preload != nil {
		r.state.SetInitRecord(*preload)
	}
	deps := fakeDeps(&recorder{})
	deps.StartLocal = func(context.Context, terraform.Outputs) (compose.MySQLSecrets, error) {
		return compose.MySQLSecrets{Generation: generation}, nil
	}
	deps.PrepareDB = func(context.Context, compose.MySQLSecrets) (Database, error) {
		return Database{Store: r.store, History: r.sink, Closer: closerFunc(func() error { return nil })}, nil
	}
	deps.SimState = r.state
	deps.HistoryScale = tiny
	deps.Now = func() time.Time { return r.now }
	logs := &safeBuffer{}
	private := &safeBuffer{}
	deps.PrivateLog = slog.New(slog.NewTextHandler(private, nil))
	r.logs = logs
	r.p = New(deps, slog.New(slog.NewTextHandler(logs, nil)), nil, nil)
	r.p.SetInitHook(r.events.add)
	t.Cleanup(r.p.Close)
	if err := r.p.Setup(context.Background(), creds); err != nil {
		t.Fatal(err)
	}
	return r, private
}

// waitEvent waits for the load to announce how it ended: the state flips just before the event is sent.
func (r *initRig) waitEvent(t *testing.T, name string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		if _, ok := r.events.last(name); ok {
			return
		}
	}
	t.Fatalf("no %s event", name)
}

func (r *initRig) waitStatus(t *testing.T, want ...string) InitState {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		st := r.p.InitState()
		for _, w := range want {
			if st.Status == w {
				return st
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("init status = %q, want one of %v", st.Status, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestInitIsNotAvailableUntilSetupHasFinished(t *testing.T) {
	deps := fakeDeps(&recorder{})
	deps.PrepareDB = func(context.Context, compose.MySQLSecrets) (Database, error) {
		return Database{Store: nopStore{}, History: newLoadSink(), Closer: closerFunc(func() error { return nil })}, nil
	}
	p := New(deps, slog.New(slog.DiscardHandler), nil, nil)
	defer p.Close()
	if err := p.StartInit(context.Background()); !errors.Is(err, ErrNotReady) {
		t.Fatalf("before setup: %v, want ErrNotReady", err)
	}
	if st := p.InitState(); st.Ready || st.Status != InitNotStarted {
		t.Fatalf("state before setup = %+v", st)
	}
	// Setup that stops at the connector has not enabled Tableflow.
	deps.WaitSchemas = func(context.Context, terraform.Outputs) error { return errors.New("no schemas") }
	p2 := New(deps, slog.New(slog.DiscardHandler), nil, nil)
	defer p2.Close()
	if err := p2.Setup(context.Background(), creds); err == nil {
		t.Fatal("setup should have failed")
	}
	if err := p2.StartInit(context.Background()); !errors.Is(err, ErrInitNotReady) {
		t.Fatalf("with Tableflow off: %v, want ErrInitNotReady", err)
	}
}

func TestSetupNeverStartsTheLoad(t *testing.T) {
	r, _ := newInitRig(t, "g1", nil, nil)
	if st := r.p.InitState(); !st.Ready || st.Status != InitNotStarted {
		t.Fatalf("state after setup = %+v, want ready and not started", st)
	}
	time.Sleep(50 * time.Millisecond)
	if d, _ := r.sink.written(); d != 0 || len(r.events.list()) != 0 {
		t.Fatalf("setup wrote %d rows and sent %d events: nothing but a person starts the load", d, len(r.events.list()))
	}
}

func TestInitLoadsTheHistoryOnceAndSaysSoAfterwards(t *testing.T) {
	r, _ := newInitRig(t, "g1", nil, func(s *loadSink) { s.sleep = time.Millisecond })
	pl := tinyTotal(t, 1, time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := r.p.InitState(); st.Status != InitLoading {
		t.Fatalf("status right after the start = %q", st.Status)
	}
	st := r.waitStatus(t, InitDone)
	distinct, rows := r.sink.written()
	if int64(rows) != pl.Total || distinct != rows || st.Rows != pl.Total || st.Total != pl.Total || st.Month != st.Months || st.ElapsedMs <= 0 {
		t.Fatalf("wrote %d rows (%d distinct) of %d, state %+v", rows, distinct, pl.Total, st)
	}
	if st.From != "2025-12-05" || st.To != "2026-12-04" {
		t.Errorf("history %s to %s, want the year ending the day before the start", st.From, st.To)
	}
	if err := r.p.StartInit(context.Background()); !errors.Is(err, ErrInitialised) {
		t.Fatalf("a second press = %v, want ErrInitialised", err)
	}
	if d, _ := r.sink.written(); d != distinct {
		t.Fatal("a second press wrote rows")
	}
	rec, _ := r.state.InitRecord(context.Background())
	if rec.Status != simstate.InitDone || rec.Generation != "g1" || rec.Months != st.Months || rec.Start != "2026-12-05" {
		t.Fatalf("record = %+v", rec)
	}
	done, ok := r.events.last(EventInitDone)
	if !ok || done.State.Status != InitDone {
		t.Fatalf("no init:done event with the final state: %+v", done)
	}
}

func TestProgressEventsCarryRowsTotalAndPhase(t *testing.T) {
	r, _ := newInitRig(t, "g1", nil, func(s *loadSink) { s.sleep = 2 * time.Millisecond })
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(t, InitDone)
	var last int64 = -1
	var planning, loading, progress int
	for _, e := range r.events.list() {
		if e.Name != EventInitProgress {
			continue
		}
		progress++
		switch e.State.Phase {
		case history.PhasePlanning:
			planning++
		case history.PhaseLoading:
			loading++
			if e.State.Total <= 0 || e.State.Rows > e.State.Total || e.State.Rows < last {
				t.Fatalf("progress rows %d of %d after %d", e.State.Rows, e.State.Total, last)
			}
			last = e.State.Rows
		}
		if e.State.Status != InitLoading {
			t.Errorf("a progress event says %q", e.State.Status)
		}
	}
	if planning == 0 || loading < 3 || last <= 0 {
		t.Errorf("%d planning and %d loading events, last rows %d", planning, loading, last)
	}
	if _, ok := r.events.last(EventInitFailed); ok {
		t.Error("a load that finished sent init:failed")
	}
}

func TestConcurrentPressesStartOneLoad(t *testing.T) {
	r, _ := newInitRig(t, "g1", nil, func(s *loadSink) { s.gate = make(chan struct{}) })
	var started, running, initialised, other atomic.Int32
	var wg sync.WaitGroup
	for range 25 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch err := r.p.StartInit(context.Background()); {
			case err == nil:
				started.Add(1)
			case errors.Is(err, ErrInitRunning):
				running.Add(1)
			case errors.Is(err, ErrInitialised):
				initialised.Add(1)
			default:
				t.Errorf("unexpected error %v", err)
				other.Add(1)
			}
		}()
	}
	wg.Wait()
	if started.Load() != 1 || running.Load() != 24 {
		t.Fatalf("%d started, %d told it is running, %d initialised", started.Load(), running.Load(), initialised.Load())
	}
	close(r.sink.gate)
	r.waitStatus(t, InitDone)
	pl := tinyTotal(t, 1, time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	if d, rows := r.sink.written(); int64(rows) != pl.Total || d != rows {
		t.Fatalf("%d rows written (%d distinct), want %d once", rows, d, pl.Total)
	}
}

// Two presses can read "not initialised" together. The conditional write is what lets one through,
// and the other, finding the record moved, is told the load is on.
func TestAPressThatLosesTheConditionalWriteIsToldTheLoadIsOn(t *testing.T) {
	r, _ := newInitRig(t, "g1", nil, nil)
	rival := &rivalState{Memory: r.state.Memory}
	r.p.deps.SimState = rival
	err := r.p.StartInit(context.Background())
	if !errors.Is(err, ErrInitRunning) {
		t.Fatalf("err = %v, want ErrInitRunning", err)
	}
	if d, _ := r.sink.written(); d != 0 || r.p.InitState().Status == InitLoading {
		t.Fatal("the loser loaded rows")
	}
}

// rivalState lets another press claim the step between this one's read and its write.
type rivalState struct{ *simstate.Memory }

func (r *rivalState) InitRecord(ctx context.Context) (simstate.InitRecord, error) {
	rec, err := r.Memory.InitRecord(ctx)
	r.Memory.SetInitRecord(simstate.InitRecord{Status: simstate.InitLoading, Generation: "g1", Start: "2026-12-05", Seed: 1})
	return rec, err
}

func TestTheLoadAndTheSimulatorNeverRunTogether(t *testing.T) {
	r, _ := newInitRig(t, "g1", nil, func(s *loadSink) { s.gate = make(chan struct{}) })
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.p.StartSimulation(context.Background(), 5); !errors.Is(err, ErrInitRunning) {
		t.Fatalf("a simulation started during the load: %v", err)
	}
	close(r.sink.gate)
	r.waitStatus(t, InitDone)

	r2, _ := newInitRig(t, "g1", nil, nil)
	if started, err := r2.p.StartSimulation(context.Background(), 5); !started || err != nil {
		t.Fatalf("start = %v %v", started, err)
	}
	if err := r2.p.StartInit(context.Background()); !errors.Is(err, ErrSimulationRunning) {
		t.Fatalf("a load started during a simulation: %v", err)
	}
	if st := r2.p.InitState(); st.Status != InitNotStarted {
		t.Fatalf("a refused press left the state %q", st.Status)
	}
	rec, _ := r2.state.InitRecord(context.Background())
	if rec.Status != "" {
		t.Fatalf("a refused press claimed the step: %+v", rec)
	}
}

func TestStoppingStopsTheLoadAndAPressResumesIt(t *testing.T) {
	var progressed atomic.Int32
	r, _ := newInitRig(t, "g1", nil, func(s *loadSink) { s.sleep = 3 * time.Millisecond })
	pl := tinyTotal(t, 1, time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	for r.p.InitState().Rows < pl.Total/4 {
		time.Sleep(2 * time.Millisecond)
		progressed.Add(1)
	}
	was, err := stopWithin(t, r.p, 5*time.Second)
	if !was || err != nil {
		t.Fatalf("stop = %v %v, want it to have stopped a load", was, err)
	}
	st := r.p.InitState()
	if st.Status != InitStopped || st.Message == "" {
		t.Fatalf("after a stop: %+v", st)
	}
	rec, _ := r.state.InitRecord(context.Background())
	if rec.Status != simstate.InitStopped || rec.Months == 0 || rec.Months >= st.Months+1 {
		t.Fatalf("record after a stop = %+v", rec)
	}
	if e, ok := r.events.last(EventInitFailed); !ok || e.State.Status != InitStopped || e.State.Message != InitStoppedMessage {
		t.Fatalf("the stop was not announced: %+v", e)
	}
	_, rowsAtStop := r.sink.written()
	// Resumed by pressing Initialise again, from the months already written.
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatalf("resume: %v", err)
	}
	st = r.waitStatus(t, InitDone)
	distinct, rows := r.sink.written()
	if int64(distinct) != pl.Total || st.Rows != pl.Total {
		t.Fatalf("%d distinct rows and state rows %d, want %d", distinct, st.Rows, pl.Total)
	}
	// Only the month that was in flight is written twice, never the months before it.
	if again := rows - distinct; int64(again) > slices.Max(pl.MonthRows) || rows <= rowsAtStop {
		t.Fatalf("%d rows written twice", again)
	}
	if st := r.p.InitState(); st.ElapsedMs <= 0 {
		t.Fatalf("elapsed = %d", st.ElapsedMs)
	}
	// A second stop says nothing ran.
	if was, err := r.p.StopSimulation(); was || err != nil {
		t.Fatalf("a stop after the load = %v %v", was, err)
	}
}

func TestARestartMidLoadResumesFromTheCheckpoint(t *testing.T) {
	pl := tinyTotal(t, 77, time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	var rows int64
	for _, n := range pl.MonthRows[:5] {
		rows += n
	}
	// What a process that died leaves: loading, five months in, same task.
	r, _ := newInitRig(t, "g1", &InitRecord{Status: simstate.InitLoading, Generation: "g1", Start: "2026-12-04", Seed: 77, Months: 5, Rows: rows, ElapsedMs: 4000}, nil)
	if st := r.p.InitState(); st.Status != InitStopped || st.Rows != rows || st.Month != 5 || st.ElapsedMs != 4000 {
		t.Fatalf("state after a restart = %+v: a load with no process is a stopped one", st)
	}
	// The tables hold what those five months wrote, as a database would.
	errCut := errors.New("cut")
	cfg := history.Config{Seed: 77, SimStart: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)}
	tiny(&cfg)
	_, err := history.Run(context.Background(), history.Options{Config: cfg, Sink: r.sink, OnMonth: func(_ context.Context, months int, _ int64) error {
		if months == 5 {
			return errCut
		}
		return nil
	}})
	if !errors.Is(err, errCut) {
		t.Fatal(err)
	}
	_, before := r.sink.written()
	r.now = time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC) // a day later: the start date does not move
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := r.waitStatus(t, InitDone)
	_, after := r.sink.written()
	if written := after - before; int64(written) != pl.Total-rows {
		t.Fatalf("a resumed load wrote %d rows, want the %d after the checkpoint", written, pl.Total-rows)
	}
	if st.Rows != pl.Total || st.From != "2025-12-04" || st.To != "2026-12-03" || st.ElapsedMs < 4000 {
		t.Fatalf("state = %+v", st)
	}
	rec, _ := r.state.InitRecord(context.Background())
	if rec.Seed != 77 || rec.Start != "2026-12-04" || rec.Status != simstate.InitDone {
		t.Fatalf("record = %+v", rec)
	}
}

func TestARecordOfAnEarlierTaskNamesADatabaseThatIsGone(t *testing.T) {
	r, _ := newInitRig(t, "g2", &InitRecord{Status: simstate.InitDone, Generation: "g1", Start: "2026-01-01", Seed: 5, Months: 61, Rows: 100}, nil)
	if st := r.p.InitState(); st.Status != InitNotStarted || st.Rows != 0 {
		t.Fatalf("state = %+v: another task's history is not this database's", st)
	}
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatalf("a fresh task could not initialise: %v", err)
	}
	st := r.waitStatus(t, InitDone)
	rec, _ := r.state.InitRecord(context.Background())
	if rec.Generation != "g2" || rec.Months != st.Months || rec.Start != "2026-12-05" || rec.Seed == 5 {
		t.Fatalf("record = %+v", rec)
	}
}

func TestTheHistoryEndsBeforeTheFirstRowThatIsThere(t *testing.T) {
	// The seed wrote a visit on 3 December, and the press comes on the 5th.
	r, _ := newInitRig(t, "g1", nil, func(s *loadSink) { s.earliest = time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC) })
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := r.waitStatus(t, InitDone)
	if st.To != "2026-12-02" {
		t.Fatalf("history ends %s, want the day before the first row (2 December)", st.To)
	}
}

func TestTheStartDateIsTheSimulatorsNotTheWallClocks(t *testing.T) {
	// The clock the pipeline reads is its dependency, and the date comes from it alone.
	r, _ := newInitRig(t, "g1", nil, nil)
	r.now = time.Date(2031, 7, 1, 23, 59, 0, 0, time.UTC)
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := r.waitStatus(t, InitDone); st.To != "2031-06-30" {
		t.Fatalf("history ends %s", st.To)
	}
}

func TestAFailedLoadSaysOnlyAFixedSentenceAndCanBeResumed(t *testing.T) {
	const leak = "arn:aws:dynamodb:us-east-1:123456789012:table/pims-abc123-state AccessDenied"
	r, private := newInitRig(t, "g1", nil, func(s *loadSink) { s.err = errors.New(leak) })
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := r.waitStatus(t, InitFailed)
	if st.Message != InitFailedMessage {
		t.Fatalf("message = %q", st.Message)
	}
	r.waitEvent(t, EventInitFailed)
	e, ok := r.events.last(EventInitFailed)
	if !ok || e.State.Message != InitFailedMessage || e.State.Status != InitFailed {
		t.Fatalf("event = %+v", e)
	}
	for _, ev := range r.events.list() {
		if strings.Contains(ev.State.Message, "arn:") {
			t.Fatal("the cause reached an event")
		}
	}
	if !strings.Contains(private.String(), "AccessDenied") {
		t.Error("the cause did not reach the process log")
	}
	rec, _ := r.state.InitRecord(context.Background())
	if rec.Status != simstate.InitStopped {
		t.Fatalf("a failed load is unfinished and resumable: %+v", rec)
	}
	r.sink.mu.Lock()
	r.sink.err = nil
	r.sink.mu.Unlock()
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatalf("resume after a failure: %v", err)
	}
	r.waitStatus(t, InitDone)
}

func TestTheLoadDoesNotStartWhenTheStateTableCannotBeReached(t *testing.T) {
	r, _ := newInitRig(t, "g1", nil, nil)
	r.state.Err = errors.New("arn:aws:dynamodb:... AccessDenied")
	err := r.p.StartInit(context.Background())
	if !errors.Is(err, ErrInitStateUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "arn:") {
		t.Fatal("the cause is in the error")
	}
	if d, _ := r.sink.written(); d != 0 || r.p.InitState().Status != InitNotStarted {
		t.Fatal("something was loaded without a claim")
	}
}

func TestAStopWhileTheClaimIsBeingWrittenStartsNothing(t *testing.T) {
	r, _ := newInitRig(t, "g1", nil, nil)
	g := &gatedInit{Memory: r.state.Memory, hold: make(chan struct{}), held: make(chan struct{}, 1)}
	r.p.deps.SimState = g
	done := make(chan error, 1)
	go func() { done <- r.p.StartInit(context.Background()) }()
	<-g.held
	if was, err := stopWithin(t, r.p, 3*time.Second); !was || err != nil {
		t.Fatalf("stop = %v %v, want it to have stopped a start in flight", was, err)
	}
	close(g.hold)
	if err := <-done; !errors.Is(err, ErrStartCancelled) {
		t.Fatalf("the start = %v, want ErrStartCancelled", err)
	}
	if d, _ := r.sink.written(); d != 0 {
		t.Fatal("a cancelled start loaded rows")
	}
	rec, _ := g.Memory.InitRecord(context.Background())
	if rec.Status == simstate.InitLoading {
		t.Fatalf("the claim was left loading: %+v", rec)
	}
	if st := r.p.InitState(); st.Status == InitLoading {
		t.Fatal("state says loading")
	}
}

// gatedInit holds a read of the record until released, and ignores the context.
type gatedInit struct {
	*simstate.Memory
	hold, held chan struct{}
}

func (g *gatedInit) InitRecord(ctx context.Context) (simstate.InitRecord, error) {
	select {
	case g.held <- struct{}{}:
		<-g.hold
	default:
	}
	return g.Memory.InitRecord(ctx)
}

func TestClosingStopsTheLoadAndLeavesItResumable(t *testing.T) {
	r, _ := newInitRig(t, "g1", nil, func(s *loadSink) { s.gate = make(chan struct{}) })
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-r.sink.writing
	r.p.Close()
	rec, _ := r.state.InitRecord(context.Background())
	if rec.Status != simstate.InitStopped {
		t.Fatalf("record after Close = %+v", rec)
	}
	if err := r.p.StartInit(context.Background()); err == nil {
		t.Fatal("a closed pipeline started a load")
	}
}

func TestASimulationIsRefusedWhileTheHistoryIsPartWrittenAndStartsOnceItIsDone(t *testing.T) {
	r, _ := newInitRig(t, "g1", nil, func(s *loadSink) { s.sleep = 3 * time.Millisecond })
	pl := tinyTotal(t, 1, time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	for r.p.InitState().Rows < pl.Total/4 {
		time.Sleep(2 * time.Millisecond)
	}
	if was, err := stopWithin(t, r.p, 5*time.Second); !was || err != nil {
		t.Fatalf("stop = %v %v", was, err)
	}
	if st := r.p.InitState(); st.Status != InitStopped {
		t.Fatalf("status = %q, want stopped", st.Status)
	}
	// Stopped, with no load running: the claim alone must refuse the simulator.
	if started, err := r.p.StartSimulation(context.Background(), 5); started || !errors.Is(err, ErrInitUnfinished) {
		t.Fatalf("start beside a stopped history = %v %v, want ErrInitUnfinished", started, err)
	}
	if r.p.SimStats().Running {
		t.Fatal("the simulator started")
	}
	if rec, _ := r.state.Running(context.Background()); rec {
		t.Fatal("the refused start left a simulation claim")
	}
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(t, InitDone)
	if started, err := r.p.StartSimulation(context.Background(), 5); !started || err != nil {
		t.Fatalf("start after the history is done = %v %v", started, err)
	}
}

// stopInTheBackground runs a stop and returns what it answers.
func stopInTheBackground(p *Pipeline) chan bool {
	out := make(chan bool, 1)
	go func() { was, _ := p.StopSimulation(); out <- was }()
	return out
}

func TestAStopThatCameBeforeTheLoadWasInstalledStillEndsIt(t *testing.T) {
	old := stopLockWait
	stopLockWait = 5 * time.Second
	t.Cleanup(func() { stopLockWait = old })

	for _, stage := range []string{"locked", "claimed"} {
		t.Run(stage, func(t *testing.T) {
			r, _ := newInitRig(t, "g1", nil, func(s *loadSink) { s.gate = make(chan struct{}) })
			var stopped chan bool
			r.p.initHook = func(at string) {
				if at != stage {
					return
				}
				// The stop looks for a load while this start has none to show it, then waits for simMu.
				stopped = stopInTheBackground(r.p)
				time.Sleep(150 * time.Millisecond)
			}
			err := r.p.StartInit(context.Background())
			if err != nil && !errors.Is(err, ErrStartCancelled) {
				t.Fatalf("start: %v", err)
			}
			select {
			case was := <-stopped:
				if !was {
					t.Error("the stop said it stopped nothing")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the stop did not return")
			}
			// Whatever the start did, no load runs on, and the claim can be resumed.
			if r.p.initActive() {
				t.Fatal("a load is still running after the stop")
			}
			if st := r.p.InitState(); st.Status == InitLoading {
				t.Fatalf("state = %+v", st)
			}
			rec, _ := r.state.InitRecord(context.Background())
			if rec.Status == simstate.InitLoading {
				t.Fatalf("the claim was left loading: %+v", rec)
			}
		})
	}
}

func TestALoadThatEndsShortOfRowsFailsClosedAndTheCauseStaysPrivate(t *testing.T) {
	r, private := newInitRig(t, "g1", nil, func(s *loadSink) { s.drop = history.PatientIDBase + 3 })
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := r.waitStatus(t, InitFailed, InitDone)
	if st.Status != InitFailed || st.Message != InitFailedMessage {
		t.Fatalf("a load short of rows ended %+v, want failed with the fixed message", st)
	}
	rec, _ := r.state.InitRecord(context.Background())
	if rec.Status == simstate.InitDone || rec.Months != 0 {
		t.Fatalf("the claim = %+v, want it unfinished and back at month 0", rec)
	}
	r.waitEvent(t, EventInitFailed) // the cause is logged before the event
	if !strings.Contains(private.String(), "short of rows") || !strings.Contains(private.String(), "patients") {
		t.Errorf("the process log lacks the cause: %q", private.String())
	}
	r.waitEvent(t, EventInitFailed)
	if e, _ := r.events.last(EventInitFailed); strings.Contains(e.State.Message, "patients") {
		t.Errorf("failed event = %+v", e)
	}
	// The gap is gone (the clash cleared): pressing again starts over and reaches done.
	r.sink.mu.Lock()
	r.sink.drop = 0
	r.sink.mu.Unlock()
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(t, InitDone)
}

func TestALoadThatLostItsPlaceCannotOverwriteTheClaimOfANewerRun(t *testing.T) {
	r, _ := newInitRig(t, "g1", nil, func(s *loadSink) { s.gate = make(chan struct{}) })
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	mine, _ := r.state.InitRecord(context.Background())
	if mine.Run == "" {
		t.Fatalf("the claim has no run: %+v", mine)
	}
	// Another load takes over the claim while this one is held in its first write.
	newer := mine
	newer.Run, newer.Months, newer.Rows = "a-newer-run", 7, 1234
	if won, err := r.state.SetInit(context.Background(), mine, newer); !won || err != nil {
		t.Fatalf("takeover: %v %v", won, err)
	}
	close(r.sink.gate)
	st := r.waitStatus(t, InitFailed, InitDone)
	if st.Status != InitFailed {
		t.Fatalf("a load that lost its claim ended %q", st.Status)
	}
	if got, _ := r.state.InitRecord(context.Background()); got != newer {
		t.Fatalf("the stale load wrote over the newer claim: %+v, want %+v", got, newer)
	}
}

func TestEachPressGivesTheLoadItsOwnRun(t *testing.T) {
	r, _ := newInitRig(t, "g1", nil, func(s *loadSink) { s.sleep = 3 * time.Millisecond })
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	first, _ := r.state.InitRecord(context.Background())
	if _, err := stopWithin(t, r.p, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	second, _ := r.state.InitRecord(context.Background())
	if first.Run == "" || second.Run == "" || first.Run == second.Run {
		t.Fatalf("runs %q and %q, want two different names", first.Run, second.Run)
	}
	r.waitStatus(t, InitDone)
}

func TestAPanicInTheLoadEndsItAsAFailureAndTheProcessLivesOn(t *testing.T) {
	r, private := newInitRig(t, "g1", nil, func(s *loadSink) { s.panicAt = true })
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := r.waitStatus(t, InitFailed)
	if st.Message != InitFailedMessage {
		t.Fatalf("state = %+v", st)
	}
	r.waitEvent(t, EventInitFailed)
	if r.p.initActive() {
		t.Fatal("the run is still installed after the panic")
	}
	rec, _ := r.state.InitRecord(context.Background())
	if rec.Status != simstate.InitStopped {
		t.Fatalf("the claim = %+v, want stopped, so a press resumes", rec)
	}
	if !strings.Contains(private.String(), "Quotedname") {
		t.Error("the panic is not in the process log")
	}
	for _, ev := range r.events.list() {
		if strings.Contains(ev.State.Message, "Quotedname") {
			t.Fatal("the panic's text reached an event")
		}
	}
	if strings.Contains(r.logs.String(), "Quotedname") {
		t.Fatal("the panic's text reached the log")
	}
	// A press resumes, and a start of the simulator is refused while the history is unfinished.
	r.sink.mu.Lock()
	r.sink.panicAt = false
	r.sink.mu.Unlock()
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatalf("resume after a panic: %v", err)
	}
	r.waitStatus(t, InitDone)
}

// A panic after the load was recorded as done (here in the hook that tells the browser) is not a failure of
// the load: the record stays done, and a press says so.
func TestAPanicAfterTheLoadWasRecordedDoneLeavesItDone(t *testing.T) {
	r, private := newInitRig(t, "g1", nil, nil)
	r.p.SetInitHook(func(e InitEvent) {
		r.events.add(e)
		if e.Name == EventInitDone {
			panic("hook exploded")
		}
	})
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := r.waitStatus(t, InitDone)
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(private.String(), "hook exploded") && time.Now().Before(deadline); {
		time.Sleep(2 * time.Millisecond)
	}
	if !strings.Contains(private.String(), "hook exploded") {
		t.Fatal("the panic was not handled and logged")
	}
	if st.Message != "" || r.p.initActive() {
		t.Fatalf("state = %+v", st)
	}
	rec, _ := r.state.InitRecord(context.Background())
	if rec.Status != simstate.InitDone || rec.Months == 0 {
		t.Fatalf("the record = %+v, want done: the history is loaded", rec)
	}
	if got := r.p.InitState(); got.Status != InitDone || got.Message != "" {
		t.Fatalf("state after the panic = %+v", got)
	}
	if err := r.p.StartInit(context.Background()); !errors.Is(err, ErrInitialised) {
		t.Fatalf("a press after it = %v, want ErrInitialised", err)
	}
}

// stopAtClaimed runs a press of Initialise and, at the moment its claim is written and its load is not yet
// installed, a stop that has to give up on simMu. It returns what the press answered.
func stopAtClaimed(t *testing.T, r *initRig) error {
	t.Helper()
	old := stopLockWait
	stopLockWait = 5 * time.Second
	t.Cleanup(func() { stopLockWait = old })
	var stopped chan bool
	r.p.initHook = func(at string) {
		if at == "claimed" {
			stopped = stopInTheBackground(r.p)
			time.Sleep(150 * time.Millisecond)
		}
	}
	err := r.p.StartInit(context.Background())
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the stop did not return")
	}
	r.p.initHook = nil
	return err
}

// A stop that races the first press leaves no claim, not a stopped one with an empty history: that
// would refuse the simulator for a history that does not exist.
func TestAStopThatRacesTheFirstPressLeavesNoClaim(t *testing.T) {
	r, _ := newInitRig(t, "g1", nil, nil)
	if err := stopAtClaimed(t, r); !errors.Is(err, ErrStartCancelled) {
		t.Fatalf("the press = %v, want ErrStartCancelled", err)
	}
	rec, _ := r.state.InitRecord(context.Background())
	if rec.Status != "" || rec.Usable("g1") {
		t.Fatalf("the claim = %+v, want none", rec)
	}
	if st := r.p.InitState(); st.Status != InitNotStarted || st.Message != "" {
		t.Fatalf("state = %+v, want not started", st)
	}
	if started, err := r.p.StartSimulation(context.Background(), 5); !started || err != nil {
		t.Fatalf("the simulator after a stopped first press = %v, %v: an empty history must not block it", started, err)
	}
	if _, err := r.p.StopSimulation(); err != nil {
		t.Fatal(err)
	}
	if err := r.p.StartInit(context.Background()); err != nil {
		t.Fatalf("the next press: %v", err)
	}
	r.waitStatus(t, InitDone)
}

// A stop that races a press which resumes goes back to stopped with the months it had, and the process's
// copy of the claim agrees with the store's.
func TestAStopThatRacesAResumingPressKeepsTheMonthsAndTheProcessInSync(t *testing.T) {
	pre := InitRecord{Status: simstate.InitStopped, Generation: "g1", Start: "2026-12-05", Seed: 1, Months: 4, Rows: 1000, ElapsedMs: 50, Run: "old"}
	r, _ := newInitRig(t, "g1", &pre, nil)
	if err := stopAtClaimed(t, r); !errors.Is(err, ErrStartCancelled) {
		t.Fatalf("the press = %v, want ErrStartCancelled", err)
	}
	rec, _ := r.state.InitRecord(context.Background())
	if rec.Status != simstate.InitStopped || rec.Months != 4 || rec.Rows != 1000 {
		t.Fatalf("the claim = %+v, want stopped with its 4 months", rec)
	}
	r.p.mu.Lock()
	mine := r.p.init.rec
	r.p.mu.Unlock()
	if mine != rec {
		t.Fatalf("the process remembers %+v, the store has %+v", mine, rec)
	}
	if st := r.p.InitState(); st.Status != InitStopped || st.Month != 4 {
		t.Fatalf("state = %+v", st)
	}
}

func TestTheFailureHintSuggestsANewTask(t *testing.T) {
	if !strings.Contains(InitFailedMessage, "Press Initialise") || !strings.Contains(InitFailedMessage, "restart the demo's task") {
		t.Fatalf("InitFailedMessage = %q", InitFailedMessage)
	}
}
