package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"lightninginv/internal/catalog"
	"lightninginv/internal/catalogstore"
	"lightninginv/internal/lightning"
)

// fakeSim is the simulation's table: the in-memory arbiter, with calls recorded and failures and
// holds that a test can set.
type fakeSim struct {
	mu       sync.Mutex
	mem      *catalogstore.MemorySimulation
	claims   [][]string
	releases [][]string
	claimErr error
	relErr   error
	// hold, when set, is closed by the next Claim when it starts, which then waits for proceed.
	hold    chan struct{}
	proceed chan struct{}
	// holdRelease, when set, makes every Release wait until it is closed: a table that hangs.
	holdRelease chan struct{}
	// A lost reply: the next Claim writes to the table and then does not say so. lostErr makes it
	// return that error (a timeout, a lost connection); lostSilently makes it return no error and
	// no win, as the table's own claim does when an SDK retry finds the write of the first attempt
	// and fails the revision condition.
	lostErr      error
	lostSilently bool
}

func newFakeSim() *fakeSim { return &fakeSim{mem: catalogstore.NewMemorySimulation()} }

func (f *fakeSim) Claim(ctx context.Context, loads []string) ([]string, error) {
	f.mu.Lock()
	f.claims = append(f.claims, slices.Clone(loads))
	err, hold, proceed := f.claimErr, f.hold, f.proceed
	f.hold = nil
	f.mu.Unlock()
	if hold != nil {
		close(hold)
		<-proceed
	}
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	lostErr, lostSilently := f.lostErr, f.lostSilently
	f.lostErr, f.lostSilently = nil, false
	f.mu.Unlock()
	won, err := f.mem.Claim(ctx, loads)
	switch {
	case err != nil:
		return nil, err
	case lostErr != nil:
		return nil, lostErr // written, and the answer never came
	case lostSilently:
		return nil, nil // written, and found again as somebody else's
	}
	return won, nil
}

func (f *fakeSim) Release(ctx context.Context, loads []string) error {
	f.mu.Lock()
	f.releases = append(f.releases, slices.Clone(loads))
	err, hang := f.relErr, f.holdRelease
	f.mu.Unlock()
	if hang != nil {
		<-hang
	}
	if err != nil {
		return err
	}
	return f.mem.Release(ctx, loads)
}

func (f *fakeSim) running() []string { return f.mem.Running() }

func (f *fakeSim) setErrs(claim, release error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claimErr, f.relErr = claim, release
}

func (f *fakeSim) counts() (claims, releases int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.claims), len(f.releases)
}

// newSimSvc is a service whose loads are claimed in sim, with an active table and a producer and
// a query worker alive.
func newSimSvc(t *testing.T, sim *fakeSim, st *fakeStore) *Service {
	t.Helper()
	cat, _ := catalog.New(10)
	opts := Options{DemoName: "d", Region: "us-east-1", Topic: "inventory_positions", Namespace: "ns",
		AccessToken: access, WorkerToken: wtok, Tables: &fakeTables{phase: lightning.PhaseActive}, Catalog: cat,
		Sim: sim, Now: func() time.Time { return time.Unix(1_000_000, 0) }}
	if st != nil {
		opts.Store = st
	}
	s := New(opts)
	s.setTable(lightning.PhaseActive, "", "")
	return s
}

func settleAll(t *testing.T, s *Service) {
	t.Helper()
	s.settleReleases()
}

func yes() *bool { b := true; return &b }
func no() *bool  { b := false; return &b }

// A second start is ignored, and the rate it brought is not applied. This is the change: before, the
// second caller's rate was applied.
func TestASecondEventsStartIsIgnoredAndItsRateIsNot(t *testing.T) {
	sim := newFakeSim()
	s := newSimSvc(t, sim, nil)
	settleAll(t, s)

	first, err := s.ApplyEvents(LoadChange{Running: yes(), Rate: ptr(20)})
	if err != nil || !first.Started || !first.Running || len(first.Ignored) != 0 {
		t.Fatalf("%+v, %v", first, err)
	}
	second, err := s.ApplyEvents(LoadChange{Running: yes(), Rate: ptr(150)})
	if err != nil {
		t.Fatal(err)
	}
	if second.Started || !second.Running || !slices.Equal(second.Ignored, []string{"events"}) {
		t.Fatalf("the second start: %+v, want started false, running true, events ignored", second)
	}
	if st := s.State().Events; !st.Running || st.Rate != 20 {
		t.Fatalf("the second caller's rate was applied: %+v", st)
	}
	if got := sim.running(); !slices.Equal(got, []string{"events"}) {
		t.Fatalf("the table says %v", got)
	}
	// A rate change that is not a start is still a rate change.
	if res, err := s.ApplyEvents(LoadChange{Rate: ptr(40)}); err != nil || res.Started || !res.Running || s.State().Events.Rate != 40 {
		t.Fatalf("%+v %v %+v", res, err, s.State().Events)
	}
}

