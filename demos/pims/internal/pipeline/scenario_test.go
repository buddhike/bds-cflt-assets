package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pims/internal/anomaly"
	"pims/internal/compose"
	"pims/internal/query"
	"pims/internal/sim"
	"pims/internal/simstate"
	"pims/internal/terraform"
)

// scnFake is a store the scenario can play on: patients at every practice, and a count of what is written.
type scnFake struct {
	nopStore
	mu       sync.Mutex
	next     int64
	appts    int
	reminded int
	answered int
	resent   int
	fail     atomic.Bool
	explode  atomic.Bool // the same-day reminder panics
	slow     atomic.Bool // booking waits for its context to end
	inflight atomic.Int32
	overlap  atomic.Int32 // the most writers seen at once
}

// writer marks a write in flight, and counts the most there were at once.
func (s *scnFake) writer() func() {
	n := s.inflight.Add(1)
	for {
		m := s.overlap.Load()
		if n <= m || s.overlap.CompareAndSwap(m, n) {
			break
		}
	}
	return func() { s.inflight.Add(-1) }
}

func (s *scnFake) Load(context.Context, time.Time) (sim.Snapshot, error) {
	snap := sim.Snapshot{PatientPractices: map[int64]int64{}}
	id := int64(0)
	for _, pr := range sim.Practices() {
		for range 400 {
			id++
			snap.Patients = append(snap.Patients, id)
			snap.PatientPractices[id] = pr.ID
		}
	}
	return snap, nil
}

func (s *scnFake) InsertAppointment(ctx context.Context, _ sim.Appointment) (int64, error) {
	defer s.writer()()
	if s.slow.Load() {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	if s.fail.Load() {
		return 0, errors.New("mysql is gone")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	s.appts++
	return s.next, nil
}

func (s *scnFake) SendReminder(context.Context, int64, time.Time, time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reminded++
	return nil
}

func (s *scnFake) ConfirmAppointment(context.Context, int64, time.Time, time.Time) error {
	if s.fail.Load() {
		return errors.New("mysql is gone")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answered++
	return nil
}

func (s *scnFake) ResendReminder(context.Context, int64, time.Time, time.Time) error {
	defer s.writer()()
	if s.explode.Load() {
		panic("store exploded: patient Jane Quotedname")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resent++
	return nil
}

// counts are what the scenario wrote: the seed's own appointment, written by setup, is not counted.
func (s *scnFake) counts() (appts, answered, resent int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appts - 1, s.answered, s.resent
}

// wallClock is the wall clock the scenario's own is paced by.
type wallClock struct {
	mu sync.Mutex
	t  time.Time
}

func (w *wallClock) now() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.t }
func (w *wallClock) add(d time.Duration) {
	w.mu.Lock()
	w.t = w.t.Add(d)
	w.mu.Unlock()
}

type scnRig struct {
	p      *Pipeline
	store  *scnFake
	state  *spyState
	wall   *wallClock
	logs   *safeBuffer
	priv   *safeBuffer
	events *scnEvents

	queries atomic.Int32 // checks that reached the DuckDB container
	active  atomic.Int32 // checks inside it now
	maxSeen atomic.Int32
	sqls    chan string
	result  atomic.Value // func() (query.Result, error)
}

type scnEvents struct {
	mu sync.Mutex
	ev []ScenarioEvent
}

func (e *scnEvents) add(x ScenarioEvent) { e.mu.Lock(); e.ev = append(e.ev, x); e.mu.Unlock() }
func (e *scnEvents) count(name string) (n int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, x := range e.ev {
		if x.Name == name {
			n++
		}
	}
	return
}

// newScnRig is a pipeline with setup done, the history recorded as loaded (unless mod says otherwise)
// and the scenario's clocks and check pace made fast. The check's query is answered by r.result.
func newScnRig(t *testing.T, mod func(*simstate.InitRecord)) *scnRig {
	t.Helper()
	r := &scnRig{store: &scnFake{}, state: &spyState{Memory: simstate.NewMemory()}, logs: &safeBuffer{}, priv: &safeBuffer{}, events: &scnEvents{},
		wall: &wallClock{t: time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)}, sqls: make(chan string, 100)}
	rec := simstate.InitRecord{Status: simstate.InitDone, Generation: "g1", Start: "2026-12-05", Seed: 9, Months: 12, Rows: 100}
	if mod != nil {
		mod(&rec)
	}
	r.state.SetInitRecord(rec)
	oldEvery, oldLag, oldWarm, oldFresh := AnomalyEvery, TableflowLag, scenarioWarmup, anomalyFresh
	AnomalyEvery, TableflowLag, scenarioWarmup, anomalyFresh = time.Hour, 3*time.Minute, 4*time.Minute, 5*time.Second
	t.Cleanup(func() { AnomalyEvery, TableflowLag, scenarioWarmup, anomalyFresh = oldEvery, oldLag, oldWarm, oldFresh })
	r.result.Store(func() (query.Result, error) { return query.Result{}, nil })
	deps := fakeDeps(&recorder{})
	deps.PrepareDB = func(context.Context, compose.MySQLSecrets) (Database, error) {
		return Database{Store: r.store, History: newLoadSink(), Closer: closerFunc(func() error { return nil })}, nil
	}
	deps.SimState = r.state
	deps.Wall = r.wall.now
	deps.HistoryScale = tiny
	deps.PrivateLog = slog.New(slog.NewTextHandler(r.priv, nil))
	deps.RunQuery = func(ctx context.Context, o terraform.Outputs, sql string) (query.Result, error) {
		r.queries.Add(1)
		n := r.active.Add(1)
		defer r.active.Add(-1)
		for {
			m := r.maxSeen.Load()
			if n <= m || r.maxSeen.CompareAndSwap(m, n) {
				break
			}
		}
		r.sqls <- sql
		return r.result.Load().(func() (query.Result, error))()
	}
	r.p = New(deps, slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})), nil, nil)
	r.p.SetScenarioHook(r.events.add)
	t.Cleanup(r.p.Close)
	if err := r.p.Setup(context.Background(), creds); err != nil {
		t.Fatal(err)
	}
	return r
}

