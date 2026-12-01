// Package server is the control service: the web UI and its API, the access gate, the
// read-only view of the Lightning Table (Terraform makes and removes it), and the plan the
// producer and query tasks poll for.
package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"lightninginv/internal/catalog"
	"lightninginv/internal/catalogstore"
	"lightninginv/internal/confluentmetrics"
	"lightninginv/internal/cw"
	"lightninginv/internal/lightning"
	"lightninginv/internal/protocol"
	"lightninginv/internal/worker"
)

// Errors the HTTP layer maps to a status.
var (
	// ErrInvalid is a request the server will not apply: out of bounds.
	ErrInvalid = errors.New("invalid request")
	// ErrConflict is a request that is fine but not now.
	ErrConflict = errors.New("not possible now")
)

// aliveFor is how long after its last heartbeat a worker counts. It must stay longer than
// worker.StaleAfter: a worker cut off from control stops itself before its share is reassigned.
const aliveFor = 5 * time.Second

// Tables reads the Lightning Table of the topic. Terraform makes it, so the app only looks.
type Tables interface {
	Status(ctx context.Context) (phase lightning.Phase, message string, err error)
}

// LatencyReader reads the charts' data (CloudWatch).
type LatencyReader interface {
	Read(ctx context.Context, now time.Time, window time.Duration) (map[string]*cw.Series, error)
}

// UsageReader reads Confluent's own metrics for the table.
type UsageReader interface {
	Usage(ctx context.Context, now time.Time) (confluentmetrics.Usage, error)
}

// Options are what a Service needs besides its config.
type Options struct {
	DemoName, Region, Topic, Namespace string
	AccessToken, WorkerToken           string
	Tables                             Tables
	Latency                            LatencyReader
	Usage                              UsageReader
	// Catalog is the density of the population the console accepts positions from, the same as
	// the producers' and at the full size. The size in use is the one the operator chose
	// (catalogueSize), which control also tells the workers in every plan.
	Catalog catalog.Catalog
	// Store keeps the catalogue's state (its size and the progress of its load) across a
	// restart of this task. Nil keeps it in memory only, as the tests do.
	Store catalogstore.Store
	// Positions and Writer are the console's look-up and write. The console answers 503 while
	// either is nil.
	Positions PositionReader
	Writer    PositionWriter
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

type load struct {
	running bool
	rate    int
}

// queryLoad is the queries: a rate in total and the scenarios that run. running of the
// embedded load is true when at least one scenario runs.
type queryLoad struct {
	load
	scenarios map[string]bool
}

type workerInfo struct {
	role string
	seen time.Time
}

type shard struct {
	owner string
	done  bool
}

// bucket is one second of what the workers reported.
type bucket struct {
	produced, produceErrs int64
	queries               map[string]protocol.QueryStats
}

// Service holds the state of the demo in memory.
type Service struct {
	o Options

	// saveMu serialises everything that writes the catalogue's state to the store, and the
	// changes that must be kept before they take effect. It is taken before mu, never inside it:
	// a call to the store is never made with mu held, so the heartbeats do not wait for it.
	saveMu sync.Mutex
	// saveFailures counts the failed writes to the store in a row, for the log. saveMu guards it.
	saveFailures    int
	lastSaveFailure time.Time
	// sizeChanges bounds how often the size is changed.
	sizeChanges *tokenBucket

	mu      sync.Mutex
	events  load
	queries queryLoad
	workers map[string]*workerInfo
	buckets map[int64]*bucket
	cat     catalogueSize
	seed    struct {
		epoch   int // loads started so far; reports of an older one are ignored
		active  bool
		shards  [catalog.Shards]shard
		loaded  int64
		errors  int64
		started time.Time
	}
	table struct {
		phase   lightning.Phase
		message string
		err     string
	}
	// dirty says the load's progress changed since it was last kept; the save loop keeps it.
	dirty bool
	// saveErr is what the state says while the load's progress is not in the store ("" when it is).
	saveErr  string
	usage    confluentmetrics.Usage
	usageErr string
	latCache map[time.Duration]latEntry
	latFly   map[time.Duration]*latCall
	latErr   map[time.Duration]latErrEntry

	// console is the read-after-write panel's limits and its place in line (inventory.go).
	console consoleState
}

type latEntry struct {
	at     time.Time
	series map[string]*cw.Series
}

type latErrEntry struct {
	at  time.Time
	err error
}

// latCall is a CloudWatch read in flight, which requests for the same range wait for.
type latCall struct {
	done   chan struct{}
	series map[string]*cw.Series
	err    error
}

// New returns a Service with both loads stopped at their default rates.
func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	svc := &Service{
		o:        o,
		events:   load{rate: worker.DefaultEventsPerSec},
		queries:  queryLoad{load: load{rate: worker.DefaultQueriesPerSec}, scenarios: map[string]bool{}},
		workers:  map[string]*workerInfo{},
		buckets:  map[int64]*bucket{},
		latCache: map[time.Duration]latEntry{},
		latFly:   map[time.Duration]*latCall{},
		latErr:   map[time.Duration]latErrEntry{},
		console:  newConsoleState(o.Now()),

		sizeChanges: newTokenBucket(MaxSizeChangesPerSec, sizeChangeBurst, o.Now()),
	}
	// Control's state is in memory, so a restarted control would count its loads from 0 again
	// and could reuse an epoch a producer already holds, which that producer would take for the
	// same load. Counting from the start time makes a restart's epochs new ones.
	svc.seed.epoch = int(o.Now().Unix())
	// The catalogue is the full one until the operator chooses a smaller one.
	svc.cat.size = catalog.FullSize
	svc.cat.positions = svc.positionsAt(catalog.FullSize)
	return svc
}