func TestStartingTheEventsThroughTheAPIAnswersWhatHappened(t *testing.T) {
	sim := newFakeSim()
	s := newSimSvc(t, sim, nil)
	h := newHandler(t, s)
	hdr := cookieHdr()
	hdr[CSRFHeader] = "1"
	var first, second struct {
		Started bool     `json:"started"`
		Running bool     `json:"running"`
		Ignored []string `json:"ignored"`
		Demo    string   `json:"demo"`
		Events  struct {
			Running bool `json:"running"`
			Rate    int  `json:"rate"`
		} `json:"events"`
	}
	rec := do(h, "POST", "/api/events", hdr, `{"running":true,"rate":30}`)
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &first) != nil || !first.Started || !first.Running || first.Demo != "d" || first.Events.Rate != 30 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	rec = do(h, "POST", "/api/events", hdr, `{"running":true,"rate":199}`)
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &second) != nil {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	// The state is still there, for the page, and says the other caller's start stands.
	if second.Started || !second.Running || !slices.Equal(second.Ignored, []string{"events"}) || second.Events.Rate != 30 || second.Demo != "d" {
		t.Fatalf("%+v", second)
	}
	// A stop is a 200 as well, with started false and running false.
	rec = do(h, "POST", "/api/events", hdr, `{"running":false}`)
	var stopped struct{ Started, Running bool }
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &stopped) != nil || stopped.Started || stopped.Running {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

func TestQueryScenariosAreClaimedOneByOneAndTheRateBelongsToTheFirstStart(t *testing.T) {
	sim := newFakeSim()
	s := newSimSvc(t, sim, nil)
	settleAll(t, s)

	// From rest, a start sets the rate.
	res, err := s.ApplyQueries(LoadChange{Scenarios: map[string]bool{"by_sku": true}, Rate: ptr(50)})
	if err != nil || !res.Started || !res.Running || len(res.Ignored) != 0 || s.State().Queries.Rate != 50 {
		t.Fatalf("%+v %v %+v", res, err, s.State().Queries)
	}
	// "Start all" while one runs wins the other two and ignores the one that runs. Its rate is not
	// applied: the load was already running.
	res, err = s.ApplyQueries(LoadChange{Running: yes(), Rate: ptr(900)})
	if err != nil || !res.Started || !slices.Equal(res.Ignored, []string{"by_sku"}) {
		t.Fatalf("%+v %v", res, err)
	}
	if st := s.State().Queries; st.Rate != 50 || !st.ByScenario["by_locations"].Running || !st.ByScenario["by_key"].Running {
		t.Fatalf("%+v", st)
	}
	if got := sim.running(); !slices.Equal(got, []string{"by_key", "by_locations", "by_sku"}) {
		t.Fatalf("the table says %v", got)
	}
	// Everything runs: a start of all is ignored whole, and sets nothing.
	res, err = s.ApplyQueries(LoadChange{Running: yes(), Rate: ptr(7)})
	if err != nil || res.Started || !res.Running || !slices.Equal(res.Ignored, []string{"by_sku", "by_locations", "by_key"}) || s.State().Queries.Rate != 50 {
		t.Fatalf("%+v %v rate %d", res, err, s.State().Queries.Rate)
	}
	// Only the winners of a claim went to the table the third time: none was asked, as memory knew.
	// A re-rate that starts nothing is applied.
	if _, err := s.ApplyQueries(LoadChange{Rate: ptr(60)}); err != nil || s.State().Queries.Rate != 60 {
		t.Fatalf("%v %d", err, s.State().Queries.Rate)
	}
	// Stopping one, then starting it again from a load that still runs, keeps the rate.
	if _, err := s.ApplyQueries(LoadChange{Scenarios: map[string]bool{"by_sku": false}}); err != nil {
		t.Fatal(err)
	}
	if res, err := s.ApplyQueries(LoadChange{Scenarios: map[string]bool{"by_sku": true}, Rate: ptr(5)}); err != nil || !res.Started || s.State().Queries.Rate != 60 {
		t.Fatalf("%+v %v %d", res, err, s.State().Queries.Rate)
	}
	// Stop all, then a start with a rate is a start from rest again.
	if res, err := s.ApplyQueries(LoadChange{Running: no()}); err != nil || !res.Stopped || res.Running {
		t.Fatalf("%+v %v", res, err)
	}
	s.bg.Wait() // a stop tells the table in the background
	if got := sim.running(); len(got) != 0 {
		t.Fatalf("the table still says %v after a stop of everything", got)
	}
	if res, err := s.ApplyQueries(LoadChange{Running: yes(), Rate: ptr(5)}); err != nil || !res.Started || s.State().Queries.Rate != 5 {
		t.Fatalf("%+v %v %d", res, err, s.State().Queries.Rate)
	}
}

// Two people press Start at once: one wins, whatever the order, and exactly one rate stands.
func TestStartsFromManyTabsAtOnceHaveOneWinner(t *testing.T) {
	for _, kind := range []string{"events", "queries"} {
		sim := newFakeSim()
		s := newSimSvc(t, sim, nil)
		settleAll(t, s)
		var wg sync.WaitGroup
		var mu sync.Mutex
		var started []int
		for i := 1; i <= 24; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c := LoadChange{Running: yes(), Rate: ptr(i)}
				var res LoadResult
				var err error
				if kind == "events" {
					res, err = s.ApplyEvents(c)
				} else {
					res, err = s.ApplyQueries(c)
				}
				if err != nil {
					t.Error(err)
					return
				}
				if res.Started {
					mu.Lock()
					started = append(started, i)
					mu.Unlock()
				} else if !res.Running {
					t.Errorf("%s: a start that did not start says the load is not running: %+v", kind, res)
				}
			}()
		}
		wg.Wait()
		rate := s.State().Events.Rate
		if kind == "queries" {
			rate = s.State().Queries.Rate
		}
		// For the queries each scenario is a claim, and the callers that win some of them are
		// different people, so what is certain is that the rate is one request's, the first start's.
		if kind == "events" && (len(started) != 1 || started[0] != rate) {
			t.Errorf("events: started by %v, rate %d: one winner, and the rate of the winner", started, rate)
		}
		if kind == "queries" && (len(started) == 0 || rate < 1 || rate > 24) {
			t.Errorf("queries: started by %v, rate %d", started, rate)
		}
		// The table and the engine agree.
		got := len(sim.running())
		if (kind == "events" && got != 1) || (kind == "queries" && got != 3) {
			t.Errorf("%s: the table says %d loads run", kind, got)
		}
	}
}