// playTo moves the wall clock until the scenario's reads at, then waits for the run to catch up.
func (r *scnRig) playTo(t *testing.T, at time.Duration) {
	t.Helper()
	day := r.p.ScenarioState().ScenarioStats
	for r.p.scn.run.ClockAt(r.wall.now()).Before(r.p.scn.run.Day().Add(at)) {
		r.wall.add(5 * time.Second)
	}
	_ = day
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := r.p.ScenarioState()
		if st.Clock.IsZero() || !st.Clock.Before(r.p.scn.run.Day().Add(at)) {
			// The run wrote what is due when it ticked at or after this clock.
			time.Sleep(450 * time.Millisecond)
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the scenario's clock did not reach the time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPageLoadNeverStartsTheScenario(t *testing.T) {
	r := newScnRig(t, nil)
	for range 5 {
		st := r.p.ScenarioState()
		if st.Status != ScenarioIdle || st.Running || !st.Available || st.Reason != "" {
			t.Fatalf("state before a press = %+v", st)
		}
		if rep := r.p.AnomalyReport(); rep != nil {
			t.Fatalf("a report with no scenario: %+v", rep)
		}
	}
	if a, _, _ := r.store.counts(); a != 0 || r.state.Memory == nil {
		t.Fatalf("%d appointments written by reading the state", a)
	}
	if rec, _ := r.state.ScenarioRecord(context.Background()); rec.Status != "" {
		t.Fatalf("the claim moved without a press: %+v", rec)
	}
	if _, err := r.p.CheckAnomaly(context.Background()); !errors.Is(err, ErrNoScenario) {
		t.Fatalf("a check with no scenario: %v, want ErrNoScenario", err)
	}
	if _, err := r.p.SetScenarioFail(context.Background(), true); !errors.Is(err, ErrNoScenario) {
		t.Fatalf("a toggle with no scenario: %v", err)
	}
}

func TestStartTuesdayPlaysTheFirstTuesdayAndRecordsIt(t *testing.T) {
	r := newScnRig(t, nil)
	st, err := r.p.StartScenario(context.Background(), true, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The history ends on the 4th, the simulator starts on a Saturday, and the first Tuesday is the 8th.
	if st.Status != ScenarioPlaying || !st.Running || st.Day != "2026-12-08" || !st.Fail || st.Locked || st.Speed != sim.DefaultScenarioSpeed ||
		!st.Clock.Equal(time.Date(2026, 12, 8, 7, 30, 0, 0, time.UTC)) || !st.FailAt.Equal(time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)) || st.Available {
		t.Fatalf("state = %+v", st)
	}
	rec, _ := r.state.ScenarioRecord(context.Background())
	if rec.Status != simstate.ScenarioRunning || rec.Generation != "g1" || rec.Day != "2026-12-08" || !rec.Fail || rec.Run == "" || rec.StartedMs == 0 {
		t.Fatalf("record = %+v", rec)
	}
	if a, _, _ := r.store.counts(); a != st.Appointments || a < 100 {
		t.Fatalf("%d appointments written, state says %d", a, st.Appointments)
	}
	// A second start, from another tab, is told it is running.
	if _, err := r.p.StartScenario(context.Background(), false, 0); !errors.Is(err, ErrScenarioRunning) {
		t.Fatalf("second start: %v, want ErrScenarioRunning", err)
	}
	if after, _ := r.state.ScenarioRecord(context.Background()); after != rec {
		t.Fatalf("the loser moved the record: %+v then %+v", rec, after)
	}
	if r.p.ScenarioState().Fail != true {
		t.Fatal("the loser's choice was applied")
	}

	// Stop ends it for everyone and keeps the day, so the next one is the following Tuesday.
	if was, err := r.p.StopSimulation(); !was || err != nil {
		t.Fatalf("StopSimulation = %v, %v", was, err)
	}
	if got := r.p.ScenarioState(); got.Status != ScenarioStopped || got.Running || !got.Available {
		t.Fatalf("after the stop: %+v", got)
	}
	if rec, _ := r.state.ScenarioRecord(context.Background()); rec.Status != simstate.ScenarioStopped || rec.Day != "2026-12-08" {
		t.Fatalf("record after the stop = %+v", rec)
	}
	if was, err := r.p.StopSimulation(); was || err != nil {
		t.Fatalf("second stop = %v, %v", was, err)
	}
	st, err = r.p.StartScenario(context.Background(), false, 0)
	if err != nil || st.Day != "2026-12-15" || st.Fail {
		t.Fatalf("second run: %+v, %v", st, err)
	}
}

func TestConcurrentStartsMakeOneRun(t *testing.T) {
	r := newScnRig(t, nil)
	var wins, running atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := r.p.StartScenario(context.Background(), false, 0)
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, ErrScenarioRunning):
				running.Add(1)
			default:
				t.Errorf("start: %v", err)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 || running.Load() != 7 {
		t.Fatalf("%d runs started, %d refused as running", wins.Load(), running.Load())
	}
	// One booking: every appointment of the day was written once.
	if a, _, _ := r.store.counts(); a != r.p.ScenarioState().Appointments {
		t.Fatalf("%d appointments for a day of %d", a, r.p.ScenarioState().Appointments)
	}
}

func TestScenarioFollowsTheSimulatorsRules(t *testing.T) {
	// Not before the history is done.
	for _, status := range []string{simstate.InitStopped, simstate.InitLoading} {
		r := newScnRig(t, func(rec *simstate.InitRecord) { rec.Status = status })
		if st := r.p.ScenarioState(); st.Available || st.Reason != ErrScenarioNoHistory.Error() {
			t.Fatalf("%s history: state = %+v", status, st)
		}
		if _, err := r.p.StartScenario(context.Background(), false, 0); !errors.Is(err, ErrScenarioNoHistory) {
			t.Fatalf("%s history: %v, want ErrScenarioNoHistory", status, err)
		}
		if a, _, _ := r.store.counts(); a != 0 {
			t.Fatalf("%d appointments written for a refused start", a)
		}
	}
	// Nor from a record of another task's database.
	r := newScnRig(t, func(rec *simstate.InitRecord) { rec.Generation = "gone" })
	if _, err := r.p.StartScenario(context.Background(), false, 0); !errors.Is(err, ErrScenarioNoHistory) {
		t.Fatalf("another task's history: %v", err)
	}
	// Not while the simulator runs, and the simulator is not started during the scenario.
	r = newScnRig(t, nil)
	if started, err := r.p.StartSimulation(context.Background(), 1); !started || err != nil {
		t.Fatalf("start the simulator: %v, %v", started, err)
	}
	if _, err := r.p.StartScenario(context.Background(), false, 0); !errors.Is(err, ErrScenarioSimulating) {
		t.Fatalf("scenario beside the simulator: %v", err)
	}
	if st := r.p.ScenarioState(); st.Available || st.Reason != ErrScenarioSimulating.Error() {
		t.Fatalf("state beside the simulator = %+v", st)
	}
	if _, err := r.p.StopSimulation(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.p.StartScenario(context.Background(), false, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := r.p.StartSimulation(context.Background(), 1); !errors.Is(err, ErrScenarioActive) {
		t.Fatalf("simulator beside the scenario: %v, want ErrScenarioActive", err)
	}
	if err := r.p.StartInit(context.Background()); !errors.Is(err, ErrScenarioActive) {
		t.Fatalf("initialise beside the scenario: %v, want ErrScenarioActive", err)
	}
	if r.p.SimStats().Running {
		t.Fatal("the simulator is running beside the scenario")
	}
}

func TestScenarioRefusesWhileTheHistoryLoads(t *testing.T) {
	// A load in progress holds simMu's other half: p.init.run.
	r := newScnRig(t, nil)
	r.p.mu.Lock()
	r.p.init.run = &initRun{cancel: func() {}, done: make(chan struct{})}
	r.p.mu.Unlock()
	if _, err := r.p.StartScenario(context.Background(), false, 0); !errors.Is(err, ErrInitRunning) {
		t.Fatalf("scenario during the load: %v, want ErrInitRunning", err)
	}
	r.p.mu.Lock()
	r.p.init.run = nil
	r.p.mu.Unlock()
}

func TestScenarioNeedsSetupAndTheStateTable(t *testing.T) {
	deps := fakeDeps(&recorder{})
	p := New(deps, slog.New(slog.DiscardHandler), nil, nil)
	defer p.Close()
	if _, err := p.StartScenario(context.Background(), false, 0); !errors.Is(err, ErrNotReady) {
		t.Fatalf("before setup: %v, want ErrNotReady", err)
	}
	r := newScnRig(t, nil)
	r.state.Err = errors.New("AccessDenied arn:aws:iam::123456789012:role/pims-task on table pims-state")
	_, err := r.p.StartScenario(context.Background(), false, 0)
	if !errors.Is(err, ErrScenarioStateUnavailable) {
		t.Fatalf("a state table that cannot be reached: %v, want ErrScenarioStateUnavailable", err)
	}
	for _, text := range []string{err.Error(), r.logs.String()} {
		if strings.Contains(text, "arn:") || strings.Contains(text, "123456789012") || strings.Contains(text, "pims-state") {
			t.Fatalf("AWS text reached an answer or the log panel: %s", text)
		}
	}
	if a, _, _ := r.store.counts(); a != 0 {
		t.Fatalf("%d appointments written with no claim", a)
	}
	// A claim that cannot be written leaves no run.
	if st := r.p.ScenarioState(); st.Status != ScenarioIdle {
		t.Fatalf("state = %+v", st)
	}
}

func TestStaleRunningRecordIsTakenOver(t *testing.T) {
	r := newScnRig(t, nil)
	r.state.SetScenarioRecord(simstate.ScenarioRecord{Status: simstate.ScenarioRunning, Generation: "g1", Run: "old", Day: "2026-12-08", Speed: 6})
	st, err := r.p.StartScenario(context.Background(), false, 0)
	if err != nil || st.Day != "2026-12-15" {
		t.Fatalf("take over: %+v, %v", st, err)
	}
}

func TestFailureToggleChangesUntilEightForEveryone(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, sim.MaxScenarioSpeed); err != nil {
		t.Fatal(err)
	}
	st, err := r.p.SetScenarioFail(context.Background(), true)
	if err != nil || !st.Fail {
		t.Fatalf("toggle on: %+v, %v", st, err)
	}
	if rec, _ := r.state.ScenarioRecord(context.Background()); !rec.Fail || rec.Status != simstate.ScenarioRunning {
		t.Fatalf("the toggle was not recorded: %+v", rec)
	}
	if st, err = r.p.SetScenarioFail(context.Background(), false); err != nil || st.Fail {
		t.Fatalf("toggle off: %+v, %v", st, err)
	}
	r.playTo(t, 8*time.Hour+5*time.Minute)
	if _, err := r.p.SetScenarioFail(context.Background(), true); !errors.Is(err, sim.ErrScenarioTooLate) {
		t.Fatalf("after 08:00: %v, want ErrScenarioTooLate", err)
	}
	if st := r.p.ScenarioState(); st.Fail || !st.Locked {
		t.Fatalf("state = %+v", st)
	}
	if rec, _ := r.state.ScenarioRecord(context.Background()); rec.Fail {
		t.Fatal("the record moved after the lock")
	}
	if _, answered, resent := r.store.counts(); resent == 0 || answered == 0 {
		t.Fatalf("with the failure off the batch was not sent: %d reminders, %d answers", resent, answered)
	}
}

func TestFailureSuppressesTheDemoPracticesBatch(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), true, sim.MaxScenarioSpeed); err != nil {
		t.Fatal(err)
	}
	r.playTo(t, 9*time.Hour)
	if st := r.p.ScenarioState(); st.Suppressed == 0 || !st.Fail || !st.Locked {
		t.Fatalf("state = %+v", st)
	}
}