func (s *Service) aliveLocked(role string, now time.Time) []string {
	var ids []string
	for id, w := range s.workers {
		if w.role == role && now.Sub(w.seen) <= aliveFor {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// Heartbeat takes a worker's report and answers with its plan.
func (s *Service) Heartbeat(hb protocol.Heartbeat) (protocol.Plan, error) {
	if hb.ID == "" || len(hb.ID) > 64 || (hb.Role != "producer" && hb.Role != "query") || !hb.Valid() {
		return protocol.Plan{}, ErrInvalid
	}
	now := s.o.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workers[hb.ID] = &workerInfo{role: hb.Role, seen: now}
	for id, w := range s.workers {
		if now.Sub(w.seen) > time.Minute {
			delete(s.workers, id)
		}
	}
	b := s.bucketLocked(now)
	b.produced += hb.Produced
	b.produceErrs += hb.ProduceErrors
	for sc, st := range hb.Queries {
		if !slices.Contains(protocol.Scenarios, sc) {
			continue
		}
		if b.queries == nil {
			b.queries = map[string]protocol.QueryStats{}
		}
		cur := b.queries[sc]
		cur.OK += st.OK
		cur.Errors += st.Errors
		cur.Dropped += st.Dropped
		cur.Rows += st.Rows
		b.queries[sc] = cur
	}

	switch hb.Role {
	case "producer":
		// Only a report of the current load counts: one from an earlier load (a producer
		// that has not yet seen the new epoch) must not mark this load's shards done.
		if s.seed.active && hb.SeedEpoch == s.seed.epoch {
			if hb.SeedErrors > 0 {
				s.seed.errors += hb.SeedErrors
				s.dirty = true
			}
			for _, sh := range hb.SeedDone {
				// A shard counts once, when its owner first reports it done: a resend (a lost
				// answer) or a report from a worker the shard was taken from adds nothing.
				if sh >= 0 && sh < catalog.Shards && s.seed.shards[sh].owner == hb.ID && !s.seed.shards[sh].done {
					s.seed.shards[sh].done = true
					s.seed.loaded += hb.SeedRecords[sh]
					s.dirty = true
				}
			}
		}
		n := len(s.aliveLocked("producer", now))
		plan := protocol.Plan{Run: s.events.running, Rate: float64(s.events.rate) / float64(max(n, 1)), Workers: n,
			SKUs: s.cat.size.SKUs, Locations: s.cat.size.Locations}
		if s.seed.active {
			s.assignSeedLocked(now)
			var mine []int
			for i, sh := range s.seed.shards {
				if !sh.done && sh.owner == hb.ID {
					mine = append(mine, i)
				}
			}
			plan.SeedShards = mine
			plan.SeedEpoch = s.seed.epoch
			plan.SeedRate = float64(worker.SeedRecordsPerSec) / float64(max(s.seedProducersLocked(), 1))
		}
		return plan, nil
	default:
		n := len(s.aliveLocked("query", now))
		var on []string
		for _, sc := range protocol.Scenarios {
			if s.queries.scenarios[sc] {
				on = append(on, sc)
			}
		}
		return protocol.Plan{Run: len(on) > 0, Scenarios: on, Rate: float64(s.queries.rate) / float64(max(n, 1)), Workers: n,
			SKUs: s.cat.size.SKUs, Locations: s.cat.size.Locations}, nil
	}
}

func (s *Service) bucketLocked(now time.Time) *bucket {
	sec := now.Unix()
	b := s.buckets[sec]
	if b == nil {
		b = &bucket{}
		s.buckets[sec] = b
		for k := range s.buckets {
			if k < sec-30 {
				delete(s.buckets, k)
			}
		}
	}
	return b
}

// assignSeedLocked leases every shard that is not done to an alive producer: a shard
// whose owner has gone is given to the producer that owns the fewest.
func (s *Service) assignSeedLocked(now time.Time) {
	alive := s.aliveLocked("producer", now)
	if len(alive) == 0 {
		return
	}
	owned := map[string]int{}
	isAlive := map[string]bool{}
	for _, id := range alive {
		isAlive[id] = true
	}
	for _, sh := range s.seed.shards {
		if !sh.done && isAlive[sh.owner] {
			owned[sh.owner]++
		}
	}
	for i := range s.seed.shards {
		sh := &s.seed.shards[i]
		if sh.done || isAlive[sh.owner] {
			continue
		}
		best := alive[0]
		for _, id := range alive {
			if owned[id] < owned[best] {
				best = id
			}
		}
		sh.owner = best
		owned[best]++
	}
}

// seedProducersLocked counts the producers that still have a shard to load.
func (s *Service) seedProducersLocked() int {
	owners := map[string]bool{}
	for _, sh := range s.seed.shards {
		if !sh.done && sh.owner != "" {
			owners[sh.owner] = true
		}
	}
	return len(owners)
}

// LoadChange is what the browser may ask of a load: run or stop it, and its rate.
//
// For the queries, Running starts or stops every scenario ("start all", "stop all") and
// Scenarios starts or stops single ones by name (applied after Running). The events have no
// scenarios.
type LoadChange struct {
	Running   *bool           `json:"running"`
	Rate      *int            `json:"rate"`
	Scenarios map[string]bool `json:"scenarios,omitempty"`
}

// checkRate refuses a rate outside 1..maxRate.
func checkRate(rate *int, maxRate int) error {
	if rate != nil && (*rate < 1 || *rate > maxRate) {
		return fmt.Errorf("%w: the rate must be from 1 to %d per second", ErrInvalid, maxRate)
	}
	return nil
}

// change applies a change to the events (the only load that has no table requirement).
func (s *Service) change(l *load, c LoadChange, maxRate int) error {
	if len(c.Scenarios) > 0 {
		return fmt.Errorf("%w: this load has no scenarios", ErrInvalid)
	}
	if err := checkRate(c.Rate, maxRate); err != nil {
		return err
	}
	if c.Running != nil && *c.Running {
		// The events write positions of the catalogue as it is now: from here on it is that
		// one, whatever the load of the catalogue does later. The size is fixed, and kept, before
		// the first of them is sent.
		if err := s.fixSize(); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.Rate != nil {
		l.rate = *c.Rate
	}
	if c.Running != nil {
		l.running = *c.Running
	}
	return nil
}

// ChangeEvents starts, stops or re-rates the live events (1..200 per second).
func (s *Service) ChangeEvents(c LoadChange) error {
	return s.change(&s.events, c, worker.MaxEventsPerSec)
}

// ChangeQueries starts, stops or re-rates the queries (1..1000 per second, in total, shared
// equally by the scenarios that run). Each scenario starts and stops on its own.
func (s *Service) ChangeQueries(c LoadChange) error {
	if err := checkRate(c.Rate, worker.MaxQueriesPerSec); err != nil {
		return err
	}
	if len(c.Scenarios) > len(protocol.Scenarios) {
		return fmt.Errorf("%w: too many scenarios", ErrInvalid)
	}
	names := make([]string, 0, len(c.Scenarios))
	for sc := range c.Scenarios {
		names = append(names, sc)
	}
	sort.Strings(names)
	for _, sc := range names {
		if !slices.Contains(protocol.Scenarios, sc) {
			return fmt.Errorf("%w: unknown scenario %q", ErrInvalid, sc)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := map[string]bool{}
	for sc, on := range s.queries.scenarios {
		next[sc] = on
	}
	if c.Running != nil {
		for _, sc := range protocol.Scenarios {
			next[sc] = *c.Running
		}
	}
	for sc, on := range c.Scenarios {
		next[sc] = on
	}
	anyOn := false
	for _, on := range next {
		anyOn = anyOn || on
	}
	// Only a start needs the table: stopping is always allowed.
	starts := false
	for sc, on := range next {
		starts = starts || (on && !s.queries.scenarios[sc])
	}
	if starts && s.table.phase != lightning.PhaseActive {
		return fmt.Errorf("%w: the Lightning Table is not active yet", ErrConflict)
	}
	if c.Rate != nil {
		s.queries.rate = *c.Rate
	}
	s.queries.scenarios, s.queries.running = next, anyOn
	return nil
}

// StartSeed begins the one-off load of the catalogue. It fixes the catalogue's size. The new load
// is kept in the store before it takes effect, so a restart cannot forget a load that producers
// have already been told about.
func (s *Service) StartSeed() error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	switch {
	case s.table.phase != lightning.PhaseActive:
		s.mu.Unlock()
		return fmt.Errorf("%w: load the catalogue when the Lightning Table is active", ErrConflict)
	case s.seed.active && !s.seedFinishedLocked():
		s.mu.Unlock()
		return fmt.Errorf("%w: the catalogue is already loading", ErrConflict)
	case len(s.aliveLocked("producer", s.o.Now())) == 0:
		s.mu.Unlock()
		return fmt.Errorf("%w: no producer task is running", ErrConflict)
	}
	rec := s.recordLocked()
	rec.SizeLocked, rec.Active, rec.Epoch = true, true, s.seed.epoch+1
	rec.ShardsDone, rec.Loaded, rec.Errors, rec.Started = nil, 0, 0, s.o.Now()
	s.mu.Unlock()
	if err := s.save(rec); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cat.locked = true
	s.seed.epoch = rec.Epoch
	s.seed.active = true
	s.seed.shards = [catalog.Shards]shard{}
	s.seed.loaded, s.seed.errors = 0, 0
	s.seed.started = rec.Started
	return nil
}

func (s *Service) seedFinishedLocked() bool {
	for _, sh := range s.seed.shards {
		if !sh.done {
			return false
		}
	}
	return true
}