// If the table cannot be reached a start fails: it is not started on the engine's word alone, and
// the page is told why.
func TestAStartFailsWhenTheTableCannotBeReached(t *testing.T) {
	sim := newFakeSim()
	s := newSimSvc(t, sim, nil)
	settleAll(t, s)
	boom := errors.New("dial tcp 10.0.0.1:443: i/o timeout with a secret detail")
	sim.setErrs(boom, nil)
	if _, err := s.ApplyEvents(LoadChange{Running: yes(), Rate: ptr(33)}); !errors.Is(err, ErrUpstream) || strings.Contains(err.Error(), "secret detail") || !strings.Contains(err.Error(), "nothing was started") {
		t.Fatalf("%v", err)
	}
	if _, err := s.ApplyQueries(LoadChange{Running: yes(), Rate: ptr(33)}); !errors.Is(err, ErrUpstream) {
		t.Fatalf("%v", err)
	}
	st := s.State()
	if st.Events.Running || st.Queries.Running || st.Events.Rate != 10 || st.Queries.Rate != 1 || st.Catalogue.SizeLocked {
		t.Fatalf("a start that failed changed the state: %+v", st)
	}
	if p, _ := s.Heartbeat(hb("p1", "producer")); p.Run {
		t.Fatal("a producer was told to run")
	}
	// Through the API it is a 502 with a message the page shows.
	h := newHandler(t, s)
	hdr := cookieHdr()
	hdr[CSRFHeader] = "1"
	rec := do(h, "POST", "/api/events", hdr, `{"running":true}`)
	if rec.Code != 502 || !strings.Contains(rec.Body.String(), "nothing was started") || strings.Contains(rec.Body.String(), "secret detail") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	// And a start works once the table is back.
	sim.setErrs(nil, nil)
	if res, err := s.ApplyEvents(LoadChange{Running: yes()}); err != nil || !res.Started {
		t.Fatalf("%+v %v", res, err)
	}
}

