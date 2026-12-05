package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"lightninginv/internal/catalog"
	"lightninginv/internal/catalogstore"
	"lightninginv/internal/lightning"
	"lightninginv/internal/protocol"
)

// fakeStore keeps one record in memory and can be made to fail or to hold a call.
type fakeStore struct {
	mu      sync.Mutex
	rec     catalogstore.Record
	found   bool
	saves   int
	loads   int
	saveErr error
	loadErr error
	// inSave, when set, is closed when a Save starts, and Save then waits for release.
	inSave  chan struct{}
	release chan struct{}
}

func (f *fakeStore) Load(context.Context) (catalogstore.Record, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads++
	return f.rec, f.found, f.loadErr
}

func (f *fakeStore) Save(_ context.Context, r catalogstore.Record) error {
	f.mu.Lock()
	// Only the next Save is held.
	inSave, release := f.inSave, f.release
	f.inSave = nil
	f.mu.Unlock()
	if inSave != nil {
		close(inSave)
		<-release
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saves++
	if f.saveErr != nil {
		return f.saveErr
	}
	f.rec, f.found = r.Normalised(), true
	return nil
}

func (f *fakeStore) saved() (catalogstore.Record, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rec, f.saves
}

func (f *fakeStore) failWith(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saveErr = err
}

func newStoredSvc(t *testing.T, st *fakeStore) (*Service, *time.Time) {
	t.Helper()
	cat, _ := catalog.New(10)
	clock := time.Unix(1_000_000, 0)
	s := New(Options{DemoName: "d", Region: "us-east-1", Topic: "inventory_positions", Namespace: "ns",
		AccessToken: access, WorkerToken: wtok, Tables: &fakeTables{phase: lightning.PhaseActive}, Catalog: cat,
		Store: st, Now: func() time.Time { return clock }})
	s.setTable(lightning.PhaseActive, "", "")
	return s, &clock
}

func TestRestoreWithNothingSavedSavesTheStart(t *testing.T) {
	st := &fakeStore{}
	s, _ := newStoredSvc(t, st)
	if err := s.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec, saves := st.saved()
	if saves != 1 || rec.SKUs != catalog.MaxSKUs || rec.Locations != catalog.MaxLocations || rec.SizeLocked || rec.Active || rec.Epoch != 0 {
		t.Fatalf("%d saves, %+v: want the starting state, with no epoch (the clock's is no load's)", saves, rec)
	}
	if c := s.State().Catalogue; c.SKUs != catalog.MaxSKUs || c.Status != "not_loaded" {
		t.Fatalf("%+v", c)
	}
}

func TestRestoreFailuresStopTheTask(t *testing.T) {
	boom := errors.New("AccessDenied")
	st := &fakeStore{loadErr: boom}
	s, _ := newStoredSvc(t, st)
	if err := s.Restore(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("a store that cannot be read: %v", err)
	}
	// Nothing saved, and the starting state cannot be written: a missing permission shows now.
	st = &fakeStore{saveErr: boom}
	s, _ = newStoredSvc(t, st)
	if err := s.Restore(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("a store that cannot be written: %v", err)
	}
	// A record no control wrote is not carried on from.
	st = &fakeStore{found: true, rec: catalogstore.Record{SKUs: 0, Locations: 5}}
	s, _ = newStoredSvc(t, st)
	if err := s.Restore(context.Background()); err == nil {
		t.Fatal("an invalid record was restored")
	}
	if c := s.State().Catalogue; c.SKUs != catalog.MaxSKUs || c.SizeLocked {
		t.Fatalf("a refused record changed the state: %+v", c)
	}
}

// A control that is replaced carries on: the size and its lock, the load under the same epoch
// (so producers part-way through are not told to start again), and what was done.
func TestRestoreCarriesOnALoadThatWasUnderWay(t *testing.T) {
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	st := &fakeStore{found: true, rec: catalogstore.Record{
		SKUs: 100, Locations: 5, SizeLocked: true,
		Active: true, Epoch: 777, ShardsDone: []int{0, 1, 2}, Loaded: 30, Errors: 4, Started: started,
	}}
	s, _ := newStoredSvc(t, st)
	if err := s.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := s.State().Catalogue
	full, _ := catalog.New(10)
	small, _ := full.WithSize(catalog.Size{SKUs: 100, Locations: 5})
	if c.SKUs != 100 || c.Locations != 5 || !c.SizeLocked || c.Positions != small.Pairs() ||
		c.Status != "loading" || c.ShardsDone != 3 || c.Records != 30 || c.Errors != 4 {
		t.Fatalf("%+v", c)
	}
	if _, saves := st.saved(); saves != 0 {
		t.Fatalf("a restore wrote %d times", saves)
	}
	// A producer that kept loading under epoch 777 is given the same epoch and only what is left.
	p, _ := s.Heartbeat(hb("p1", "producer"))
	if p.SeedEpoch != 777 || len(p.SeedShards) != catalog.Shards-3 || p.SKUs != 100 || p.Locations != 5 {
		t.Fatalf("epoch %d, %d shards, %d x %d", p.SeedEpoch, len(p.SeedShards), p.SKUs, p.Locations)
	}
	for _, sh := range p.SeedShards {
		if sh <= 2 {
			t.Fatalf("shard %d was done and is leased again", sh)
		}
	}
	// And the size stays fixed.
	if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(200), Locations: ptr(5)}); !errors.Is(err, ErrConflict) {
		t.Fatalf("%v", err)
	}
	// The load that was restored is finished once the rest is reported, and it is not loaded again.
	for sh := 3; sh < catalog.Shards; sh++ {
		h := hb("p1", "producer")
		h.SeedEpoch, h.SeedDone, h.SeedRecords = 777, []int{sh}, map[int]int64{sh: 1}
		s.Heartbeat(h)
	}
	if c := s.State().Catalogue; c.Status != "loaded" {
		t.Fatalf("%+v", c)
	}
	if err := s.StartSeed(); !errors.Is(err, ErrConflict) {
		t.Fatalf("%v, want ErrConflict: the catalogue is loaded once", err)
	}
	if p, _ := s.Heartbeat(hb("p1", "producer")); p.SeedEpoch != 777 {
		t.Fatalf("epoch %d: a refused load changed the epoch", p.SeedEpoch)
	}
}