func TestStoppingAStartInFlightGivesTheClaimBack(t *testing.T) {
	r := newScnRig(t, nil)
	r.store.fail.Store(true)
	_, err := r.p.StartScenario(context.Background(), false, 0)
	if !errors.Is(err, ErrScenarioDatabase) {
		t.Fatalf("a database that fails: %v, want ErrScenarioDatabase", err)
	}
	if rec, _ := r.state.ScenarioRecord(context.Background()); rec.Status != simstate.ScenarioStopped {
		t.Fatalf("a failed start left the claim: %+v", rec)
	}
	if st := r.p.ScenarioState(); st.Status != ScenarioIdle || !st.Available {
		t.Fatalf("state = %+v", st)
	}
	r.store.fail.Store(false)
	if _, err := r.p.StartScenario(context.Background(), false, 0); err != nil {
		t.Fatalf("a start after a failed one: %v", err)
	}
}

func TestScenarioEndedByDatabaseErrorsSaysSo(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, sim.MaxScenarioSpeed); err != nil {
		t.Fatal(err)
	}
	r.store.fail.Store(true)
	r.wall.add(2 * time.Hour) // far past the batch
	st := r.waitEnded(t)      // fails if the scenario keeps playing against a database that fails
	if st.Status != ScenarioFailed || st.Message != ScenarioFailedMessage || !st.Available {
		t.Fatalf("state = %+v", st)
	}
	if rec, _ := r.state.ScenarioRecord(context.Background()); rec.Status != simstate.ScenarioStopped {
		t.Fatalf("record = %+v", rec)
	}
	if strings.Contains(r.logs.String(), "mysql is gone") || !strings.Contains(r.priv.String(), "mysql is gone") {
		t.Fatalf("the cause belongs in the process log only:\nlog panel: %s\nprocess: %s", r.logs.String(), r.priv.String())
	}
}

// flaggedResult is what the query returns for a practice whose two nine o'clock blocks fall short.
func flaggedResult() query.Result {
	s := func(v string) *string { return &v }
	cols := []string{"kind", "practice_id", "practice", "tod", "n", "confirmed", "baseline", "baseline_days", "upcoming", "watched", "flagged", "patient", "phone", "sched_min", "provider"}
	blk := func(tod, n, c string) []*string {
		return []*string{s("block"), s("1"), s("Riverside Family Practice"), s(tod), s(n), s(c), s("0.78"), s("24"), s("true"), s("true"), s("true"), nil, nil, nil, nil}
	}
	pat := func(tod, who, min string) []*string {
		return []*string{s("patient"), s("1"), s("Riverside Family Practice"), s(tod), nil, nil, nil, nil, nil, nil, nil, s(who), s("5035550101"), s(min), s("Dr Amelia Hart")}
	}
	rows := [][]*string{blk("540", "14", "4"), blk("570", "14", "5"), pat("540", "Ann Lee", "540"), pat("570", "Bo Wu", "570")}
	return query.Result{Columns: cols, Rows: rows, TotalRows: len(rows), ElapsedMs: 40}
}

// flagged is flaggedResult with the rest of the day's appointments in a block of another practice, so the
// tables hold as many as the scenario booked, as they do once Tableflow has committed the lot.
func (r *scnRig) flagged() query.Result {
	res := flaggedResult()
	r.p.mu.Lock()
	want := r.p.scn.run.Stats().Appointments
	r.p.mu.Unlock()
	return padTo(res, want)
}

func padTo(res query.Result, want int) query.Result {
	s := func(v string) *string { return &v }
	have := 0
	for _, row := range res.Rows {
		if *row[0] == "block" {
			n, _ := strconv.Atoi(*row[4])
			have += n
		}
	}
	if rest := want - have; rest > 0 {
		confirmed := rest * 4 / 5
		res.Rows = append(res.Rows, []*string{s("block"), s("2"), s("Lakeshore Medical"), s("720"), s(strconv.Itoa(rest)), s(strconv.Itoa(confirmed)), s("0.8"), s("24"), s("false"), s("false"), s("false"), nil, nil, nil, nil})
		res.TotalRows = len(res.Rows)
	}
	return res
}

