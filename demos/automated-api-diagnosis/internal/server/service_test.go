package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"apidiag/internal/health"
	"apidiag/internal/reports"
	"apidiag/internal/simstate"
	"apidiag/internal/simulator"
)

// sink counts events instead of sending them.
type sink struct {
	mu     sync.Mutex
	events []simulator.KongLogEvent
	err    error
}

func (s *sink) Produce(_ context.Context, _ string, ev simulator.KongLogEvent, onErr func(error)) {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
	if s.err != nil && onErr != nil {
		onErr(s.err)
	}
}

func (s *sink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events)
}

// feed lets a test push events into the readers.
type feed struct {
	health  chan health.HealthEvent
	reports chan reports.Report
	starts  atomic.Int32
	failing atomic.Bool
	// state is the simulation's state table.
	state *simstate.Memory
}

func newFeed() *feed {
	return &feed{health: make(chan health.HealthEvent, 8), reports: make(chan reports.Report, 8), state: simstate.NewMemory()}
}

func (f *feed) deps(s *sink) Deps {
	return Deps{
		State:   f.state,
		NewSink: func() (simulator.Sink, func(), error) { return s, func() {}, nil },
		RunHealth: func(ctx context.Context, on func(health.HealthEvent), _ func(error)) error {
			f.starts.Add(1)
			if f.failing.Load() {
				return errors.New("no route to Kafka")
			}
			for {
				select {
				case <-ctx.Done():
					return nil
				case ev := <-f.health:
					on(ev)
				}
			}
		},
		RunReports: func(ctx context.Context, on func(reports.Report), _ func(error)) error {
			for {
				select {
				case <-ctx.Done():
					return nil
				case r := <-f.reports:
					on(r)
				}
			}
		},
	}
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func testConfig() Config {
	c, err := LoadConfig(getenv(fullEnv()))
	if err != nil {
		panic(err)
	}
	return c
}

// start starts the simulation and fails the test if it did not start.
func start(t *testing.T, svc *Service, edits ...simulator.APIConfig) {
	t.Helper()
	res, err := svc.StartSimulation(edits)
	if err != nil || !res.Started {
		t.Fatalf("start: %+v %v", res, err)
	}
}

func newService(t *testing.T, cfg Config) (*Service, *sink, *feed) {
	t.Helper()
	sk, f := &sink{}, newFeed()
	svc, err := New(cfg, quiet(), f.deps(sk))
	if err != nil {
		t.Fatal(err)
	}
	svc.RetryEvery = 10 * time.Millisecond
	t.Cleanup(func() { svc.Close(time.Second) })
	return svc, sk, f
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestAStartedSimulationProducesForEveryAPI(t *testing.T) {
	svc, sk, _ := newService(t, testConfig())
	svc.Start(context.Background())
	start(t, svc)

	if !svc.State().Running {
		t.Fatal("the simulation did not start")
	}
	eventually(t, "events from every API", func() bool {
		sk.mu.Lock()
		defer sk.mu.Unlock()
		seen := map[string]bool{}
		for _, e := range sk.events {
			seen[e.APIName] = true
		}
		return len(seen) == len(simulator.DefaultAPIs())
	})
}

// The rule: nothing runs until a person asks, whatever the state table or the history says.
func TestNoAutoStartWaitsForTheUser(t *testing.T) {
	svc, sk, f := newService(t, testConfig())
	f.state.SetRunning(true) // a leftover from a task that ended while a simulation ran
	svc.Start(context.Background())
	time.Sleep(50 * time.Millisecond)
	if svc.State().Running || sk.count() != 0 {
		t.Fatal("the simulation ran without being asked")
	}
	if f.state.Running() {
		t.Fatal("the table still says a simulation runs in a task that has just started")
	}
	start(t, svc)
	if !svc.State().Running || !f.state.Running() {
		t.Fatalf("after the person's start: running=%v table=%v", svc.State().Running, f.state.Running())
	}
	if changed, err := svc.StopSimulation(); err != nil || !changed {
		t.Fatalf("stop: changed=%v err=%v", changed, err)
	}
	if changed, err := svc.StopSimulation(); err != nil || changed { // safe when stopped, and says it did nothing
		t.Fatalf("second stop: changed=%v err=%v", changed, err)
	}
	if svc.State().Running || f.state.Running() {
		t.Fatal("still running after stop")
	}
}

func TestAStartThatLosesChangesNothing(t *testing.T) {
	svc, _, f := newService(t, testConfig())
	svc.Start(context.Background())
	first := simulator.DefaultAPIs()[0].Name
	other := simulator.DefaultAPIs()[1].Name

	res, err := svc.StartSimulation([]simulator.APIConfig{{Name: first, Rate: 7, Pct500: 5, LatencyMs: 40}})
	if err != nil || res != (StartResult{Started: true, Running: true}) {
		t.Fatalf("first start: %+v %v", res, err)
	}
	// A second person's Start, from a page that still shows other settings.
	res, err = svc.StartSimulation([]simulator.APIConfig{
		{Name: first, Rate: 9, Pct500: 90, LatencyMs: 900},
		{Name: other, Rate: 9, Pct500: 90, LatencyMs: 900},
	})
	if err != nil || res != (StartResult{Started: false, Running: true}) {
		t.Fatalf("second start: %+v %v, want started false and running true", res, err)
	}
	got := svc.APIs().Current
	if got[0].Rate != 7 || got[0].Pct500 != 5 || got[0].LatencyMs != 40 {
		t.Errorf("the second start overwrote the first person's settings: %+v", got[0])
	}
	if got[1].Pct500 == 90 {
		t.Errorf("the second start changed another API: %+v", got[1])
	}
	if !f.state.Running() {
		t.Error("the table lost the claim")
	}
}

// This task is the only one that can hold the claim, so a claim the table says is held while this
// task runs nothing is its own leftover: a write that landed whose answer was lost, or a release that
// failed. The start releases it and claims again, and says so in the log. (Before, every later start
// was a loser, and a stop did nothing, until the task restarted.)
func TestAClaimLostWhileNothingRunsHereIsStale(t *testing.T) {
	svc, _, f := newService(t, testConfig())
	logs := recordLogs(svc)
	svc.Start(context.Background())
	f.state.SetRunning(true) // a leftover, written after the task started
	name := simulator.DefaultAPIs()[0].Name

	res, err := svc.StartSimulation([]simulator.APIConfig{{Name: name, Rate: 9, LatencyMs: 10}})
	if err != nil || res != (StartResult{Started: true, Running: true}) {
		t.Fatalf("%+v %v", res, err)
	}
	if !svc.State().Running || !f.state.Running() {
		t.Errorf("engine=%v table=%v", svc.State().Running, f.state.Running())
	}
	if svc.APIs().Current[0].Rate != 9 {
		t.Error("the start won, so its settings apply")
	}
	if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "leftover") {
		t.Errorf("no warning that a stale claim was released:\n%s", out)
	}
	if changed, err := svc.StopSimulation(); err != nil || !changed || f.state.Running() {
		t.Errorf("stop: changed=%v err=%v table=%v", changed, err, f.state.Running())
	}
}

// If someone else claims between the release and the second claim, the start loses for real: it
// starts nothing, applies nothing and leaves their claim alone.
func TestAStartThatLosesTheClaimAgainStartsNothing(t *testing.T) {
	svc, sk, f := newService(t, testConfig())
	svc.Start(context.Background())
	f.state.SetRunning(true)
	var claims int
	f.state.BeforeClaim(func() {
		claims++
		if claims == 2 { // after the release, before the second claim
			f.state.SetRunning(true)
		}
	})
	name := simulator.DefaultAPIs()[0].Name

	res, err := svc.StartSimulation([]simulator.APIConfig{{Name: name, Rate: 9, LatencyMs: 10}})
	if err != nil || res != (StartResult{Started: false, Running: true}) {
		t.Fatalf("%+v %v", res, err)
	}
	time.Sleep(30 * time.Millisecond)
	if svc.State().Running || sk.count() != 0 {
		t.Error("a losing start produced events")
	}
	if svc.APIs().Current[0].Rate == 9 {
		t.Error("a losing start applied its settings")
	}
	if !f.state.Running() {
		t.Error("a losing start released the winner's claim")
	}
	if claims != 2 {
		t.Errorf("%d claims, want exactly two: it must not loop", claims)
	}
	if changed, _ := svc.StopSimulation(); changed {
		t.Error("a stop released a claim that was never this task's")
	}
	if !f.state.Running() {
		t.Error("a stop released the winner's claim")
	}
}

// lossy is a store whose answers go missing, as on a network that fails: a Claim can be committed and
// then fail (the reply is lost, the 5 s deadline passes, or an SDK retry meets its own first write), and
// a Release can fail without being committed. simstate.Memory cannot do either.
type lossy struct {
	*simstate.Memory
	mu               sync.Mutex
	loseClaimReplies int
	failReleases     int
}

func (l *lossy) Claim(ctx context.Context) (bool, error) {
	ok, err := l.Memory.Claim(ctx) // the write lands
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.loseClaimReplies > 0 {
		l.loseClaimReplies--
		return false, errors.New("read tcp 10.0.0.1:443: connection reset by peer")
	}
	return ok, err
}

func (l *lossy) Release(ctx context.Context) error {
	l.mu.Lock()
	if l.failReleases > 0 {
		l.failReleases--
		l.mu.Unlock()
		return errors.New("context deadline exceeded")
	}
	l.mu.Unlock()
	return l.Memory.Release(ctx)
}

func newLossyService(t *testing.T, claims, releases int) (*Service, *lossy, *sink) {
	t.Helper()
	svc, sk, f := newService(t, testConfig())
	l := &lossy{Memory: f.state, loseClaimReplies: claims, failReleases: releases}
	svc.state = l
	return svc, l, sk
}

// The write landed and the answer was lost, and the best-effort release works: the table is clean
// again, nothing runs, the start says it failed, and the next one works.
func TestAStartRecoversFromAClaimWhoseAnswerWasLost(t *testing.T) {
	svc, l, sk := newLossyService(t, 1, 0)
	svc.Start(context.Background())

	_, err := svc.StartSimulation(nil)
	if !errors.Is(err, ErrState) {
		t.Fatalf("a start whose claim answer was lost: %v, want it to fail closed", err)
	}
	if l.Running() {
		t.Fatal("the table still says running with no engine: every later start would lose")
	}
	if svc.State().Running || sk.count() != 0 {
		t.Fatal("it started without knowing it held the claim")
	}
	res, err := svc.StartSimulation(nil)
	if err != nil || !res.Started {
		t.Fatalf("the next start: %+v %v", res, err)
	}
}

// The write landed, the answer was lost and the release failed as well: the table says running with
// no engine. A stop must release it, a start must reclaim it, and Launchpad's stop must say applied.
func TestAStopReleasesAClaimWhoseAnswerAndReleaseWereLost(t *testing.T) {
	svc, l, _ := newLossyService(t, 1, 1)
	svc.Start(context.Background())
	ts := httptest.NewServer(svc.Handler(testAssets))
	t.Cleanup(ts.Close)

	if _, err := svc.StartSimulation(nil); !errors.Is(err, ErrState) {
		t.Fatalf("start: %v", err)
	}
	if !l.Running() {
		t.Fatal("the scenario did not leave a stale claim")
	}
	res, out := control(t, ts, bearer(svc), stopBody("Stopped"))
	if res.StatusCode != 200 || out["status"] != "applied" {
		t.Fatalf("Launchpad's stop: %d %v, want applied", res.StatusCode, out)
	}
	if l.Running() {
		t.Fatal("the stop did not release the claim")
	}
	if res, out = control(t, ts, bearer(svc), stopBody("Stopped")); out["status"] != "noop" {
		t.Errorf("the second stop: %d %v, want noop", res.StatusCode, out)
	}
	if r, err := svc.StartSimulation(nil); err != nil || !r.Started {
		t.Fatalf("a start after the stop: %+v %v", r, err)
	}
}

func TestAStartReclaimsAClaimWhoseAnswerAndReleaseWereLost(t *testing.T) {
	svc, l, _ := newLossyService(t, 1, 1)
	logs := recordLogs(svc)
	svc.Start(context.Background())
	_, _ = svc.StartSimulation(nil)
	if !l.Running() {
		t.Fatal("the scenario did not leave a stale claim")
	}
	res, err := svc.StartSimulation(nil) // no stop in between
	if err != nil || !res.Started {
		t.Fatalf("%+v %v: a stale claim must not make every start a loser", res, err)
	}
	if !strings.Contains(logs.String(), "leftover") {
		t.Errorf("no warning:\n%s", logs.String())
	}
}

// An SDK retry that meets its own first write is a claim that is lost, with no error: the same stale
// claim, and the same recovery.
func TestAClaimLostToItsOwnRetryIsReclaimed(t *testing.T) {
	svc, _, f := newService(t, testConfig())
	svc.Start(context.Background())
	f.state.SetRunning(true)
	if res, err := svc.StartSimulation(nil); err != nil || !res.Started {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestAnInvalidStartNeverTouchesTheTable(t *testing.T) {
	svc, _, f := newService(t, testConfig())
	svc.Start(context.Background())
	var claims atomic.Int32
	f.state.BeforeClaim(func() { claims.Add(1) })

	_, err := svc.StartSimulation([]simulator.APIConfig{{Name: "NOPE", Rate: 1, LatencyMs: 10}})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("start with an unknown API: %v", err)
	}
	if claims.Load() != 0 || f.state.Running() || svc.State().Running {
		t.Error("a start that was refused claimed the simulation")
	}
}

// If DynamoDB cannot be reached the service cannot tell whether a simulation runs, so it
// does not start one. What the person reads does not include AWS's own error.
func TestAStartFailsClosedWhenTheTableIsUnreachable(t *testing.T) {
	svc, sk, f := newService(t, testConfig())
	svc.Start(context.Background())
	f.state.FailWith(errors.New("AccessDenied: arn:aws:iam::123456789012:role/secret-role"))

	_, err := svc.StartSimulation(nil)
	if !errors.Is(err, ErrState) {
		t.Fatalf("start with no table: %v", err)
	}
	if strings.Contains(err.Error(), "123456789012") || strings.Contains(err.Error(), "AccessDenied") {
		t.Errorf("the message the person reads carries AWS's error: %v", err)
	}
	if statusFor(err) != 503 {
		t.Errorf("status %d, want 503", statusFor(err))
	}
	time.Sleep(30 * time.Millisecond)
	if svc.State().Running || sk.count() != 0 {
		t.Error("it started although the table could not be reached")
	}

	f.state.FailWith(nil)
	start(t, svc) // and recovers once the table answers
}

func TestAFailedStartReleasesItsClaim(t *testing.T) {
	svc, _, f := newService(t, testConfig())
	svc.Start(context.Background())
	// The service starts closing between the claim and the engine's start.
	f.state.BeforeClaim(func() {
		svc.mu.Lock()
		svc.closed = true
		svc.mu.Unlock()
	})
	if _, err := svc.StartSimulation(nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("start while closing: %v", err)
	}
	if f.state.Running() {
		t.Fatal("the claim of a start that did not happen was kept: nobody could start again")
	}
}

func TestAStaleClaimIsResetWhenTheTaskStartsEvenIfTheTableWasDownThen(t *testing.T) {
	svc, _, f := newService(t, testConfig())
	f.state.SetRunning(true)
	f.state.FailWith(errors.New("unreachable"))
	svc.Start(context.Background()) // cannot reset, and says so in the log
	if !f.state.Running() {
		t.Fatal("the fake did not hold the stale claim")
	}
	f.state.FailWith(nil)
	start(t, svc) // the start resets first, so the stale claim does not refuse it
}

func TestAFailedReleaseIsRetriedByTheNextStop(t *testing.T) {
	svc, _, f := newService(t, testConfig())
	svc.Start(context.Background())
	start(t, svc)
	f.state.FailWith(errors.New("unreachable"))

	changed, err := svc.StopSimulation()
	if !errors.Is(err, ErrState) || !changed {
		t.Fatalf("stop with no table: changed=%v err=%v", changed, err)
	}
	if svc.State().Running {
		t.Fatal("the engine runs on although stop was pressed: the cluster is billed")
	}
	f.state.FailWith(nil)
	if !f.state.Running() {
		t.Fatal("the fake lost the claim")
	}
	changed, err = svc.StopSimulation()
	if err != nil || !changed || f.state.Running() {
		t.Fatalf("the retry: changed=%v err=%v table=%v", changed, err, f.state.Running())
	}
	if changed, _ := svc.StopSimulation(); changed {
		t.Error("a third stop changed something")
	}
}

func TestAStartAfterAFailedReleaseReclaimsIt(t *testing.T) {
	svc, _, f := newService(t, testConfig())
	svc.Start(context.Background())
	start(t, svc)
	f.state.FailWith(errors.New("unreachable"))
	_, _ = svc.StopSimulation()
	f.state.FailWith(nil)
	// The table still says running, and the claim is this task's own leftover.
	start(t, svc)
	if !svc.State().Running || !f.state.Running() {
		t.Fatalf("engine=%v table=%v", svc.State().Running, f.state.Running())
	}
	if changed, err := svc.StopSimulation(); err != nil || !changed || f.state.Running() {
		t.Fatalf("stop: changed=%v err=%v table=%v", changed, err, f.state.Running())
	}
}

func TestClosingRecordsTheSimulationAsStopped(t *testing.T) {
	svc, _, f := newService(t, testConfig())
	svc.Start(context.Background())
	start(t, svc)
	svc.Close(time.Second)
	if f.state.Running() {
		t.Fatal("a task that shut down cleanly left the simulation recorded as running")
	}
}

func TestEditsAreKeptAndApplied(t *testing.T) {
	svc, _, _ := newService(t, testConfig())
	name := simulator.DefaultAPIs()[1].Name

	running, err := svc.UpdateAPI(simulator.APIConfig{Name: name, Rate: 5, Pct500: 10, LatencyMs: 200, DependsOn: []string{simulator.DefaultAPIs()[0].Name, simulator.DefaultAPIs()[0].Name}})
	if err != nil || running {
		t.Fatalf("update while stopped: running=%v err=%v", running, err)
	}
	got := svc.APIs()
	if got.Current[1].Rate != 5 || got.Current[1].Pct500 != 10 || len(got.Current[1].DependsOn) != 1 {
		t.Errorf("the edit was not kept, or the duplicate dependency was: %+v", got.Current[1])
	}
	if got.Defaults[1].Rate == 5 {
		t.Error("the defaults changed")
	}
	if got.Current[1].Path != simulator.DefaultAPIs()[1].Path {
		t.Error("the path is not the caller's to change")
	}

	start(t, svc)
	if running, err = svc.UpdateAPI(simulator.APIConfig{Name: name, Rate: 6, LatencyMs: 100}); err != nil || !running {
		t.Fatalf("update while running: running=%v err=%v", running, err)
	}
}

func TestReturnedSettingsAreCopies(t *testing.T) {
	svc, _, _ := newService(t, testConfig())
	got := svc.APIs()
	got.Current[0].Rate = 99
	got.Current[0].DependsOn = append(got.Current[0].DependsOn, "X")
	if svc.APIs().Current[0].Rate == 99 {
		t.Fatal("a caller changed the service's settings")
	}
}

func TestEditValidation(t *testing.T) {
	apis := simulator.DefaultAPIs()
	a, b := apis[0].Name, apis[1].Name
	ok := simulator.APIConfig{Name: a, Rate: 1, LatencyMs: 10}
	cases := map[string]func(c *simulator.APIConfig){
		"unknown api":      func(c *simulator.APIConfig) { c.Name = "NOPE" },
		"negative rate":    func(c *simulator.APIConfig) { c.Rate = -1 },
		"overflowing rate": func(c *simulator.APIConfig) { c.Rate = 1e-300 },
		"below the floor":  func(c *simulator.APIConfig) { c.Rate = minRate / 2 },
		"flooding rate":    func(c *simulator.APIConfig) { c.Rate = maxRate + 1 },
		"percentage > 100": func(c *simulator.APIConfig) { c.Pct403 = 101 },
		"negative pct":     func(c *simulator.APIConfig) { c.Pct404 = -1 },
		"zero latency":     func(c *simulator.APIConfig) { c.LatencyMs = 0 },
		"huge latency":     func(c *simulator.APIConfig) { c.LatencyMs = maxLatencyMs + 1 },
		"unknown dep":      func(c *simulator.APIConfig) { c.DependsOn = []string{"NOPE"} },
		"self dep":         func(c *simulator.APIConfig) { c.DependsOn = []string{a} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c := ok
			mutate(&c)
			if _, err := apply(apis, []simulator.APIConfig{c}); !errors.Is(err, ErrInvalid) {
				t.Fatalf("accepted: %v", err)
			}
		})
	}
	good := ok
	good.DependsOn = []string{b}
	if _, err := apply(apis, []simulator.APIConfig{good}); err != nil {
		t.Fatalf("rejected a valid edit: %v", err)
	}
	// A failed edit changes nothing.
	bad := ok
	bad.Rate = -1
	before := apis[0].Rate
	_, _ = apply(apis, []simulator.APIConfig{good, bad})
	if apis[0].Rate != before {
		t.Fatal("apply modified its input")
	}
}

func TestBacklogsCatchUpALateTab(t *testing.T) {
	svc, _, f := newService(t, testConfig())
	svc.Start(context.Background())
	f.health <- health.HealthEvent{APIID: "PAYMENTS_API_V1", HTTPStatus: "500", IsAnomaly: true}
	f.reports <- reports.Report{ID: "0-1", APIID: "PAYMENTS_API_V1", Report: "# why"}
	eventually(t, "both backlogs", func() bool { return len(svc.HealthBacklog()) == 1 && len(svc.ReportBacklog()) == 1 })
	if svc.HealthBacklog()[0].APIID != "PAYMENTS_API_V1" || svc.ReportBacklog()[0].Report != "# why" {
		t.Fatal("the backlog holds the wrong events")
	}
}

func TestBacklogsAreBounded(t *testing.T) {
	svc, _, _ := newService(t, testConfig())
	for i := 0; i < maxHealthBacklog+50; i++ {
		svc.addHealth(health.HealthEvent{StatusCount: int64(i)})
	}
	for i := 0; i < maxReportBacklog+50; i++ {
		svc.addReport(reports.Report{ID: string(rune('a' + i%26))})
	}
	h := svc.HealthBacklog()
	if len(h) != maxHealthBacklog || h[len(h)-1].StatusCount != int64(maxHealthBacklog+49) || h[0].StatusCount != 50 {
		t.Errorf("health backlog: len %d, first %d, last %d", len(h), h[0].StatusCount, h[len(h)-1].StatusCount)
	}
	if len(svc.ReportBacklog()) != maxReportBacklog {
		t.Errorf("report backlog: len %d", len(svc.ReportBacklog()))
	}
}

func TestAReaderThatFailsIsStartedAgain(t *testing.T) {
	svc, _, f := newService(t, testConfig())
	f.failing.Store(true)
	svc.Start(context.Background())
	eventually(t, "a second attempt", func() bool { return f.starts.Load() >= 2 })
	f.failing.Store(false)
	f.health <- health.HealthEvent{APIID: "A"}
	eventually(t, "the recovered reader to deliver", func() bool { return len(svc.HealthBacklog()) == 1 })
}

func TestProducerFailuresAreReportedOncePerInterval(t *testing.T) {
	svc, sk, _ := newService(t, testConfig())
	sk.err = errors.New("broker down")
	events, cancel := svc.hub.subscribe()
	defer cancel()
	svc.Start(context.Background())
	start(t, svc)
	eventually(t, "many failing sends", func() bool { return sk.count() > 20 })
	_, _ = svc.StopSimulation()

	var errs int
	for drained := false; !drained; {
		select {
		case e := <-events:
			if e.name == "simulator:error" {
				errs++
			}
		default:
			drained = true
		}
	}
	if errs != 1 {
		t.Fatalf("got %d error events for one burst of failures, want 1", errs)
	}
}

func TestNewFailsIfTheProducerCannotBeMade(t *testing.T) {
	_, err := New(testConfig(), quiet(), Deps{State: simstate.NewMemory(), NewSink: func() (simulator.Sink, func(), error) { return nil, nil, errors.New("bad key") }})
	if err == nil || !strings.Contains(err.Error(), "bad key") {
		t.Fatalf("got %v", err)
	}
}

func TestNewNeedsAStateStore(t *testing.T) {
	if _, err := New(testConfig(), quiet(), Deps{NewSink: func() (simulator.Sink, func(), error) { return &sink{}, func() {}, nil }}); err == nil {
		t.Fatal("a service with no store for the simulation's state was made")
	}
}

func TestNothingStartsAfterClose(t *testing.T) {
	svc, _, _ := newService(t, testConfig())
	svc.Start(context.Background())
	svc.Close(time.Second)
	if _, err := svc.StartSimulation(nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("start after close: %v", err)
	}
	if _, err := svc.UpdateAPI(simulator.APIConfig{Name: simulator.DefaultAPIs()[0].Name, Rate: 1, LatencyMs: 10}); !errors.Is(err, ErrClosed) {
		t.Fatalf("update after close: %v", err)
	}
	if svc.State().Running {
		t.Fatal("the simulation runs after close")
	}
}

func TestConcurrentEditsLeaveTheEngineAndTheSettingsAgreeing(t *testing.T) {
	svc, _, _ := newService(t, testConfig())
	name := simulator.DefaultAPIs()[0].Name
	var wg sync.WaitGroup
	for i := 1; i <= 40; i++ {
		wg.Add(1)
		go func(rate float64) {
			defer wg.Done()
			_, _ = svc.StartSimulation([]simulator.APIConfig{{Name: name, Rate: rate, LatencyMs: 10}})
			_, _ = svc.UpdateAPI(simulator.APIConfig{Name: name, Rate: rate, LatencyMs: 10})
		}(float64(i))
	}
	wg.Wait()
	if !svc.State().Running || svc.APIs().Current[0].Rate == 0 {
		t.Fatal("the simulation did not end up running with a rate")
	}
}

// Starts, stops, edits and a close at once, under -race: nothing may deadlock, and when it is
// over nothing runs and the table says so, whoever won each race.
func TestConcurrentStartStopAndCloseLeaveNothingRunning(t *testing.T) {
	for round := 0; round < 20; round++ {
		svc, _, f := newService(t, testConfig())
		svc.Start(context.Background())
		name := simulator.DefaultAPIs()[0].Name
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(3)
			go func(rate float64) {
				defer wg.Done()
				_, _ = svc.StartSimulation([]simulator.APIConfig{{Name: name, Rate: rate, LatencyMs: 10}})
			}(float64(i + 1))
			go func() {
				defer wg.Done()
				_, _ = svc.StopSimulation()
			}()
			go func() {
				defer wg.Done()
				_, _ = svc.UpdateAPI(simulator.APIConfig{Name: name, Rate: 2, LatencyMs: 10})
				_ = svc.State()
				_ = svc.Resources()
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(round%5) * time.Millisecond)
			svc.Close(time.Second)
		}()
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("a start, a stop and a close deadlocked")
		}
		if svc.State().Running {
			t.Fatalf("round %d: the engine runs after Close", round)
		}
		if f.state.Running() {
			t.Fatalf("round %d: the table still says running after Close", round)
		}
		if _, err := svc.StartSimulation(nil); !errors.Is(err, ErrClosed) {
			t.Fatalf("round %d: a start after Close: %v", round, err)
		}
	}
}

// A Config built another way than LoadConfig must not give a verifier an empty audience: a link
// signed for aud "" would then be accepted.
func TestNewRefusesASignedConfigWithoutAnAudience(t *testing.T) {
	cfg := testConfig()
	cfg.AccessPublicKey = goldenPublicKey
	for _, aud := range []string{"", "demo", "demo/", "/instance", "a/b/c"} {
		cfg.LaunchpadAud = aud
		_, err := New(cfg, quiet(), Deps{State: simstate.NewMemory(), NewSink: func() (simulator.Sink, func(), error) { return &sink{}, func() {}, nil }})
		if err == nil {
			t.Errorf("audience %q: New accepted a signed config", aud)
		}
	}
	cfg.LaunchpadAud = goldenAud
	svc, err := New(cfg, quiet(), Deps{State: simstate.NewMemory(), NewSink: func() (simulator.Sink, func(), error) { return &sink{}, func() {}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	svc.Close(time.Second)
}