// Once-only survives a restart: a control that restores a load that was under way, or a finished
// one, refuses to start another, and writes nothing.
func TestRestoreRefusesASecondLoad(t *testing.T) {
	for name, rec := range map[string]catalogstore.Record{
		"running":  {SKUs: 100, Locations: 5, SizeLocked: true, Active: true, Epoch: 5, ShardsDone: []int{0}, Loaded: 3, Started: time.Now()},
		"finished": {SKUs: 100, Locations: 5, SizeLocked: true, Active: true, Epoch: 5, ShardsDone: allShards(), Loaded: 288, Started: time.Now()},
	} {
		t.Run(name, func(t *testing.T) {
			st := &fakeStore{found: true, rec: rec}
			s, _ := newStoredSvc(t, st)
			if err := s.Restore(context.Background()); err != nil {
				t.Fatal(err)
			}
			s.setTable(lightning.PhaseActive, "", "")
			s.Heartbeat(hb("p1", "producer"))
			if err := s.StartSeed(); !errors.Is(err, ErrConflict) {
				t.Fatalf("%v, want ErrConflict", err)
			}
			if _, saves := st.saved(); saves != 0 {
				t.Fatalf("a refused load wrote %d times", saves)
			}
		})
	}
}

func allShards() []int {
	all := make([]int, catalog.Shards)
	for i := range all {
		all[i] = i
	}
	return all
}

func TestRestoreOfAFixedSizeWithNoLoad(t *testing.T) {
	st := &fakeStore{found: true, rec: catalogstore.Record{SKUs: 10, Locations: 3, SizeLocked: true}}
	s, _ := newStoredSvc(t, st)
	if err := s.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := s.State().Catalogue; c.SKUs != 10 || !c.SizeLocked || c.Status != "not_loaded" {
		t.Fatalf("%+v", c)
	}
}