func TestTheCheckLoopRunsOneQueryAtATimeAndSharesItsResult(t *testing.T) {
	r := newScnRig(t, nil)
	AnomalyEvery = 20 * time.Millisecond // before the start: the loop reads it once
	gate := make(chan struct{})
	r.result.Store(func() (query.Result, error) { <-gate; return r.flagged(), nil })
	if _, err := r.p.StartScenario(context.Background(), true, 6); err != nil {
		t.Fatal(err)
	}
	// Past the warm-up, with the scenario's clock at 08:20 and the data read as of 08:02.
	r.wall.add(5 * time.Minute)
	for r.queries.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	// While the loop's query is in the container, twenty viewers press Check now.
	var wg sync.WaitGroup
	reports := make([]anomaly.Report, 20)
	for i := range reports {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rep, err := r.p.CheckAnomaly(context.Background())
			if err != nil {
				t.Errorf("check %d: %v", i, err)
			}
			reports[i] = rep
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(gate)
	wg.Wait()
	if got := r.maxSeen.Load(); got != 1 {
		t.Fatalf("%d queries ran at once, want one", got)
	}
	for i, rep := range reports {
		if rep.Status != "ok" || rep.Flagged != 1 || !rep.CheckedAt.Equal(reports[0].CheckedAt) {
			t.Fatalf("report %d = %+v: everybody should get the one result", i, rep)
		}
	}
	// A press within five seconds is the cached result, with no new query.
	time.Sleep(60 * time.Millisecond) // a loop check that was due joins the cached result or waits its turn
	before := r.queries.Load()
	again, err := r.p.CheckAnomaly(context.Background())
	if err != nil || r.queries.Load() != before || again.CheckedAt.Before(reports[0].CheckedAt) {
		t.Fatalf("a press right after a check ran %d new queries (err %v)", r.queries.Load()-before, err)
	}
	// Older than five seconds, it asks again.
	r.wall.add(10 * time.Second)
	if _, err := r.p.CheckAnomaly(context.Background()); err != nil || r.queries.Load() == before {
		t.Fatalf("a stale cache was served (err %v)", err)
	}
	// State and the event stream carry the result.
	if rep := r.p.AnomalyReport(); rep == nil || rep.Status != "ok" {
		t.Fatalf("AnomalyReport = %+v", rep)
	}
	if r.events.count(EventAnomalyResult) == 0 || r.events.count(EventScenario) == 0 {
		t.Fatalf("events: %d results, %d states", r.events.count(EventAnomalyResult), r.events.count(EventScenario))
	}
}

func TestCheckReportsWhatTheScenarioKnows(t *testing.T) {
	r := newScnRig(t, nil)
	r.result.Store(func() (query.Result, error) { return r.flagged(), nil })
	if _, err := r.p.StartScenario(context.Background(), true, 6); err != nil {
		t.Fatal(err)
	}
	// Four minutes in, past the warm-up: the clock reads 07:54 and the data as of 07:36.
	r.wall.add(5 * time.Minute) // 30 scenario minutes: 08:00
	rep, err := r.p.CheckAnomaly(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	if !rep.Clock.Equal(day.Add(8*time.Hour)) || !rep.AsOf.Equal(day.Add(7*time.Hour+42*time.Minute)) || rep.LagMinutes != 18 {
		t.Fatalf("clock %s, as of %s, lag %d", rep.Clock, rep.AsOf, rep.LagMinutes)
	}
	if !strings.Contains(rep.Freshness, "3 minutes") || !strings.Contains(rep.Freshness, "07:42") || !strings.Contains(rep.Freshness, "08:00") {
		t.Errorf("freshness = %q", rep.Freshness)
	}
	// The query is the fixed one, over the catalog's tables, as of the scenario's clock.
	sql := <-r.sqls
	for _, want := range []string{`tableflow."lkc-1".appointments`, `tableflow."lkc-1".patients`, `tableflow."lkc-1".practices`, "to_seconds(27720)", "DATE '2026-12-08'"} {
		if !strings.Contains(sql, want) {
			t.Errorf("the query lacks %q", want)
		}
	}
	if strings.Contains(strings.ToLower(sql), "now()") || strings.Contains(strings.ToLower(sql), "current_date") {
		t.Error("the query reads the wall clock")
	}
	if rep.FailureBeganAt == nil || !rep.FailureBeganAt.Equal(day.Add(8*time.Hour)) || rep.SinceFailureMinutes == nil || *rep.SinceFailureMinutes != 0 {
		t.Errorf("failure began %v, since %v", rep.FailureBeganAt, rep.SinceFailureMinutes)
	}
	// The live check flagged at 08:00 on the clock, as of 07:42; the first whole hour at or after that is 08:00.
	c := rep.Contrast
	if c.LiveFlaggedAt == nil || c.HourlyFlaggedAt == nil || c.GapMinutes == nil || !c.HourlyNextAt.Equal(day.Add(9*time.Hour)) {
		t.Fatalf("contrast = %+v", c)
	}
	// Later the flag is remembered: the first flag stays the first.
	r.wall.add(10 * time.Minute)
	r.wall.add(10 * time.Second)
	later, err := r.p.CheckAnomaly(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !later.Contrast.LiveFlaggedAt.Equal(*c.LiveFlaggedAt) || *later.SinceFailureMinutes != 61 {
		t.Errorf("later contrast = %+v, since %v", later.Contrast, later.SinceFailureMinutes)
	}
	if !later.Contrast.HourlyNextAt.Equal(day.Add(10 * time.Hour)) {
		t.Errorf("next hourly = %s", later.Contrast.HourlyNextAt)
	}
}

func TestContrastUsesTheNextWholeHour(t *testing.T) {
	r := newScnRig(t, nil)
	r.result.Store(func() (query.Result, error) { return r.flagged(), nil })
	if _, err := r.p.StartScenario(context.Background(), true, 6); err != nil {
		t.Fatal(err)
	}
	r.wall.add(7 * time.Minute) // 08:12 on the clock, the data as of 07:54
	rep, _ := r.p.CheckAnomaly(context.Background())
	day := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	c := rep.Contrast
	if c.HourlyFlaggedAt == nil || !c.HourlyFlaggedAt.Equal(day.Add(8*time.Hour)) {
		t.Fatalf("hourly flagged at %v for data as of %s", c.HourlyFlaggedAt, rep.AsOf)
	}
	// The same flag seen as of 08:05 would be the 09:00 refresh's.
	r.p.mu.Lock()
	r.p.scn.first = &firstFlag{clock: day.Add(8*time.Hour + 23*time.Minute), asOf: day.Add(8*time.Hour + 5*time.Minute)}
	r.p.scn.report = nil
	r.p.mu.Unlock()
	r.wall.add(time.Minute)
	rep, _ = r.p.CheckAnomaly(context.Background())
	c = rep.Contrast
	if !c.HourlyFlaggedAt.Equal(day.Add(9*time.Hour)) || *c.GapMinutes != 37 || !c.LiveFlaggedAt.Equal(day.Add(8*time.Hour+23*time.Minute)) {
		t.Fatalf("contrast = hourly %v, gap %v, live %v", c.HourlyFlaggedAt, c.GapMinutes, c.LiveFlaggedAt)
	}
}

func TestCheckWaitsForTableflowBeforeItReadsAnything(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	rep, err := r.p.CheckAnomaly(context.Background())
	if err != nil || rep.Status != "waiting" || !strings.Contains(rep.Message, "three minutes") {
		t.Fatalf("a check right after the start: %+v, %v", rep, err)
	}
	if r.queries.Load() != 0 {
		t.Fatal("the check queried before Tableflow could have delivered the day")
	}
	// Past the warm-up, with no rows yet, the query's own answer is waiting too.
	r.wall.add(5 * time.Minute)
	rep, err = r.p.CheckAnomaly(context.Background())
	if err != nil || rep.Status != "waiting" || r.queries.Load() != 1 {
		t.Fatalf("after the warm-up: %+v, %v, %d queries", rep, err, r.queries.Load())
	}
}

func TestCheckWhileTheDuckDBPageIsBusyIsAConflict(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.wall.add(5 * time.Minute)
	r.p.queryBusy.Lock() // the operator's query is running
	_, err := r.p.CheckAnomaly(context.Background())
	r.p.queryBusy.Unlock()
	if !errors.Is(err, ErrQueryBusy) {
		t.Fatalf("a check beside the DuckDB page's query: %v, want ErrQueryBusy", err)
	}
	if r.p.AnomalyReport() != nil {
		t.Fatal("a busy answer was kept as a result")
	}
}

func TestACheckThatCannotRunKeepsTheCauseOutOfTheClient(t *testing.T) {
	r := newScnRig(t, nil)
	r.result.Store(func() (query.Result, error) {
		return query.Result{}, errors.New("IO Error: https://s3.amazonaws.com/arn:aws:s3:::bucket-123456789012 403 AccessDenied; secret AKIAXXXX")
	})
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.wall.add(5 * time.Minute)
	_, err := r.p.CheckAnomaly(context.Background())
	if !errors.Is(err, ErrCheckFailed) {
		t.Fatalf("err = %v, want ErrCheckFailed", err)
	}
	rep := r.p.AnomalyReport()
	if rep == nil || rep.Status != "error" || rep.Message != CheckFailedMessage {
		t.Fatalf("report = %+v", rep)
	}
	body := fmt.Sprintf("%v %+v %s", err, *rep, r.logs.String())
	for _, bad := range []string{"arn:", "AKIA", "amazonaws", "123456789012", "AccessDenied"} {
		if strings.Contains(body, bad) {
			t.Fatalf("%q reached an answer or the log panel: %s", bad, body)
		}
	}
	if !strings.Contains(r.priv.String(), "AccessDenied") {
		t.Error("the cause was not logged privately")
	}
	// A failed check is handed back for a few seconds without another scan, and then asked again.
	queries := r.queries.Load()
	r.result.Store(func() (query.Result, error) { return r.flagged(), nil })
	for range 5 {
		if rep, err := r.p.CheckAnomaly(context.Background()); !errors.Is(err, ErrCheckFailed) || rep.Status != "error" {
			t.Fatalf("a press after the failure: %+v, %v, want the failure again", rep, err)
		}
	}
	if r.queries.Load() != queries {
		t.Fatalf("%d scans for presses inside the back-off", r.queries.Load()-queries)
	}
	r.wall.add(anomalyBackoff + time.Second)
	if rep, err := r.p.CheckAnomaly(context.Background()); err != nil || rep.Status != "ok" {
		t.Fatalf("after the back-off, with the tables back: %+v, %v", rep, err)
	}
}

func TestStopEndsTheCheckLoopAndKeepsTheLastResult(t *testing.T) {
	r := newScnRig(t, nil)
	AnomalyEvery = 10 * time.Millisecond
	r.result.Store(func() (query.Result, error) { return r.flagged(), nil })
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.wall.add(5 * time.Minute)
	for r.queries.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	r.p.mu.Lock()
	sr := r.p.scn
	r.p.mu.Unlock()
	if _, err := r.p.StopSimulation(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sr.loopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the check loop outlived the scenario")
	}
	n := r.queries.Load()
	time.Sleep(60 * time.Millisecond)
	if r.queries.Load() != n {
		t.Fatal("the loop queried after the stop")
	}
	if r.p.AnomalyReport() == nil {
		t.Fatal("the last result went with the run")
	}
	if _, err := r.p.CheckAnomaly(context.Background()); !errors.Is(err, ErrNoScenario) {
		t.Fatalf("a check after the stop: %v, want ErrNoScenario", err)
	}
}

func TestCloseStopsTheScenario(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.p.mu.Lock()
	sr := r.p.scn
	r.p.mu.Unlock()
	r.p.Close()
	select {
	case <-sr.run.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Close left the scenario playing")
	}
	if rec, _ := r.state.ScenarioRecord(context.Background()); rec.Status != simstate.ScenarioStopped {
		t.Fatalf("record after Close = %+v", rec)
	}
}

func TestFirstTuesday(t *testing.T) {
	for in, want := range map[string]string{"2026-12-05": "2026-12-08", "2026-12-08": "2026-12-08", "2026-12-09": "2026-12-15", "2026-12-07": "2026-12-08"} {
		d, _ := time.Parse(time.DateOnly, in)
		if got := firstTuesday(d).Format(time.DateOnly); got != want {
			t.Errorf("firstTuesday(%s) = %s, want %s", in, got, want)
		}
	}
}

// holdScenarioWrites makes the state table stop answering about the scenario until the test ends.
func (r *scnRig) holdScenarioWrites(t *testing.T) {
	t.Helper()
	gate := make(chan struct{})
	r.state.scnGate.Store(&gate)
	r.p.mu.Lock()
	sr := r.p.scn
	r.p.mu.Unlock()
	// Before the rig puts the package's variables back: the run's end handler is waiting on the gate.
	t.Cleanup(func() { close(gate); sr.run.Stop() })
}

// A stop waits for the run and then for the check loop on one deadline: a check that will not end
// (a DuckDB query that does not answer) cannot keep it past its wait.
func TestStopScenarioHasOneDeadlineForTheRunAndTheLoop(t *testing.T) {
	r := newScnRig(t, nil)
	AnomalyEvery = 5 * time.Millisecond
	gate := make(chan struct{})
	r.result.Store(func() (query.Result, error) { <-gate; return query.Result{}, nil }) // ignores its context
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.p.mu.Lock()
	sr := r.p.scn
	r.p.mu.Unlock()
	t.Cleanup(func() { close(gate); <-sr.loopDone }) // before the rig puts the package's variables back
	r.wall.add(5 * time.Minute)
	for r.queries.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	begun := time.Now()
	was, err := r.p.stopScenario(300 * time.Millisecond)
	if took := time.Since(begun); took > 1500*time.Millisecond {
		t.Fatalf("the stop took %v with a wait of 300ms: the loop's wait began again", took)
	}
	if !was || err != nil {
		t.Fatalf("stopScenario = %v, %v: the run's end was recorded", was, err)
	}
}

// A stop whose record could not be written in time says so, instead of that it was recorded.
func TestStopScenarioSaysWhenTheStopWasNotRecorded(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.holdScenarioWrites(t)
	begun := time.Now()
	was, err := r.p.stopScenario(200 * time.Millisecond)
	if !was || !errors.Is(err, ErrStateNotRecorded) {
		t.Fatalf("stopScenario = %v, %v, want true and ErrStateNotRecorded", was, err)
	}
	if took := time.Since(begun); took > time.Second {
		t.Fatalf("took %v", took)
	}
}

// StopSimulation spends one budget on all its waits, so a load, a scenario and a start that will not let
// go cannot add up to more than the control hook allows.
func TestStopSimulationWaitsOnOneBudget(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	oldBudget, oldScn, oldInit, oldLock := stopWaitBudget, scenarioStopWait, stopLockWait, stopLockWait
	stopWaitBudget, scenarioStopWait, stopLockWait = 400*time.Millisecond, time.Hour, time.Hour
	t.Cleanup(func() { stopWaitBudget, scenarioStopWait, stopLockWait = oldBudget, oldScn, oldLock; _ = oldInit })
	r.holdScenarioWrites(t)
	// A start in flight that never lets go of simMu, and a load that will not end.
	r.p.simMu.Lock()
	defer r.p.simMu.Unlock()
	r.p.mu.Lock()
	r.p.init.run = &initRun{cancel: func() {}, done: make(chan struct{})}
	r.p.mu.Unlock()
	begun := time.Now()
	_, err := r.p.StopSimulation()
	took := time.Since(begun)
	r.p.mu.Lock()
	r.p.init.run = nil
	r.p.mu.Unlock()
	if !errors.Is(err, ErrStateNotRecorded) {
		t.Fatalf("err = %v, want ErrStateNotRecorded", err)
	}
	// The budget, and then the write of the record (up to releaseTimeout, which the in-memory store does at once).
	if took > 400*time.Millisecond+releaseTimeout {
		t.Fatalf("the stop took %v with a budget of 400ms", took)
	}
	if took < 350*time.Millisecond {
		t.Fatalf("the stop took %v: it gave up before its budget", took)
	}
}

// waitEnded waits for the scenario to end and returns its state.
func (r *scnRig) waitEnded(t *testing.T) ScenarioState {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if st := r.p.ScenarioState(); st.Status != ScenarioPlaying {
			// The state flips first; the claim is written, and the end announced, a moment later.
			r.p.mu.Lock()
			sr := r.p.scn
			r.p.mu.Unlock()
			select {
			case <-sr.endOnce:
				return r.p.ScenarioState()
			case <-time.After(5 * time.Second):
				t.Fatal("the end of the scenario was never handled")
			}
		}
	}
	t.Fatal("the scenario never ended")
	return ScenarioState{}
}

func noQuote(t *testing.T, where, text string) {
	t.Helper()
	if strings.Contains(text, "Quotedname") {
		t.Fatalf("a panic's value reached %s: %s", where, text)
	}
}

// A panic in the run ends the scenario as a failure with the fixed sentence and writes the claim; the
// cause and stack are in the process log only.
func TestAPanicInTheRunFailsTheScenarioAndWritesTheClaim(t *testing.T) {
	r := newScnRig(t, nil)
	r.store.explode.Store(true)
	if _, err := r.p.StartScenario(context.Background(), false, sim.MaxScenarioSpeed); err != nil {
		t.Fatal(err)
	}
	r.wall.add(2 * time.Hour)
	st := r.waitEnded(t)
	if st.Status != ScenarioFailed || st.Message != ScenarioFailedMessage || !st.Available {
		t.Fatalf("state = %+v", st)
	}
	if rec, _ := r.state.ScenarioRecord(context.Background()); rec.Status != simstate.ScenarioStopped || rec.Day != "2026-12-08" {
		t.Fatalf("the claim = %+v, want stopped with its day", rec)
	}
	if !strings.Contains(r.priv.String(), "Quotedname") || !strings.Contains(r.priv.String(), "goroutine") {
		t.Error("the cause and the stack are not in the process log")
	}
	noQuote(t, "the log panel", r.logs.String())
	// Another press is accepted (the claim is not left running).
	r.store.explode.Store(false)
	if _, err := r.p.StartScenario(context.Background(), false, 0); err != nil {
		t.Fatalf("a start after the panic: %v", err)
	}
}

// A panic in a check ends the scenario the same way, and a check that panicked leaves no flight behind.
func TestAPanicInACheckFailsTheScenarioAndFreesTheFlight(t *testing.T) {
	r := newScnRig(t, nil)
	AnomalyEvery = 5 * time.Millisecond
	r.result.Store(func() (query.Result, error) { panic("duckdb exploded: patient Jane Quotedname") })
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.p.mu.Lock()
	sr := r.p.scn
	r.p.mu.Unlock()
	r.wall.add(5 * time.Minute)
	st := r.waitEnded(t)
	if st.Status != ScenarioFailed || st.Message != ScenarioFailedMessage {
		t.Fatalf("state = %+v", st)
	}
	select {
	case <-sr.run.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the run kept playing after its check loop died")
	}
	p := r.p
	p.mu.Lock()
	flight := sr.flight
	p.mu.Unlock()
	if flight != nil {
		t.Fatal("the dead check's flight is still installed: later checks would wait on it for ever")
	}
	if rec, _ := r.state.ScenarioRecord(context.Background()); rec.Status != simstate.ScenarioStopped {
		t.Fatalf("the claim = %+v", rec)
	}
	if !strings.Contains(r.priv.String(), "Quotedname") {
		t.Error("the cause is not in the process log")
	}
	noQuote(t, "the log panel", r.logs.String())
}

// runCheck itself gives its flight back when the check panics, and whoever joined it gets the fixed failure.
func TestACheckThatPanicsReleasesItsFlight(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.p.mu.Lock()
	sr := r.p.scn
	r.p.mu.Unlock()
	r.wall.add(5 * time.Minute)
	entered, release := make(chan struct{}), make(chan struct{})
	r.result.Store(func() (query.Result, error) { close(entered); <-release; panic("boom") })
	panicked := make(chan any, 1)
	go func() {
		defer func() { panicked <- recover() }()
		_, _ = r.p.runCheck(context.Background(), sr)
	}()
	<-entered
	joined := make(chan error, 1)
	go func() { _, err := r.p.runCheck(context.Background(), sr); joined <- err }()
	time.Sleep(30 * time.Millisecond)
	close(release)
	if v := <-panicked; v == nil {
		t.Fatal("the panic was swallowed")
	}
	select {
	case err := <-joined:
		if !errors.Is(err, ErrCheckFailed) {
			t.Fatalf("a joiner of the check that panicked got %v, want ErrCheckFailed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a joiner is still waiting on the dead check")
	}
	r.result.Store(func() (query.Result, error) { return r.flagged(), nil })
	if rep, err := r.p.runCheck(context.Background(), sr); err != nil || rep.Status != "ok" {
		t.Fatalf("the next check: %+v, %v", rep, err)
	}
}

func (r *scnRig) stageHook(fn func(stage string)) {
	r.p.mu.Lock()
	r.p.scnHook = fn
	r.p.mu.Unlock()
}

// A stop that came during the last step of the start, when the run was made and not yet installed, is
// honoured even though the stop could not take simMu: nothing is left playing, and the claim is given back.
func TestAStopDuringTheLastStepOfTheStartIsHonoured(t *testing.T) {
	r := newScnRig(t, nil)
	old := stopLockWait
	stopLockWait = 20 * time.Millisecond // the stop gives up on the lock the start holds
	t.Cleanup(func() { stopLockWait = old })
	var stopped atomic.Bool
	r.stageHook(func(stage string) {
		if stage == "booked" && stopped.CompareAndSwap(false, true) {
			if was, err := r.p.StopSimulation(); !was || err != nil { // abandons the start's context
				t.Errorf("the stop during the start = %v, %v", was, err)
			}
		}
	})
	_, err := r.p.StartScenario(context.Background(), false, 6)
	if !errors.Is(err, ErrStartCancelled) {
		t.Fatalf("the start = %v, want ErrStartCancelled", err)
	}
	if st := r.p.ScenarioState(); st.Running || st.Status == ScenarioPlaying || !st.Available {
		t.Fatalf("state = %+v: a scenario is playing after a stop", st)
	}
	r.p.mu.Lock()
	installed := r.p.scn
	r.p.mu.Unlock()
	if installed != nil {
		t.Fatal("the cancelled start's run was installed")
	}
	if rec, _ := r.state.ScenarioRecord(context.Background()); rec.Status != simstate.ScenarioStopped {
		t.Fatalf("the claim = %+v, want stopped", rec)
	}
	// And nothing is playing against the database: no write after a moment.
	r.wall.add(time.Hour)
	time.Sleep(100 * time.Millisecond)
	if _, _, resent := r.store.counts(); resent != 0 {
		t.Fatalf("the run went on playing: %d same-day reminders", resent)
	}
	// The next press starts the next Tuesday cleanly.
	r.stageHook(nil)
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatalf("a start after it: %v", err)
	}
}

// Two toggles at once leave the record, the run and the process's copy agreeing, whichever came last.
func TestConcurrentTogglesLeaveStoreAndRunAgreeing(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, 1); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	r.stageHook(func(stage string) {
		if stage == "fail-recorded" && first.CompareAndSwap(false, true) {
			close(entered)
			<-release // the first toggle has written the record and not yet set the run
		}
	})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := r.p.SetScenarioFail(context.Background(), true); err != nil {
			t.Errorf("first toggle: %v", err)
		}
	}()
	<-entered
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := r.p.SetScenarioFail(context.Background(), false); err != nil {
			t.Errorf("second toggle: %v", err)
		}
	}()
	time.Sleep(50 * time.Millisecond) // the second gets as far as it can
	close(release)
	wg.Wait()
	rec, _ := r.state.ScenarioRecord(context.Background())
	r.p.mu.Lock()
	mine := r.p.scn.rec
	r.p.mu.Unlock()
	if run := r.p.scn.run.Stats().Fail; rec.Fail != run || mine.Fail != run {
		t.Fatalf("the record says %v, the run %v, the process's copy %v", rec.Fail, run, mine.Fail)
	}
}

