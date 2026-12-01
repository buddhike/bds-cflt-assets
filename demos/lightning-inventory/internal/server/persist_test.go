package server

import (
	"context"
	"errors"
	"reflect"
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
	inSave, release := f.inSave, f.release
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
	// The next load is the epoch after the one restored.
	for sh := 3; sh < catalog.Shards; sh++ {
		h := hb("p1", "producer")
		h.SeedEpoch, h.SeedDone, h.SeedRecords = 777, []int{sh}, map[int]int64{sh: 1}
		s.Heartbeat(h)
	}
	if c := s.State().Catalogue; c.Status != "loaded" {
		t.Fatalf("%+v", c)
	}
	if err := s.StartSeed(); err != nil {
		t.Fatal(err)
	}
	if rec, _ := st.saved(); rec.Epoch != 778 {
		t.Fatalf("the next load is epoch %d, want 778", rec.Epoch)
	}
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
		if c.SKUs != 100 || c.SaveError == "" {
			t.Fatalf("a size that was not kept took effect, or the failure is not shown: %+v", c)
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
	st := &fakeStore{inSave: make(chan struct{}), release: make(chan struct{})}
	s, _ := newStoredSvc(t, st)
	done := make(chan error, 1)
	go func() { done <- s.ChangeCatalogueSize(SizeChange{SKUs: ptr(100), Locations: ptr(5)}) }()
	select {
	case <-st.inSave:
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
	close(st.release)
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
	s.saveLoop(func() context.Context { c, cancel := context.WithCancel(context.Background()); cancel(); return c }())
}