// A change is kept before it takes effect: if it cannot be kept it does not happen.
func TestAChangeIsKeptBeforeItTakesEffect(t *testing.T) {
	boom := errors.New("ProvisionedThroughputExceededException: slow down")
	yes := true

	t.Run("size", func(t *testing.T) {
		st := &fakeStore{}
		s, _ := newStoredSvc(t, st)
		if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(100), Locations: ptr(5)}); err != nil {
			t.Fatal(err)
		}
		if rec, _ := st.saved(); rec.SKUs != 100 || rec.Locations != 5 || rec.SizeLocked {
			t.Fatalf("kept %+v", rec)
		}
		st.failWith(boom)
		err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(200), Locations: ptr(5)})
		if !errors.Is(err, ErrUpstream) {
			t.Fatalf("%v, want ErrUpstream", err)
		}
		if contains(err.Error(), "Provisioned") {
			t.Fatalf("what the store said reached the caller: %v", err)
		}
		c := s.State().Catalogue
		// The answer to the request says it was not made. Nothing is waiting to be saved, so the
		// page does not say that something is.
		if c.SKUs != 100 || c.SaveError != "" {
			t.Fatalf("a size that was not kept took effect, or a banner says progress is unsaved: %+v", c)
		}
		st.failWith(nil)
		if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(200), Locations: ptr(5)}); err != nil {
			t.Fatal(err)
		}
		if c := s.State().Catalogue; c.SKUs != 200 || c.SaveError != "" {
			t.Fatalf("%+v", c)
		}
	})

	t.Run("load", func(t *testing.T) {
		st := &fakeStore{}
		s, _ := newStoredSvc(t, st)
		s.Heartbeat(hb("p1", "producer"))
		st.failWith(boom)
		if err := s.StartSeed(); !errors.Is(err, ErrUpstream) {
			t.Fatalf("%v, want ErrUpstream", err)
		}
		c := s.State().Catalogue
		p, _ := s.Heartbeat(hb("p1", "producer"))
		if c.Status != "not_loaded" || c.SizeLocked || p.SeedEpoch != 0 || len(p.SeedShards) != 0 {
			t.Fatalf("a load that was not kept started: %+v, plan %+v", c, p)
		}
		st.failWith(nil)
		if err := s.StartSeed(); err != nil {
			t.Fatal(err)
		}
		rec, _ := st.saved()
		if !rec.Active || !rec.SizeLocked || rec.Epoch != epoch0+1 || rec.Started.IsZero() || len(rec.ShardsDone) != 0 {
			t.Fatalf("kept %+v", rec)
		}
	})

	t.Run("events", func(t *testing.T) {
		st := &fakeStore{}
		s, _ := newStoredSvc(t, st)
		st.failWith(boom)
		if err := s.ChangeEvents(LoadChange{Running: &yes}); !errors.Is(err, ErrUpstream) {
			t.Fatalf("%v, want ErrUpstream", err)
		}
		if st := s.State(); st.Events.Running || st.Catalogue.SizeLocked {
			t.Fatalf("events started though the size could not be kept: %+v", st)
		}
		// Changing only the rate needs nothing kept.
		if err := s.ChangeEvents(LoadChange{Rate: ptr(20)}); err != nil {
			t.Fatal(err)
		}
		st.failWith(nil)
		if err := s.ChangeEvents(LoadChange{Running: &yes}); err != nil {
			t.Fatal(err)
		}
		if rec, _ := st.saved(); !rec.SizeLocked || rec.Active {
			t.Fatalf("kept %+v", rec)
		}
		// Once fixed, starting again does not write again.
		_, before := st.saved()
		no := false
		s.ChangeEvents(LoadChange{Running: &no})
		s.ChangeEvents(LoadChange{Running: &yes})
		if _, after := st.saved(); after != before {
			t.Fatalf("%d writes for a size that was fixed already", after-before)
		}
	})
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// The store is slow or stuck: the heartbeats and the state do not wait for it.
func TestAHeldStoreDoesNotBlockHeartbeatsOrState(t *testing.T) {
	inSave, release := make(chan struct{}), make(chan struct{})
	st := &fakeStore{inSave: inSave, release: release}
	s, _ := newStoredSvc(t, st)
	done := make(chan error, 1)
	go func() { done <- s.ChangeCatalogueSize(SizeChange{SKUs: ptr(100), Locations: ptr(5)}) }()
	select {
	case <-inSave:
	case <-time.After(5 * time.Second):
		t.Fatal("the store was not called")
	}
	served := make(chan struct{})
	go func() {
		s.Heartbeat(hb("p1", "producer"))
		s.Heartbeat(hb("q1", "query"))
		_ = s.State()
		close(served)
	}()
	select {
	case <-served:
	case <-time.After(2 * time.Second):
		t.Fatal("a heartbeat or the state waited for the store")
	}
	// The size has not taken effect while it is not kept.
	if c := s.State().Catalogue; c.SKUs != catalog.MaxSKUs {
		t.Fatalf("a size that is not kept yet took effect: %+v", c)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if c := s.State().Catalogue; c.SKUs != 100 {
		t.Fatalf("%+v", c)
	}
}

// Progress is kept by the loop, not by the heartbeats, and only when it changed.
func TestProgressIsKeptOnceWhenItChanges(t *testing.T) {
	st := &fakeStore{}
	s, _ := newStoredSvc(t, st)
	s.Heartbeat(hb("p1", "producer"))
	if err := s.StartSeed(); err != nil {
		t.Fatal(err)
	}
	_, base := st.saved()
	if s.flushProgress() {
		t.Fatal("failed")
	}
	if _, n := st.saved(); n != base {
		t.Fatalf("nothing changed and %d writes were made", n-base)
	}
	p, _ := s.Heartbeat(hb("p1", "producer"))
	h := hb("p1", "producer")
	h.SeedEpoch, h.SeedDone, h.SeedRecords, h.SeedErrors = p.SeedEpoch, []int{p.SeedShards[0], p.SeedShards[1]}, map[int]int64{p.SeedShards[0]: 40, p.SeedShards[1]: 2}, 3
	s.Heartbeat(h)
	if _, n := st.saved(); n != base {
		t.Fatal("a heartbeat wrote to the store itself")
	}
	if s.flushProgress() {
		t.Fatal("failed")
	}
	rec, n := st.saved()
	if n != base+1 || !reflect.DeepEqual(rec.ShardsDone, []int{p.SeedShards[0], p.SeedShards[1]}) || rec.Loaded != 42 || rec.Errors != 3 {
		t.Fatalf("%d writes, kept %+v", n-base, rec)
	}
	// The same shards reported again add nothing (the error count is a delta, so it is left out),
	// and there is nothing to keep.
	again := h
	again.SeedErrors = 0
	s.Heartbeat(again)
	s.flushProgress()
	if _, n2 := st.saved(); n2 != n {
		t.Fatalf("a repeated report was kept again")
	}
}

// A progress write that fails is tried again, and shows in the state while it fails.
func TestProgressThatCannotBeKeptIsRetried(t *testing.T) {
	st := &fakeStore{}
	s, _ := newStoredSvc(t, st)
	s.Heartbeat(hb("p1", "producer"))
	if err := s.StartSeed(); err != nil {
		t.Fatal(err)
	}
	p, _ := s.Heartbeat(hb("p1", "producer"))
	h := hb("p1", "producer")
	h.SeedEpoch, h.SeedDone, h.SeedRecords = p.SeedEpoch, []int{p.SeedShards[0]}, map[int]int64{p.SeedShards[0]: 9}
	s.Heartbeat(h)
	st.failWith(errors.New("throttled"))
	if !s.flushProgress() || !s.flushProgress() {
		t.Fatal("a failed write was not reported")
	}
	if c := s.State().Catalogue; c.SaveError == "" || c.ShardsDone != 1 {
		t.Fatalf("%+v", c)
	}
	st.failWith(nil)
	if s.flushProgress() {
		t.Fatal("failed")
	}
	if rec, _ := st.saved(); len(rec.ShardsDone) != 1 || rec.Loaded != 9 {
		t.Fatalf("kept %+v", rec)
	}
	if c := s.State().Catalogue; c.SaveError != "" {
		t.Fatalf("the failure still shows: %+v", c)
	}
}

// The whole of it: a control that is replaced mid-load, with the producers still running, finishes
// the load without starting it over.
func TestAReplacedControlFinishesTheLoadItWasRunning(t *testing.T) {
	st := &fakeStore{}
	a, _ := newStoredSvc(t, st)
	if err := a.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a.ChangeCatalogueSize(SizeChange{SKUs: ptr(100), Locations: ptr(5)}); err != nil {
		t.Fatal(err)
	}
	a.Heartbeat(hb("p1", "producer"))
	if err := a.StartSeed(); err != nil {
		t.Fatal(err)
	}
	plan, _ := a.Heartbeat(hb("p1", "producer"))
	epoch := plan.SeedEpoch
	done := plan.SeedShards[:40]
	h := hb("p1", "producer")
	h.SeedEpoch, h.SeedDone, h.SeedRecords = epoch, done, map[int]int64{}
	for _, sh := range done {
		h.SeedRecords[sh] = 3
	}
	a.Heartbeat(h)
	a.flushProgress()
	before := a.State().Catalogue

	// Control is replaced.
	b, _ := newStoredSvc(t, st)
	if err := b.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if after := b.State().Catalogue; !reflect.DeepEqual(after, before) {
		t.Fatalf("the replacement shows another catalogue:\n before %+v\n after  %+v", before, after)
	}
	// The producer reports again (it still holds epoch and the shards it finished). The shards
	// that were kept are not counted twice, and it is leased the rest under the same epoch.
	p, _ := b.Heartbeat(h)
	if p.SeedEpoch != epoch || len(p.SeedShards) != catalog.Shards-40 {
		t.Fatalf("epoch %d, %d shards left, want %d and %d", p.SeedEpoch, len(p.SeedShards), epoch, catalog.Shards-40)
	}
	if c := b.State().Catalogue; c.Records != before.Records {
		t.Fatalf("records %d, were %d: a shard counted twice", c.Records, before.Records)
	}
	rest := protocol.Heartbeat{ID: "p1", Role: "producer", SeedEpoch: epoch, SeedDone: p.SeedShards, SeedRecords: map[int]int64{}}
	for _, sh := range p.SeedShards {
		rest.SeedRecords[sh] = 3
	}
	b.Heartbeat(rest)
	if c := b.State().Catalogue; c.Status != "loaded" || c.ShardsDone != catalog.Shards {
		t.Fatalf("%+v", c)
	}
}

func TestTheSaveLoopKeepsProgressAndStops(t *testing.T) {
	st := &fakeStore{}
	s, _ := newStoredSvc(t, st)
	s.Heartbeat(hb("p1", "producer"))
	if err := s.StartSeed(); err != nil {
		t.Fatal(err)
	}
	p, _ := s.Heartbeat(hb("p1", "producer"))
	h := hb("p1", "producer")
	h.SeedEpoch, h.SeedDone, h.SeedRecords = p.SeedEpoch, []int{p.SeedShards[0]}, map[int]int64{p.SeedShards[0]: 5}
	s.Heartbeat(h)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { s.saveLoop(ctx); close(stopped) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if rec, _ := st.saved(); len(rec.ShardsDone) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the loop did not keep the progress")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("the loop did not stop with its context")
	}
}

// Without a store the service is what it was: nothing is kept, nothing fails.
func TestWithoutAStoreNothingIsKept(t *testing.T) {
	s := newSizedSvc(t)
	if err := s.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(100), Locations: ptr(5)}); err != nil {
		t.Fatal(err)
	}
	if s.flushProgress() {
		t.Fatal("failed")
	}
	if c := s.State().Catalogue; c.SKUs != 100 || c.Locations != 5 || c.SaveError != "" {
		t.Fatalf("%+v", c)
	}
	// The loop has nothing to do and returns at once, even when its context is live.
	done := make(chan struct{})
	go func() { s.saveLoop(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the save loop of a service with no store did not return")
	}
}