// A toggle that finds the clock past 08:00 only after it wrote the record puts back what the record was,
// even when its caller has gone.
func TestTheToggleRollbackRestoresTheRecordAsItWas(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, sim.MaxScenarioSpeed); err != nil {
		t.Fatal(err)
	}
	before, _ := r.state.ScenarioRecord(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	r.stageHook(func(stage string) {
		if stage == "fail-recorded" {
			r.wall.add(time.Hour) // the clock passes 08:00 now
			cancel()              // and the caller leaves
		}
	})
	_, err := r.p.SetScenarioFail(ctx, true)
	if !errors.Is(err, sim.ErrScenarioTooLate) {
		t.Fatalf("err = %v, want ErrScenarioTooLate", err)
	}
	after, _ := r.state.ScenarioRecord(context.Background())
	if after != before {
		t.Fatalf("the record was %+v and is now %+v", before, after)
	}
	r.p.mu.Lock()
	mine := r.p.scn.rec
	r.p.mu.Unlock()
	if mine != before {
		t.Fatalf("the process's copy = %+v, want %+v", mine, before)
	}
}

// A check cut short because the one it joined was cancelled is asked again for the joiner, who never
// hears of the other's context.
func TestAJoinerOfACancelledCheckAsksAgain(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.p.mu.Lock()
	sr := r.p.scn
	r.p.mu.Unlock()
	r.wall.add(5 * time.Minute)
	var calls atomic.Int32
	gate := make(chan struct{})
	r.result.Store(func() (query.Result, error) {
		if calls.Add(1) == 1 {
			<-gate
			return query.Result{}, context.Canceled // what the query says once its context is gone
		}
		return r.flagged(), nil
	})
	leadCtx, cancel := context.WithCancel(context.Background())
	led := make(chan error, 1)
	go func() { _, err := r.p.runCheck(leadCtx, sr); led <- err }()
	for calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	joined := make(chan error, 1)
	var rep anomaly.Report
	go func() {
		var err error
		rep, err = r.p.runCheck(context.Background(), sr)
		joined <- err
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	close(gate)
	if err := <-led; !errors.Is(err, ErrCheckCancelled) || strings.Contains(err.Error(), "context") {
		t.Fatalf("the cancelled check says %v", err)
	}
	if err := <-joined; err != nil || rep.Status != "ok" {
		t.Fatalf("the joiner got %+v, %v: it should have asked again", rep, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("%d queries, want the cancelled one and the joiner's", calls.Load())
	}
}

// A joiner that is itself cancelled, or out of time, gets a fixed sentence, not a context's text.
func TestAJoinerThatIsCancelledGetsAFixedSentence(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.p.mu.Lock()
	sr := r.p.scn
	r.p.mu.Unlock()
	r.wall.add(5 * time.Minute)
	gate, ended := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(gate); <-ended }) // before the rig puts the package's variables back
	var started atomic.Bool
	r.result.Store(func() (query.Result, error) { started.Store(true); <-gate; return r.flagged(), nil })
	go func() { defer close(ended); _, _ = r.p.runCheck(context.Background(), sr) }()
	for !started.Load() {
		time.Sleep(time.Millisecond)
	}
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.p.runCheck(cctx, sr); !errors.Is(err, ErrCheckCancelled) || strings.Contains(err.Error(), "context") {
		t.Fatalf("a cancelled joiner: %v", err)
	}
	tctx, tcancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer tcancel()
	if _, err := r.p.runCheck(tctx, sr); !errors.Is(err, ErrCheckFailed) || strings.Contains(err.Error(), "context") {
		t.Fatalf("a joiner out of time: %v", err)
	}
}