// The claim comes first. If the engine then cannot be started, the claim is given back, so the next
// try is a start and not a "second one".
func TestAClaimIsGivenBackWhenTheEngineDoesNotStart(t *testing.T) {
	sim := newFakeSim()
	st := &fakeStore{}
	s := newSimSvc(t, sim, st)
	settleAll(t, s)
	st.failWith(errors.New("ConditionalCheckFailed"))
	if _, err := s.ApplyEvents(LoadChange{Running: yes(), Rate: ptr(80)}); err == nil {
		t.Fatal("the events started with the size unsaved")
	}
	if got := sim.running(); len(got) != 0 {
		t.Fatalf("the table still says %v: the claim was not given back", got)
	}
	if s.State().Events.Running || s.State().Events.Rate != 10 {
		t.Fatalf("%+v", s.State().Events)
	}
	st.failWith(nil)
	if res, err := s.ApplyEvents(LoadChange{Running: yes(), Rate: ptr(80)}); err != nil || !res.Started || s.State().Events.Rate != 80 {
		t.Fatalf("%+v %v", res, err)
	}
	// The order: the claim is made before the size is saved.
	if c, _ := sim.counts(); c != 2 {
		t.Errorf("%d claims", c)
	}
}

// A release that cannot be written is owed: the next start writes it first, so it is not told "the
// load already runs" by a table that is only out of date.
func TestAReleaseThatFailedIsSettledBeforeTheNextStart(t *testing.T) {
	sim := newFakeSim()
	st := &fakeStore{}
	s := newSimSvc(t, sim, st)
	settleAll(t, s)
	st.failWith(errors.New("no space"))
	sim.setErrs(nil, errors.New("throttled"))
	if _, err := s.ApplyEvents(LoadChange{Running: yes()}); err == nil {
		t.Fatal("started")
	}
	// The release of the failed start was owed and could not be written.
	st.failWith(nil)
	sim.setErrs(nil, nil)
	// Make the claim visible as stale, as the failed release left it.
	if got := sim.running(); !slices.Equal(got, []string{"events"}) {
		t.Fatalf("the table says %v: the test needs the claim left behind", got)
	}
	res, err := s.ApplyEvents(LoadChange{Running: yes(), Rate: ptr(70)})
	if err != nil || !res.Started || len(res.Ignored) != 0 || s.State().Events.Rate != 70 {
		t.Fatalf("%+v %v: the stale claim was taken for a second start", res, err)
	}
}