// While the progress is not in the store the page says so, and a refused change does not: it was
// not made, and its answer said so.
func TestTheBannerIsAboutUnsavedProgressOnly(t *testing.T) {
	st := &fakeStore{}
	s, _ := newStoredSvc(t, st)
	s.Heartbeat(hb("p1", "producer"))
	if err := s.StartSeed(); err != nil {
		t.Fatal(err)
	}
	st.failWith(errors.New("throttled"))
	yes := true
	if err := s.ChangeEvents(LoadChange{Running: &yes}); err != nil {
		t.Fatal(err) // the size was fixed by the load already: nothing to keep
	}
	if c := s.State().Catalogue; c.SaveError != "" {
		t.Fatalf("a banner with nothing unsaved: %+v", c)
	}
	p, _ := s.Heartbeat(hb("p1", "producer"))
	h := hb("p1", "producer")
	h.SeedEpoch, h.SeedDone, h.SeedRecords = p.SeedEpoch, []int{p.SeedShards[0]}, map[int]int64{p.SeedShards[0]: 1}
	s.Heartbeat(h)
	s.flushProgress()
	if c := s.State().Catalogue; c.SaveError == "" {
		t.Fatalf("progress is unsaved and the page does not say so: %+v", c)
	}
}

// A store that is down for minutes is a line a minute in the log, not one a second, and the line
// says what the store said and how long it has been failing.
func TestAStoreThatIsDownIsLoggedOnceInAWhile(t *testing.T) {
	l := &captured{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(l, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	st := &fakeStore{}
	s, _ := newStoredSvc(t, st)
	s.Heartbeat(hb("p1", "producer"))
	if err := s.StartSeed(); err != nil {
		t.Fatal(err)
	}
	p, _ := s.Heartbeat(hb("p1", "producer"))
	st.failWith(errors.New("ProvisionedThroughputExceededException: slow down"))
	for i := 0; i < 130; i++ {
		h := hb("p1", "producer")
		h.SeedEpoch, h.SeedErrors = p.SeedEpoch, 1 // a change to keep, every second
		s.Heartbeat(h)
		if !s.flushProgress() {
			t.Fatal("the flush did not fail")
		}
	}
	out := l.String()
	if n := strings.Count(out, "Could not save the catalogue's state"); n != 3 { // the 1st, 60th and 120th
		t.Fatalf("%d lines for 130 failures in a row, want 3:\n%s", n, out)
	}
	if !strings.Contains(out, "ProvisionedThroughputExceededException") || !strings.Contains(out, "failures_in_a_row=60") {
		t.Fatalf("the line does not say what the store said or for how long:\n%s", out)
	}
	st.failWith(nil)
	if s.flushProgress() {
		t.Fatal("failed")
	}
	if out := l.String(); !strings.Contains(out, "The catalogue's state is being saved again") || !strings.Contains(out, "failures_before=130") {
		t.Fatalf("the recovery is not logged:\n%s", out)
	}
}

type captured struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (c *captured) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *captured) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// Nothing the store said reaches a browser: not in the answer to the request that failed, and not
// in the state.
func TestWhatTheStoreSaidDoesNotReachTheBrowser(t *testing.T) {
	st := &fakeStore{}
	s, _ := newStoredSvc(t, st)
	h := newHandler(t, s)
	hdr := cookieHdr()
	hdr[CSRFHeader] = "1"
	secret := "AccessDeniedException: User: arn:aws:sts::123456789012:assumed-role/demo/task is not authorized"
	st.failWith(errors.New(secret))

	rec := do(h, "POST", "/api/catalogue/size", hdr, `{"skus":100,"locations":5}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	s.Heartbeat(hb("p1", "producer"))
	if rec := do(h, "POST", "/api/catalogue/load", hdr, ``); rec.Code != http.StatusBadGateway || contains(rec.Body.String(), "AccessDenied") {
		t.Fatalf("load: %d %s", rec.Code, rec.Body)
	}
	for _, body := range []string{rec.Body.String(), do(h, "GET", "/api/state", hdr, "").Body.String()} {
		for _, leak := range []string{"AccessDenied", "arn:aws", "123456789012", "assumed-role"} {
			if contains(body, leak) {
				t.Errorf("the browser was sent %q: %s", leak, body)
			}
		}
	}
}

// A size that is asked for faster than a person can choose one is refused, and the answers that
// cost nothing are not counted against it.
func TestSizeChangesAreRateLimited(t *testing.T) {
	st := &fakeStore{}
	s, clock := newStoredSvc(t, st)
	for i := 1; i <= 5; i++ { // the burst
		if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(100 + i), Locations: ptr(5)}); err != nil {
			t.Fatalf("change %d: %v", i, err)
		}
	}
	_, saves := st.saved()
	if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(200), Locations: ptr(5)}); !errors.Is(err, ErrTooMany) {
		t.Fatalf("%v, want ErrTooMany", err)
	}
	if _, n := st.saved(); n != saves {
		t.Fatal("a refused change was saved")
	}
	// The size that is there costs nothing, so it is answered.
	if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(105), Locations: ptr(5)}); err != nil {
		t.Fatalf("the size in force was refused: %v", err)
	}
	*clock = clock.Add(time.Second)
	if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(200), Locations: ptr(5)}); err != nil {
		t.Fatalf("after a second: %v", err)
	}
	// A fixed size is answered 409, not 429, however fast it is asked.
	yes := true
	if err := s.ChangeEvents(LoadChange{Running: &yes}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(300 + i), Locations: ptr(5)}); !errors.Is(err, ErrConflict) {
			t.Fatalf("%v, want ErrConflict", err)
		}
	}
}

// heldStart returns a service whose next save (the load's) is held, and a channel for what the
// load answers.
func heldStart(t *testing.T) (s *Service, st *fakeStore, started chan error, release func()) {
	t.Helper()
	inSave, rel := make(chan struct{}), make(chan struct{})
	st = &fakeStore{inSave: inSave, release: rel}
	s, _ = newStoredSvc(t, st)
	s.Heartbeat(hb("p1", "producer"))
	started = make(chan error, 1)
	go func() { started <- s.StartSeed() }()
	select {
	case <-inSave:
	case <-time.After(5 * time.Second):
		t.Fatal("the load did not reach the store")
	}
	return s, st, started, func() { close(rel) }
}

func settles(t *testing.T, what string, c <-chan error) error {
	t.Helper()
	select {
	case err := <-c:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not finish", what)
		return nil
	}
}

// Changes made while a load is being kept wait for it and then see that the size is fixed.
func TestASizeChangeBehindALoadSeesTheSizeFixed(t *testing.T) {
	s, _, started, release := heldStart(t)
	size := make(chan error, 1)
	go func() { size <- s.ChangeCatalogueSize(SizeChange{SKUs: ptr(100), Locations: ptr(5)}) }()
	select {
	case err := <-size:
		t.Fatalf("a size change went through while the load was being kept: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	release()
	if err := settles(t, "the load", started); err != nil {
		t.Fatal(err)
	}
	if err := settles(t, "the size change", size); !errors.Is(err, ErrConflict) {
		t.Fatalf("%v, want ErrConflict: the load had fixed the size", err)
	}
	if c := s.State().Catalogue; c.SKUs != catalog.MaxSKUs || !c.SizeLocked {
		t.Fatalf("%+v", c)
	}
}

// Starting the events behind a load finds the size fixed already and writes nothing of its own.
func TestStartingTheEventsBehindALoadWritesNothingMore(t *testing.T) {
	s, st, started, release := heldStart(t)
	yes := true
	events := make(chan error, 1)
	go func() { events <- s.ChangeEvents(LoadChange{Running: &yes}) }()
	// Wait until the events are queued behind the load, so what they do next is what they do
	// after the load has fixed the size, and not before it.
	select {
	case err := <-events:
		t.Fatalf("the events started while the load was being kept: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	release()
	if err := settles(t, "the load", started); err != nil {
		t.Fatal(err)
	}
	if err := settles(t, "the events", events); err != nil {
		t.Fatal(err)
	}
	if _, saves := st.saved(); saves != 1 {
		t.Fatalf("%d writes, want only the load's", saves)
	}
	if !s.State().Events.Running {
		t.Fatal("the events did not start")
	}
}

// Concurrent starts yield one load: the second waits behind the first's write and is refused, and
// only the first is kept.
func TestConcurrentStartsYieldOneLoad(t *testing.T) {
	s, st, first, release := heldStart(t)
	s.setTable(lightning.PhaseActive, "", "")
	second := make(chan error, 1)
	go func() { second <- s.StartSeed() }()
	select {
	case err := <-second:
		t.Fatalf("a second start went through while the first was being kept: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	// A progress flush queued behind the first start must not write the record from before it.
	s.mu.Lock()
	s.dirty = true
	s.mu.Unlock()
	flushed := make(chan bool, 1)
	go func() { flushed <- s.flushProgress() }()
	select {
	case <-flushed:
		t.Fatal("a flush went through while the first start was being kept")
	case <-time.After(200 * time.Millisecond):
	}
	release()
	if err := settles(t, "the first start", first); err != nil {
		t.Fatal(err)
	}
	if err := settles(t, "the second start", second); !errors.Is(err, ErrConflict) {
		t.Fatalf("%v, want ErrConflict", err)
	}
	if failed := <-flushed; failed {
		t.Fatal("the flush failed")
	}
	// The start was written once, and the flush behind it wrote the state after the start.
	if rec, saves := st.saved(); saves != 2 || !rec.Active || rec.Epoch != epoch0+1 {
		t.Fatalf("%d writes, active %v, epoch %d: want the start, then a flush of the started load", saves, rec.Active, rec.Epoch)
	}
}

// A start whose save fails changes nothing, hands out no epoch, and can be retried.
func TestStartWithAFailingSaveChangesNothingAndCanBeRetried(t *testing.T) {
	st := &fakeStore{}
	s, _ := newStoredSvc(t, st)
	s.Heartbeat(hb("p1", "producer"))
	st.failWith(errors.New("throttled"))
	if err := s.StartSeed(); !errors.Is(err, errSave) {
		t.Fatalf("%v, want errSave", err)
	}
	if c := s.State().Catalogue; c.Status != "not_loaded" || c.SizeLocked {
		t.Fatalf("%+v: a failed save changed the catalogue", c)
	}
	if p, _ := s.Heartbeat(hb("p1", "producer")); p.SeedEpoch != 0 || len(p.SeedShards) != 0 {
		t.Fatalf("%+v: an epoch was handed out for a load that was not kept", p)
	}
	if rec, _ := st.saved(); rec.Active || rec.Epoch != 0 {
		t.Fatalf("%+v kept", rec)
	}
	st.failWith(nil)
	if err := s.StartSeed(); err != nil {
		t.Fatalf("the retry: %v", err)
	}
	p, _ := s.Heartbeat(hb("p1", "producer"))
	if p.SeedEpoch != epoch0+1 {
		t.Fatalf("epoch %d, want %d: the same as a first try would have had", p.SeedEpoch, epoch0+1)
	}
	if rec, _ := st.saved(); !rec.Active || rec.Epoch != epoch0+1 {
		t.Fatalf("%+v", rec)
	}
}

// Shards a producer finished that the store never saw: after a restore they are not counted from a
// report that arrives before they are leased, and once leased they are counted exactly once.
func TestShardsDoneButNeverSavedAreCountedOnceAfterARestore(t *testing.T) {
	st := &fakeStore{}
	a, _ := newStoredSvc(t, st)
	if err := a.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.Heartbeat(hb("p1", "producer"))
	if err := a.StartSeed(); err != nil {
		t.Fatal(err)
	}
	p, _ := a.Heartbeat(hb("p1", "producer"))
	epoch := p.SeedEpoch
	h := hb("p1", "producer")
	h.SeedEpoch, h.SeedDone, h.SeedRecords = epoch, p.SeedShards[:10], map[int]int64{}
	for _, sh := range h.SeedDone {
		h.SeedRecords[sh] = 3
	}
	a.Heartbeat(h) // ten shards done in a's memory, and never flushed

	b, _ := newStoredSvc(t, st)
	if err := b.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := b.State().Catalogue; c.ShardsDone != 0 || c.Records != 0 || c.Status != "loading" {
		t.Fatalf("the replacement knows more than was kept: %+v", c)
	}
	b.Heartbeat(h) // the shards have no owner yet: this report counts for nothing
	if c := b.State().Catalogue; c.Records != 0 {
		t.Fatalf("a report of shards nobody leased counted: %+v", c)
	}
	b.Heartbeat(h) // leased to p1 by now, so p1's report is taken
	if c := b.State().Catalogue; c.ShardsDone != 10 || c.Records != 30 {
		t.Fatalf("%+v: want the ten shards counted once", c)
	}
	b.Heartbeat(h) // and a resend adds nothing
	if c := b.State().Catalogue; c.ShardsDone != 10 || c.Records != 30 {
		t.Fatalf("%+v: a resend counted again", c)
	}
	rest := hb("p1", "producer")
	rest.SeedEpoch, rest.SeedRecords = epoch, map[int]int64{}
	for sh := 10; sh < catalog.Shards; sh++ {
		rest.SeedDone = append(rest.SeedDone, sh)
		rest.SeedRecords[sh] = 3
	}
	b.Heartbeat(rest)
	if c := b.State().Catalogue; c.Status != "loaded" || c.Records != 3*catalog.Shards {
		t.Fatalf("%+v: want 192 records, each shard once", c)
	}
}

// A saved record that is not usable stops the restore, and it is a kind of error that is not
// worth trying again.
func TestARecordThatIsNotValidIsNotUsable(t *testing.T) {
	st := &fakeStore{found: true, rec: catalogstore.Record{SKUs: 5, Locations: 5, Active: true, Epoch: 3}} // a load on a free size
	s, _ := newStoredSvc(t, st)
	err := s.Restore(context.Background())
	if !errors.Is(err, catalogstore.ErrNotUsable) {
		t.Fatalf("%v, want ErrNotUsable", err)
	}
	// A store that could not be read is not.
	st = &fakeStore{loadErr: errors.New("timeout")}
	s, _ = newStoredSvc(t, st)
	if err := s.Restore(context.Background()); err == nil || errors.Is(err, catalogstore.ErrNotUsable) {
		t.Fatalf("%v", err)
	}
}

// A failure an hour after another is a new outage and is logged as the first of its run, not as
// the second; and the 429 on a size change says when to try again, as the console's do.
func TestAnOutageAfterALongQuietIsLoggedAtOnce(t *testing.T) {
	l := &captured{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(l, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	st := &fakeStore{}
	s, clock := newStoredSvc(t, st)
	st.failWith(errors.New("throttled"))
	if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(100), Locations: ptr(5)}); !errors.Is(err, ErrUpstream) {
		t.Fatal(err)
	}
	*clock = clock.Add(2 * time.Second) // the same outage: not logged again
	s.ChangeCatalogueSize(SizeChange{SKUs: ptr(101), Locations: ptr(5)})
	if n := strings.Count(l.String(), "Could not save the catalogue's state"); n != 1 {
		t.Fatalf("%d lines for two failures a moment apart, want 1:\n%s", n, l.String())
	}
	*clock = clock.Add(time.Hour) // another outage
	s.ChangeCatalogueSize(SizeChange{SKUs: ptr(102), Locations: ptr(5)})
	if n := strings.Count(l.String(), "Could not save the catalogue's state"); n != 2 || !strings.Contains(l.String(), "failures_in_a_row=1") {
		t.Fatalf("a failure an hour later was not logged as a new one:\n%s", l.String())
	}
}

// The store has a deadline of the service's own, whatever the store does with its context.
func TestAWriteToTheStoreHasADeadline(t *testing.T) {
	st := &deadlineStore{}
	s, _ := newStoredSvc(t, nil)
	s.o.Store = st
	if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(100), Locations: ptr(5)}); err != nil {
		t.Fatal(err)
	}
	if !st.sawDeadline {
		t.Fatal("the write had no deadline")
	}
}

type deadlineStore struct{ sawDeadline bool }

func (d *deadlineStore) Load(context.Context) (catalogstore.Record, bool, error) {
	return catalogstore.Record{}, false, nil
}

func (d *deadlineStore) Save(ctx context.Context, _ catalogstore.Record) error {
	_, d.sawDeadline = ctx.Deadline()
	return nil
}