// A query that outruns the check's time limit is a failed check (the error report, the back-off), not a
// context error.
func TestACheckThatRunsOutOfTimeIsAFailedCheck(t *testing.T) {
	r := newScnRig(t, nil)
	old := anomalyTimeout
	anomalyTimeout = 30 * time.Millisecond
	t.Cleanup(func() { anomalyTimeout = old })
	r.result.Store(func() (query.Result, error) {
		time.Sleep(80 * time.Millisecond)
		return query.Result{}, context.DeadlineExceeded
	})
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.wall.add(5 * time.Minute)
	rep, err := r.p.CheckAnomaly(context.Background())
	if !errors.Is(err, ErrCheckFailed) || rep.Status != "error" || rep.Message != CheckFailedMessage {
		t.Fatalf("a check out of time: %+v, %v", rep, err)
	}
	if got := r.p.AnomalyReport(); got == nil || got.Status != "error" {
		t.Fatalf("the failure was not kept: %+v", got)
	}
}

// A scheduled check that meets the DuckDB page's query is skipped, and the skip is in the log at debug level.
func TestABusySkipIsLoggedAtDebug(t *testing.T) {
	r := newScnRig(t, nil)
	AnomalyEvery = 5 * time.Millisecond
	r.p.queryBusy.Lock()
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		r.p.queryBusy.Unlock()
		t.Fatal(err)
	}
	r.wall.add(5 * time.Minute)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(r.logs.String(), "level=DEBUG msg=\"A scheduled check was skipped") {
		if time.Now().After(deadline) {
			r.p.queryBusy.Unlock()
			t.Fatalf("no debug line for a skipped check: %s", r.logs.String())
		}
		time.Sleep(2 * time.Millisecond)
	}
	r.p.queryBusy.Unlock()
}