// A stop changes the engine first and tells the table after. A table that cannot be told does not
// keep the load running, and the stop is retried until it is written.
func TestAStopStopsTheEngineEvenWhenTheTableCannotBeTold(t *testing.T) {
	sim := newFakeSim()
	s := newSimSvc(t, sim, nil)
	settleAll(t, s)
	if _, err := s.ApplyEvents(LoadChange{Running: yes()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyQueries(LoadChange{Running: yes()}); err != nil {
		t.Fatal(err)
	}
	sim.setErrs(nil, errors.New("throttled"))
	ev, qs := s.StopSimulation()
	if !ev.Stopped || !qs.Stopped {
		t.Fatalf("%+v %+v", ev, qs)
	}
	s.bg.Wait() // the background write fails, and the release stays owed
	if st := s.State(); st.Events.Running || st.Queries.Running {
		t.Fatalf("the engine still runs: %+v", st)
	}
	p, _ := s.Heartbeat(hb("p1", "producer"))
	q, _ := s.Heartbeat(hb("q1", "query"))
	if p.Run || q.Run || len(q.Scenarios) != 0 {
		t.Fatalf("workers are still told to run: %+v %+v", p, q)
	}
	if got := sim.running(); len(got) != 4 {
		t.Fatalf("the table says %v: the release could not be written", got)
	}
	// The table is back: the loop's retry writes the release.
	sim.setErrs(nil, nil)
	s.settleReleases()
	if got := sim.running(); len(got) != 0 {
		t.Fatalf("the release was not retried: %v", got)
	}
	_, releases := sim.counts()
	s.settleReleases()
	if _, again := sim.counts(); again != releases {
		t.Error("a settled release is written again")
	}
}

// A task that is given a table resets what a task before it left as running, without anyone
// asking, and before the first start can mistake it for a second one.
func TestAStaleRunningFlagIsResetWhenTheTaskStarts(t *testing.T) {
	sim := newFakeSim()
	if _, err := sim.mem.Claim(context.Background(), []string{"events", "by_sku", "by_key"}); err != nil {
		t.Fatal(err)
	}
	s := newSimSvc(t, sim, nil)
	// Nothing is running here, whatever the table says: a start is not "a second one".
	res, err := s.ApplyEvents(LoadChange{Running: yes(), Rate: ptr(25)})
	if err != nil || !res.Started || s.State().Events.Rate != 25 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := sim.running(); !slices.Equal(got, []string{"events"}) {
		t.Fatalf("the table says %v: the stale flags of the task before were not reset", got)
	}

	// And with no start at all, the loop of Run does it within a second.
	sim2 := newFakeSim()
	_, _ = sim2.mem.Claim(context.Background(), []string{"events", "by_locations"})
	s2 := newSimSvc(t, sim2, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s2.simLoop(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for len(sim2.running()) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the table still says %v", sim2.running())
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A task with no table configured is the arbiter itself and owes nothing.
	s3, _, _, _ := newSvc(t)
	if len(s3.release) != 0 {
		t.Errorf("a service with no table owes releases: %v", s3.release)
	}
}

// A stop's answer never waits for the table. The engine is stopped at once, the events and every
// scenario alike, and the call returns while the table is hanging: behind a start that is stuck in
// its claim, and behind a release that does not answer. The table is told in the background, when it
// can be. Launchpad gives the hook 10 s.
func TestAStopDoesNotWaitForAHangingTable(t *testing.T) {
	// A start is stuck in its claim, holding simMu.
	sim := newFakeSim()
	s := newSimSvc(t, sim, nil)
	settleAll(t, s)
	if _, err := s.ApplyEvents(LoadChange{Running: yes()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyQueries(LoadChange{Scenarios: map[string]bool{"by_key": true}}); err != nil {
		t.Fatal(err)
	}
	sim.mu.Lock()
	sim.hold, sim.proceed = make(chan struct{}), make(chan struct{})
	hold, proceed := sim.hold, sim.proceed
	sim.mu.Unlock()
	started := make(chan error, 1)
	go func() {
		_, err := s.ApplyQueries(LoadChange{Scenarios: map[string]bool{"by_sku": true}})
		started <- err
	}()
	<-hold // the start is in the table's hands, with simMu held, and does not come back
	stopped := make(chan struct{})
	go func() {
		s.StopSimulation()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the stop did not answer while the table hung: it waited for the start")
	}
	if st := s.State(); st.Events.Running || st.Queries.ByScenario["by_key"].Running {
		t.Fatalf("still running: %+v", st)
	}
	if p, _ := s.Heartbeat(hb("p1", "producer")); p.Run {
		t.Fatal("the producers' plan still says run")
	}
	if q, _ := s.Heartbeat(hb("q1", "query")); q.Run {
		t.Fatal("the plan still says run")
	}
	close(proceed)
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	// The table is told of the stop by the start that followed (it settles what is owed before it
	// claims), or by the loop within a second. The start won its scenario after the stop found it
	// not running, so that scenario runs and the table says exactly that and nothing stale.
	s.bg.Wait()
	s.settleReleases()
	if !s.State().Queries.ByScenario["by_sku"].Running || !slices.Equal(sim.running(), []string{"by_sku"}) {
		t.Fatalf("by_sku running %v, table %v", s.State().Queries.ByScenario["by_sku"].Running, sim.running())
	}

	// A release that hangs: the stop still answers at once, and the table is told when it unhangs.
	sim2 := newFakeSim()
	s2 := newSimSvc(t, sim2, nil)
	settleAll(t, s2)
	if _, err := s2.ApplyEvents(LoadChange{Running: yes()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.ApplyQueries(LoadChange{Running: yes()}); err != nil {
		t.Fatal(err)
	}
	hang := make(chan struct{})
	sim2.mu.Lock()
	sim2.holdRelease = hang
	sim2.mu.Unlock()
	done := make(chan struct{})
	go func() {
		ev, qs := s2.StopSimulation()
		if !ev.Stopped || !qs.Stopped {
			t.Errorf("%+v %+v", ev, qs)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stop did not answer while the release hung")
	}
	if st := s2.State(); st.Events.Running || st.Queries.Running {
		t.Fatalf("%+v", st)
	}
	if got := sim2.running(); len(got) != 4 {
		t.Fatalf("the table says %v while its release hangs", got)
	}
	close(hang)
	s2.bg.Wait()
	if got := sim2.running(); len(got) != 0 {
		t.Fatalf("the table was never told: %v", got)
	}
}

// The hook answers within its 10 s while the table hangs.
func TestTheControlHookAnswersWhileTheTableHangs(t *testing.T) {
	s, h, sim := newControlSvc(t)
	startEverything(t, s)
	hang := make(chan struct{})
	sim.mu.Lock()
	sim.holdRelease = hang
	sim.mu.Unlock()
	type result struct {
		code int
		a    answer
	}
	got := make(chan result, 1)
	go func() {
		code, a, _ := control(t, h, bearerHdr(ctok), stopBody)
		got <- result{code, a}
	}()
	select {
	case r := <-got:
		if r.code != 200 || r.a.Status != "applied" {
			t.Fatalf("%d %+v", r.code, r.a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the hook did not answer while the table hung")
	}
	if st := s.State(); st.Events.Running || st.Queries.Running {
		t.Fatalf("%+v", st)
	}
	close(hang)
	s.bg.Wait()
	if got := sim.running(); len(got) != 0 {
		t.Fatalf("the table was never told: %v", got)
	}
}

// The catalogue's load is seeding the table, not a simulation: a stop leaves it alone.
func TestStoppingTheSimulationLeavesTheCatalogueLoadRunning(t *testing.T) {
	sim := newFakeSim()
	st := &fakeStore{}
	s := newSimSvc(t, sim, st)
	settleAll(t, s)
	s.Heartbeat(hb("p1", "producer"))
	if err := s.StartSeed(); err != nil {
		t.Fatal(err)
	}
	before := s.State().Catalogue
	if _, err := s.ApplyEvents(LoadChange{Running: yes()}); err != nil {
		t.Fatal(err)
	}
	ev, qs := s.StopSimulation()
	if !ev.Stopped || qs.Stopped {
		t.Fatalf("%+v %+v", ev, qs)
	}
	after := s.State().Catalogue
	if after.Status != "loading" || after.Status != before.Status {
		t.Fatalf("the catalogue load was touched: %+v -> %+v", before, after)
	}
	p, _ := s.Heartbeat(hb("p1", "producer"))
	if len(p.SeedShards) == 0 || p.SeedEpoch == 0 {
		t.Fatalf("producers are no longer told to load: %+v", p)
	}
	if p.Run {
		t.Fatal("the events still run")
	}
}

// The simulation's lock order: a start that holds the claim never blocks a heartbeat or the state.
func TestAHeldClaimDoesNotBlockHeartbeatsOrState(t *testing.T) {
	sim := newFakeSim()
	s := newSimSvc(t, sim, nil)
	settleAll(t, s)
	sim.mu.Lock()
	sim.hold, sim.proceed = make(chan struct{}), make(chan struct{})
	hold, proceed := sim.hold, sim.proceed
	sim.mu.Unlock()
	go func() { _, _ = s.ApplyEvents(LoadChange{Running: yes()}) }()
	<-hold
	done := make(chan struct{})
	go func() {
		s.Heartbeat(hb("p1", "producer"))
		_ = s.State()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a heartbeat waited for the table")
	}
	close(proceed)
}

// A claim that is lost for a load this task is not running is its own stale write: there is one
// control task. It is released and claimed again, with a warning, and the start goes ahead. A load
// this task is running stays a lost claim.
func TestALostClaimForALoadNotRunningHereIsReleasedAndClaimedAgain(t *testing.T) {
	l := &captured{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(l, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	sim := newFakeSim()
	s := newSimSvc(t, sim, nil)
	settleAll(t, s)
	if _, err := sim.mem.Claim(context.Background(), []string{"events", "by_key"}); err != nil { // stale
		t.Fatal(err)
	}
	res, err := s.ApplyEvents(LoadChange{Running: yes(), Rate: ptr(90)})
	if err != nil || !res.Started || !res.Running || len(res.Ignored) != 0 || !s.State().Events.Running || s.State().Events.Rate != 90 {
		t.Fatalf("%+v %v %+v", res, err, s.State().Events)
	}
	res, err = s.ApplyQueries(LoadChange{Running: yes(), Rate: ptr(90)})
	if err != nil || !res.Started || len(res.Ignored) != 0 || !s.State().Queries.ByScenario["by_key"].Running {
		t.Fatalf("%+v %v %+v", res, err, s.State().Queries)
	}
	out := l.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "events") || !strings.Contains(out, "by_key") || strings.Contains(out, "by_sku") {
		t.Fatalf("the log:\n%s", out)
	}
	// A load this task runs is still a lost claim: its second start is ignored, with no warning.
	before := strings.Count(l.String(), "level=WARN")
	res, err = s.ApplyEvents(LoadChange{Running: yes(), Rate: ptr(12)})
	if err != nil || res.Started || !slices.Equal(res.Ignored, []string{"events"}) || s.State().Events.Rate != 90 {
		t.Fatalf("%+v %v", res, err)
	}
	if strings.Count(l.String(), "level=WARN") != before {
		t.Error("an ignored second start warned")
	}
}

// A claim that is written and whose answer never comes back must not leave the table saying
// "running" while the engine is stopped. Two ways it happens: the call fails (a timeout, a lost
// connection) after the table has it, or the SDK retries the write and the retry fails the revision
// condition because the first attempt went through, so the claim reads its own write and calls it
// lost. Neither may leave a Start ignored for good, a Stop that finds nothing to stop, or a hook
// that answers noop for a table that is wrong.
func TestAClaimWhoseAnswerWasLostRecovers(t *testing.T) {
	boom := errors.New("RequestCanceled: request context canceled after the write, with a secret detail")

	t.Run("the call fails after the write", func(t *testing.T) {
		sim := newFakeSim()
		s := newSimSvc(t, sim, nil)
		settleAll(t, s)
		sim.mu.Lock()
		sim.lostErr = boom
		sim.mu.Unlock()
		if _, err := s.ApplyEvents(LoadChange{Running: yes(), Rate: ptr(40)}); !errors.Is(err, ErrUpstream) || strings.Contains(err.Error(), "secret detail") {
			t.Fatalf("%v", err)
		}
		if got := sim.running(); !slices.Equal(got, []string{"events"}) || s.State().Events.Running {
			t.Fatalf("the table says %v and the engine runs %v: the test needs the write to have gone through", got, s.State().Events.Running)
		}
		// The release of what the claim asked for is owed, so a Stop finds the table wrong and
		// puts it right, although it has nothing to stop.
		s.StopSimulation()
		s.bg.Wait()
		if got := sim.running(); len(got) != 0 {
			t.Fatalf("a stop left the table saying %v", got)
		}
		// And a Start is a start, not a second one.
		if res, err := s.ApplyEvents(LoadChange{Running: yes(), Rate: ptr(40)}); err != nil || !res.Started || s.State().Events.Rate != 40 {
			t.Fatalf("%+v %v", res, err)
		}
	})

	t.Run("the call fails after the write and the next Start comes at once", func(t *testing.T) {
		sim := newFakeSim()
		s := newSimSvc(t, sim, nil)
		settleAll(t, s)
		sim.mu.Lock()
		sim.lostErr = boom
		sim.mu.Unlock()
		if _, err := s.ApplyQueries(LoadChange{Scenarios: map[string]bool{"by_sku": true, "by_key": true}}); err == nil {
			t.Fatal("started")
		}
		if got := sim.running(); len(got) != 2 {
			t.Fatalf("the table says %v", got)
		}
		// Settled before the claim: not "already running".
		res, err := s.ApplyQueries(LoadChange{Scenarios: map[string]bool{"by_sku": true, "by_key": true}, Rate: ptr(30)})
		if err != nil || !res.Started || len(res.Ignored) != 0 || s.State().Queries.Rate != 30 {
			t.Fatalf("%+v %v", res, err)
		}
	})

	t.Run("the claim reads its own write and calls it lost", func(t *testing.T) {
		l := &captured{}
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(l, nil)))
		t.Cleanup(func() { slog.SetDefault(old) })

		sim := newFakeSim()
		s, h, _ := newControlSvcWith(t, sim)
		settleAll(t, s)
		sim.mu.Lock()
		sim.lostSilently = true
		sim.mu.Unlock()
		// The Start recovers in the same request: the stale write is released and claimed again.
		res, err := s.ApplyEvents(LoadChange{Running: yes(), Rate: ptr(60)})
		if err != nil || !res.Started || len(res.Ignored) != 0 || !s.State().Events.Running || s.State().Events.Rate != 60 {
			t.Fatalf("%+v %v %+v", res, err, s.State().Events)
		}
		if !strings.Contains(l.String(), "level=WARN") {
			t.Errorf("no warning:\n%s", l.String())
		}
		if got := sim.running(); !slices.Equal(got, []string{"events"}) {
			t.Fatalf("the table says %v", got)
		}
		// The hook stops it: applied, and the table is put right.
		code, a, raw := control(t, h, bearerHdr(ctok), stopBody)
		if code != 200 || a.Status != "applied" {
			t.Fatalf("%d %s", code, raw)
		}
		s.bg.Wait()
		if got := sim.running(); len(got) != 0 {
			t.Fatalf("the table says %v after the stop", got)
		}
		// And again: a noop, and a Start works.
		if _, a, _ := control(t, h, bearerHdr(ctok), stopBody); a.Status != "noop" {
			t.Errorf("%+v", a)
		}
		if res, err := s.ApplyEvents(LoadChange{Running: yes()}); err != nil || !res.Started {
			t.Fatalf("%+v %v", res, err)
		}
	})

	t.Run("a scenario's claim reads its own write", func(t *testing.T) {
		sim := newFakeSim()
		s := newSimSvc(t, sim, nil)
		settleAll(t, s)
		sim.mu.Lock()
		sim.lostSilently = true
		sim.mu.Unlock()
		res, err := s.ApplyQueries(LoadChange{Running: yes(), Rate: ptr(70)})
		if err != nil || !res.Started || len(res.Ignored) != 0 || s.State().Queries.Rate != 70 {
			t.Fatalf("%+v %v %+v", res, err, s.State().Queries)
		}
		for _, sc := range []string{"by_sku", "by_locations", "by_key"} {
			if !s.State().Queries.ByScenario[sc].Running {
				t.Errorf("%s does not run", sc)
			}
		}
	})

	t.Run("a start whose claim and re-claim both fail owes everything back", func(t *testing.T) {
		sim := newFakeSim()
		s := newSimSvc(t, sim, nil)
		settleAll(t, s)
		sim.mu.Lock()
		sim.lostSilently = true
		sim.mu.Unlock()
		// The release between the two claims fails, so the start fails; nothing runs, and what was
		// written is owed.
		sim.setErrs(nil, errors.New("throttled"))
		if _, err := s.ApplyEvents(LoadChange{Running: yes()}); err == nil || s.State().Events.Running {
			t.Fatalf("%v %+v", err, s.State().Events)
		}
		sim.setErrs(nil, nil)
		if res, err := s.ApplyEvents(LoadChange{Running: yes(), Rate: ptr(33)}); err != nil || !res.Started || s.State().Events.Rate != 33 {
			t.Fatalf("%+v %v", res, err)
		}
	})
}