func TestQuotingTheNamesInTheCheck(t *testing.T) {
	for in, want := range map[string]string{`lkc-1`: `"lkc-1"`, `a"b`: `"a""b"`, `x"; DROP TABLE y; --`: `"x""; DROP TABLE y; --"`} {
		if got := quoteName(in); got != want {
			t.Errorf("quoteName(%q) = %s, want %s", in, got, want)
		}
	}
	for in, want := range map[string]string{`tableflow`: `tableflow`, `table flow`: `"table flow"`, `a"b`: `"a""b"`, ``: `""`} {
		if got := quoteIdent(in); got != want {
			t.Errorf("quoteIdent(%q) = %s, want %s", in, got, want)
		}
	}
}

// A cluster id with a double quote in it cannot end the identifier the check's tables are named by.
func TestAQuoteInTheNamespaceIsEscapedInTheCheck(t *testing.T) {
	r := newScnRig(t, nil)
	r.p.mu.Lock()
	r.p.outputs.KafkaClusterID = `lkc"x`
	r.p.mu.Unlock()
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.wall.add(5 * time.Minute)
	if _, err := r.p.CheckAnomaly(context.Background()); err != nil {
		t.Fatal(err)
	}
	sql := <-r.sqls
	if !strings.Contains(sql, `tableflow."lkc""x".appointments`) || strings.Contains(sql, `"lkc"x"`) {
		t.Fatalf("the namespace was not escaped: %s", sql[:min(len(sql), 600)])
	}
}

// A Tableflow commit that delivered part of the day is not judged: the answer is waiting, with how much
// has come, and the first flag is not taken from it.
func TestAHalfCommittedDayIsNotJudged(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), true, 6); err != nil {
		t.Fatal(err)
	}
	want := r.p.ScenarioState().Appointments
	r.wall.add(5 * time.Minute)
	r.result.Store(func() (query.Result, error) { return padTo(flaggedResult(), want/2), nil })
	rep, err := r.p.CheckAnomaly(context.Background())
	if err != nil || rep.Status != "waiting" || rep.Flagged != 0 || len(rep.Practices) != 0 || !strings.Contains(rep.Message, fmt.Sprintf("of today's %d appointments", want)) {
		t.Fatalf("a half-committed day: %+v, %v", rep, err)
	}
	if rep.Contrast.LiveFlaggedAt != nil {
		t.Fatalf("a half-committed day gave the first flag: %+v", rep.Contrast)
	}
	// Once the day is nearly all there it is judged.
	r.wall.add(10 * time.Second)
	r.result.Store(func() (query.Result, error) { return padTo(flaggedResult(), want*95/100), nil })
	rep, err = r.p.CheckAnomaly(context.Background())
	if err != nil || rep.Status != "ok" || rep.Flagged != 1 {
		t.Fatalf("a day that is 95%% there: %+v, %v", rep, err)
	}
}

// The booking's own time limit is a failure of the database (ErrScenarioDatabase, logged with its cause in the
// process log), not a stop.
func TestTheBookingsTimeLimitIsADatabaseFailureNotAStop(t *testing.T) {
	r := newScnRig(t, nil)
	old := scenarioBookTimeout
	scenarioBookTimeout = 50 * time.Millisecond
	t.Cleanup(func() { scenarioBookTimeout = old })
	r.store.slow.Store(true)
	_, err := r.p.StartScenario(context.Background(), false, 6)
	if !errors.Is(err, ErrScenarioDatabase) {
		t.Fatalf("a booking out of time: %v, want ErrScenarioDatabase", err)
	}
	if !strings.Contains(r.priv.String(), "deadline") {
		t.Errorf("the cause is not in the process log: %s", r.priv.String())
	}
	if strings.Contains(r.logs.String(), "deadline") {
		t.Error("the cause reached the log panel")
	}
	if rec, _ := r.state.ScenarioRecord(context.Background()); rec.Status != simstate.ScenarioStopped {
		t.Fatalf("the claim = %+v, want given back", rec)
	}
}

// After a panic in the check loop the scenario is ended only once the run has stopped writing, so a start
// admitted at once never has a second writer beside the old run.
func TestAfterALoopPanicNoSecondWriterIsPossible(t *testing.T) {
	r := newScnRig(t, nil)
	AnomalyEvery = 5 * time.Millisecond
	r.result.Store(func() (query.Result, error) { panic("duckdb exploded") })
	if _, err := r.p.StartScenario(context.Background(), false, sim.MaxScenarioSpeed); err != nil {
		t.Fatal(err)
	}
	r.p.mu.Lock()
	sr := r.p.scn
	r.p.mu.Unlock()
	r.wall.add(5 * time.Minute)
	for deadline := time.Now().Add(10 * time.Second); r.p.ScenarioState().Status == ScenarioPlaying; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the scenario never ended")
		}
	}
	// The moment it reads as ended, the run is no longer playing: it is in its end handler, past its last write.
	if r.p.scn.run.Stats().Running {
		t.Fatal("the scenario is ended while its run still plays")
	}
	st, err := r.p.StartScenario(context.Background(), false, 6)
	if err != nil {
		t.Fatalf("the start right after: %v", err)
	}
	_ = st
	select {
	case <-sr.run.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the old run never finished")
	}
	if got := r.store.overlap.Load(); got != 1 {
		t.Fatalf("%d writers at once, want one", got)
	}
	if !sr.failedNow(r.p) {
		t.Fatal("the loop's panic was not recorded as a failure")
	}
}

func (sr *scnRun) failedNow(p *Pipeline) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return sr.failed
}

// A stop that comes while a run that ended on its own is still writing its end does not say the state is
// recorded: it waits for it within its budget, and says not.
func TestAStopDuringTheEndHandlersWriteWaitsForIt(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.p.mu.Lock()
	sr := r.p.scn
	r.p.mu.Unlock()
	gate := make(chan struct{})
	r.state.scnGate.Store(&gate)
	go sr.run.Stop() // the end handler marks the run ended and blocks on its write
	for deadline := time.Now().Add(5 * time.Second); !sr.failedOrEnded(r.p); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the run never ended")
		}
	}
	was, err := r.p.stopScenario(150 * time.Millisecond)
	if was || !errors.Is(err, ErrStateNotRecorded) {
		t.Fatalf("a stop during the end's write = %v, %v, want false and ErrStateNotRecorded", was, err)
	}
	close(gate)
	<-sr.endOnce
	if was, err := r.p.stopScenario(150 * time.Millisecond); was || err != nil {
		t.Fatalf("a stop after it was recorded = %v, %v", was, err)
	}
	// A zero budget does not turn a recorded stop into a failure.
	if was, err := r.p.stopScenario(0); was || err != nil {
		t.Fatalf("a stop with no budget after it was recorded = %v, %v", was, err)
	}
}

func (sr *scnRun) failedOrEnded(p *Pipeline) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return sr.ended
}

// A start that loses its write to the end of a run that has just ended is not told "already running": it reads
// the record again and goes on.
func TestAStartRacingTheEndOfTheLastRunIsNotToldItIsRunning(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.p.mu.Lock()
	sr := r.p.scn
	r.p.mu.Unlock()
	gate := make(chan struct{})
	r.state.scnGate.Store(&gate)
	go sr.run.Stop() // ended, with the record still running: the write is held
	for deadline := time.Now().Add(5 * time.Second); !sr.failedOrEnded(r.p); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the run never ended")
		}
	}
	var once sync.Once
	r.stageHook(func(stage string) {
		if stage == "claim-read" {
			// The start has read the record as running; now let the end's write land first.
			once.Do(func() { close(gate); <-sr.endOnce })
		}
	})
	st, err := r.p.StartScenario(context.Background(), false, 6)
	if err != nil {
		t.Fatalf("the start = %v, want it to carry on after the end", err)
	}
	if st.Day != "2026-12-15" {
		t.Fatalf("day = %s, want the Tuesday after the one that just ended", st.Day)
	}
}

// A failed end write is reported by the stop that met it, and a stop with nothing running afterwards, with the
// table back, is clean (the write is tried once more).
func TestAnIdleStopAfterAFailedEndWriteIsNotBlamedForEver(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.state.scnMode.Store(1)
	if _, err := r.p.StopSimulation(); !errors.Is(err, ErrStateNotRecorded) {
		t.Fatalf("the stop that met the failed write: %v, want ErrStateNotRecorded", err)
	}
	// Still failing: still reported.
	if _, err := r.p.StopSimulation(); !errors.Is(err, ErrStateNotRecorded) {
		t.Fatalf("an idle stop with the table still down: %v", err)
	}
	r.state.scnMode.Store(0)
	if was, err := r.p.StopSimulation(); was || err != nil {
		t.Fatalf("an idle stop with the table back = %v, %v, want clean", was, err)
	}
	if rec, _ := r.state.ScenarioRecord(context.Background()); rec.Status != simstate.ScenarioStopped {
		t.Fatalf("the retry did not record the end: %+v", rec)
	}
	if was, err := r.p.StopSimulation(); was || err != nil {
		t.Fatalf("a later idle stop = %v, %v", was, err)
	}
}

// A panic in the end handler (here the state table's) still lets go whoever waits on the end: a stop does not
// spend its budget on it.
func TestAPanicInTheEndHandlerStillClosesTheEnd(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.state.scnMode.Store(2)
	begun := time.Now()
	was, err := r.p.stopScenario(4 * time.Second)
	if took := time.Since(begun); took > time.Second {
		t.Fatalf("the stop took %v: it waited out its budget on a dead handler", took)
	}
	if !was || !errors.Is(err, ErrStateNotRecorded) {
		t.Fatalf("stopScenario = %v, %v, want true and ErrStateNotRecorded", was, err)
	}
	r.state.scnMode.Store(0)
	r.p.mu.Lock()
	sr := r.p.scn
	r.p.mu.Unlock()
	select {
	case <-sr.endOnce:
	default:
		t.Fatal("endOnce was never closed")
	}
}

// A check loop that panics after the run ended by itself still marks the scenario failed.
func TestALoopPanicAfterTheEndStillMarksItFailed(t *testing.T) {
	r := newScnRig(t, nil)
	if _, err := r.p.StartScenario(context.Background(), false, 6); err != nil {
		t.Fatal(err)
	}
	r.p.mu.Lock()
	sr := r.p.scn
	r.p.mu.Unlock()
	sr.run.Stop() // ends as stopped
	<-sr.loopDone // the original loop has ended: nothing else reads what is changed below
	if st := r.p.ScenarioState(); st.Status != ScenarioStopped {
		t.Fatalf("state = %+v", st)
	}
	// Drive the loop again: a check that panics, started after the end.
	sr.loopDone = make(chan struct{})
	AnomalyEvery = time.Millisecond
	r.result.Store(func() (query.Result, error) { panic("late") })
	r.wall.add(5 * time.Minute)
	lctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan struct{})
	go func() { r.p.anomalyLoop(lctx, sr); close(finished) }()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not end")
	}
	if st := r.p.ScenarioState(); st.Status != ScenarioFailed || st.Message != ScenarioFailedMessage {
		t.Fatalf("state = %+v, want failed", st)
	}
}
