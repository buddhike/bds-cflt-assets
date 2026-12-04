package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"apidiag/internal/health"
	"apidiag/internal/reports"
	"apidiag/internal/simstate"
	"apidiag/internal/simulator"
)

const (
	// Backlogs are what a tab opened later reads to catch up. The Flink job emits a row
	// per API (and HTTP status) for every 10-second window, so the last few hundred hold
	// each API's latest state; without them a new tab would show every API as healthy
	// until the next window arrives.
	maxHealthBacklog = 500
	maxReportBacklog = 200

	// Limits on what the UI may ask the simulator to do. The page is open to anyone
	// holding the access token, and the events go to a Kafka cluster that is billed.
	maxRate = 100.0
	// minRate is the simulator's own floor: below it the ticker's interval overflows.
	minRate      = 0.01
	maxLatencyMs = 10_000

	// errorEvery is how often a stream of failures is reported, to the log and to the UI.
	errorEvery = 5 * time.Second
)

// Deps are the parts of the service that need Kafka. NewDeps makes the real ones;
// tests supply fakes.
type Deps struct {
	// NewSink makes the destination of the simulator's events, and a function that closes it.
	NewSink func() (simulator.Sink, func(), error)
	// RunHealth reads the unhealthy-events topic from its tail until ctx ends. It returns
	// an error only if it could not start or broke; the service starts it again.
	RunHealth func(ctx context.Context, onEvent func(health.HealthEvent), onErr func(error)) error
	// RunReports is RunHealth for the AI report topic.
	RunReports func(ctx context.Context, onReport func(reports.Report), onErr func(error)) error
	// State records whether a simulation is running, where every start can see it.
	State simstate.Store
}

// Service is the demo behind the web UI: the simulator, the two Kafka readers that feed
// the monitor and the report list, and the browsers watching them.
type Service struct {
	cfg  Config
	log  *slog.Logger
	deps Deps
	hub  *hub

	// RetryEvery is how long to wait before starting a reader that stopped.
	RetryEvery time.Duration

	engine    *simulator.Engine
	closeSink func()

	// linkWarned holds the reasons a link was left out of the Resources page that have been logged.
	linkWarned sync.Map

	// now is the clock of the access gate. Tests replace it.
	now      func() time.Time
	verifier *linkVerifier // nil while links are the legacy kind

	// simMu serialises the simulation's life cycle: a start, a stop and the reset at start-up.
	// They call DynamoDB, which s.mu must not be held across, because the readers take s.mu
	// for every event. owned and stateReady belong to it.
	simMu sync.Mutex
	state simstate.Store
	// owned is whether the table may record a simulation this task claimed. It is true while this
	// task runs one, and stays true if the engine stopped but the release failed, or a claim ended
	// in an error and could not be given back, so a later stop retries the release. A later start
	// claims again whatever it says: see claim.
	owned bool
	// stateReady is whether the stale state of a previous task has been reset.
	stateReady bool

	mu      sync.Mutex
	current []simulator.APIConfig
	health  []health.HealthEvent
	reports []reports.Report

	started   bool
	closed    bool
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	lastError map[string]*atomic.Int64
}

// New builds the service. Nothing runs until Start.
func New(cfg Config, log *slog.Logger, deps Deps) (*Service, error) {
	if deps.State == nil {
		return nil, errors.New("no store for the simulation's state")
	}
	s := &Service{
		cfg:        cfg,
		log:        log,
		deps:       deps,
		hub:        newHub(),
		RetryEvery: 10 * time.Second,
		now:        time.Now,
		state:      deps.State,
		current:    simulator.DefaultAPIs(),
		lastError:  map[string]*atomic.Int64{"simulator": {}, "health": {}, "reports": {}},
	}
	if cfg.Signed() {
		key, err := ParseAccessPublicKey(cfg.AccessPublicKey)
		if err != nil {
			return nil, fmt.Errorf("the access public key: %w", err)
		}
		// LoadConfig checks this too, but a Config can be built another way, and a verifier with no
		// audience would accept a link signed for none.
		if !validAudience(cfg.LaunchpadAud) {
			return nil, errors.New("the audience of signed links must be <demo id>/<instance id>")
		}
		s.verifier = &linkVerifier{key: key, aud: cfg.LaunchpadAud, now: func() time.Time { return s.now() }}
	}
	sink, closeSink, err := deps.NewSink()
	if err != nil {
		return nil, fmt.Errorf("creating the Kafka producer: %w", err)
	}
	s.closeSink = closeSink
	s.engine = simulator.NewEngine(sink,
		func(api string, err error) {
			if s.throttled("simulator") {
				return
			}
			s.log.Warn("Could not produce a gateway log", "api", api, "error", err)
			s.hub.publish("simulator:error", map[string]string{"api": api, "error": err.Error()})
		},
		func(api string, st simulator.APIStats) { s.hub.publish("api:stats:"+api, st) },
	)
	return s, nil
}

// throttled reports whether kind has already reported a failure in the last errorEvery,
// and if not, records that it is about to.
func (s *Service) throttled(kind string) bool {
	now := time.Now().UnixNano()
	last := s.lastError[kind]
	prev := last.Load()
	if prev != 0 && now-prev < int64(errorEvery) {
		return true
	}
	return !last.CompareAndSwap(prev, now)
}

// Start begins reading the monitor and report topics. It starts no simulation: nothing runs
// until a person asks. It records the simulation as stopped first, which waits for DynamoDB
// for at most the store's timeout.
func (s *Service) Start(ctx context.Context) {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	ctx, s.cancel = context.WithCancel(ctx)
	s.mu.Unlock()

	s.supervise(ctx, "health", func(ctx context.Context) error {
		return s.deps.RunHealth(ctx, s.addHealth, func(err error) { s.readerError("health", err) })
	})
	s.supervise(ctx, "reports", func(ctx context.Context) error {
		return s.deps.RunReports(ctx, s.addReport, func(err error) { s.readerError("reports", err) })
	})

	// Nothing runs in a task that has just started, so a simulation the table records as
	// running is a leftover of a task that ended without saying so. A billed cluster must not
	// stay "taken" by it, nor have the load resume that nobody asked for.
	s.simMu.Lock()
	if err := s.ensureStateReset(); err != nil {
		s.log.Error("Could not reset the simulation's state. The next start tries again", "error", err)
	}
	s.simMu.Unlock()
}

// supervise runs a reader until ctx ends, starting it again if it stops.
func (s *Service) supervise(ctx context.Context, kind string, run func(context.Context) error) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for ctx.Err() == nil {
			err := run(ctx)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				err = errors.New("it stopped")
			}
			s.readerError(kind, fmt.Errorf("the %s reader stopped: %w", kind, err))
			select {
			case <-ctx.Done():
				return
			case <-time.After(s.RetryEvery):
			}
		}
	}()
}

func (s *Service) readerError(kind string, err error) {
	if s.throttled(kind) {
		return
	}
	s.log.Warn("Kafka reader failed", "reader", kind, "error", err)
	s.hub.publish(map[string]string{"health": "health:error", "reports": "report:error"}[kind], err.Error())
}

func (s *Service) addHealth(ev health.HealthEvent) {
	s.mu.Lock()
	s.health = append(s.health, ev)
	if n := len(s.health); n > maxHealthBacklog {
		s.health = append([]health.HealthEvent(nil), s.health[n-maxHealthBacklog:]...)
	}
	s.mu.Unlock()
	s.hub.publish("health:event", ev)
}

func (s *Service) addReport(r reports.Report) {
	s.mu.Lock()
	s.reports = append(s.reports, r)
	if n := len(s.reports); n > maxReportBacklog {
		s.reports = append([]reports.Report(nil), s.reports[n-maxReportBacklog:]...)
	}
	s.mu.Unlock()
	s.hub.publish("report:event", r)
}

// Close stops everything and waits up to grace for the readers to finish.
func (s *Service) Close(grace time.Duration) {
	s.mu.Lock()
	// From here no request may start the simulation against the producer closed below.
	s.closed = true
	cancel := s.cancel
	s.engine.Stop()
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.hub.close()
	// Say the simulation is over, so the next task does not have to guess. Best effort: a
	// task that ends without this is reset by its successor.
	s.simMu.Lock()
	if s.owned {
		if err := s.state.Release(context.Background()); err != nil {
			s.log.Warn("Could not record the simulation as stopped", "error", err)
		} else {
			s.owned = false
		}
	}
	s.simMu.Unlock()
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(grace):
		s.log.Warn("The Kafka readers did not stop in time")
	}
	s.closeSink()
}

// State is what the page needs to draw itself.
type State struct {
	ClusterName   string `json:"clusterName"`
	Provider      string `json:"provider"`
	Region        string `json:"region"`
	EnvironmentID string `json:"environmentId"`
	ClusterID     string `json:"clusterId"`
	TopicName     string `json:"topicName"`
	// AIReports is whether an AI agent was deployed to write the reports.
	AIReports bool `json:"aiReports"`
	Running   bool `json:"running"`
}

// State reports what the page shows in its header and which tabs have something to say.
func (s *Service) State() State {
	return State{
		ClusterName:   s.cfg.DemoName,
		Provider:      "AWS",
		Region:        s.cfg.AWSRegion,
		EnvironmentID: s.cfg.EnvironmentID,
		ClusterID:     s.cfg.KafkaClusterID,
		TopicName:     s.cfg.Topic,
		AIReports:     s.cfg.AIReports,
		Running:       s.engine.IsRunning(),
	}
}

// APIs is the simulated APIs as they are now, next to their defaults, which Reset returns to.
type APIs struct {
	Current  []simulator.APIConfig `json:"current"`
	Defaults []simulator.APIConfig `json:"defaults"`
}

// APIs returns copies, so a caller cannot change the service's settings.
func (s *Service) APIs() APIs {
	s.mu.Lock()
	defer s.mu.Unlock()
	return APIs{Current: cloneAll(s.current), Defaults: simulator.DefaultAPIs()}
}

func cloneAll(in []simulator.APIConfig) []simulator.APIConfig {
	out := make([]simulator.APIConfig, len(in))
	for i, c := range in {
		c.DependsOn = append([]string{}, c.DependsOn...)
		out[i] = c
	}
	return out
}

// ErrInvalid marks a request the simulator was not asked to do, because of what it said.
var ErrInvalid = errors.New("invalid request")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// apply validates edits and merges them into the current settings. Only the adjustable
// fields come from the caller: an API's name and path are the service's.
func apply(current []simulator.APIConfig, edits []simulator.APIConfig) ([]simulator.APIConfig, error) {
	next := cloneAll(current)
	index := map[string]int{}
	for i, c := range next {
		index[c.Name] = i
	}
	for _, e := range edits {
		i, ok := index[e.Name]
		if !ok {
			return nil, invalid("%q is not one of the simulated APIs", e.Name)
		}
		if e.Rate != 0 && (e.Rate < minRate || e.Rate > maxRate) {
			return nil, invalid("%s: the rate must be 0, or between %g and %g events a second", e.Name, minRate, maxRate)
		}
		for _, pct := range []float64{e.Pct500, e.Pct403, e.Pct404} {
			if pct < 0 || pct > 100 {
				return nil, invalid("%s: a percentage must be between 0 and 100", e.Name)
			}
		}
		if e.LatencyMs < 1 || e.LatencyMs > maxLatencyMs {
			return nil, invalid("%s: the latency must be between 1 and %d ms", e.Name, maxLatencyMs)
		}
		seen := map[string]bool{}
		deps := []string{}
		for _, d := range e.DependsOn {
			if _, ok := index[d]; !ok {
				return nil, invalid("%s: %q is not one of the simulated APIs", e.Name, d)
			}
			if d == e.Name {
				return nil, invalid("%s cannot depend on itself", e.Name)
			}
			if !seen[d] {
				seen[d] = true
				deps = append(deps, d)
			}
		}
		c := &next[i]
		c.Rate, c.Pct500, c.Pct403, c.Pct404 = e.Rate, e.Pct500, e.Pct403, e.Pct404
		c.LatencyMs, c.GatewayError, c.DependsOn = e.LatencyMs, e.GatewayError, deps
	}
	return next, nil
}

// ErrClosed is what a change asked of a service that is shutting down gets.
var ErrClosed = errors.New("the demo is shutting down")

// ErrState marks a start or stop that could not be recorded: DynamoDB did not answer. A start
// then fails, because without the table the service cannot tell whether a simulation is
// already running.
var ErrState = errors.New("The demo's state table could not be reached")

// StartResult says what a start did. A start that lost to a simulation that is running
// already is not an error: Started is false, Running is true, and nothing was changed.
type StartResult struct {
	Started bool `json:"started"`
	Running bool `json:"running"`
}

// The start and the stop hold simMu from the first look at the table to the last, so a start
// cannot meet a stop half done. They do not hold s.mu across DynamoDB: the readers take it for
// every event. Where they call the engine they hold s.mu, so the settings the page shows and
// the ones the engine runs cannot disagree. The engine's lock is a leaf: its callbacks publish
// events and never take s.mu.

// ensureStateReset records the simulation as stopped, once, before anything claims it. The
// caller holds simMu.
func (s *Service) ensureStateReset() error {
	if s.stateReady {
		return nil
	}
	was, err := s.state.Reset(context.Background())
	if err != nil {
		return err
	}
	if was {
		s.log.Warn("The state table recorded a simulation as running that this task did not start: recorded it as stopped")
	}
	s.stateReady = true
	return nil
}

// StartSimulation starts producing, if no simulation runs. It claims the right to start in
// the state table first, and applies edits, if any, only when it wins. A start that loses,
// because a simulation is running, changes nothing: the person who started it keeps their
// settings, and edits to a running simulation go through UpdateAPI.
func (s *Service) StartSimulation(edits []simulator.APIConfig) (StartResult, error) {
	s.simMu.Lock()
	defer s.simMu.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return StartResult{}, ErrClosed
	}
	if s.engine.IsRunning() {
		s.mu.Unlock()
		// The table would say the same: only this task writes to it while it runs.
		return StartResult{Running: true}, nil
	}
	// Refuse a bad edit before the table is touched, so a mistake does not claim anything.
	_, err := apply(s.current, edits)
	s.mu.Unlock()
	if err != nil {
		return StartResult{}, err
	}

	if err := s.ensureStateReset(); err != nil {
		return StartResult{}, s.stateFailure("reset", err)
	}
	claimed, err := s.claim()
	if err != nil {
		return StartResult{}, err
	}
	if !claimed {
		// Someone else holds it, and made it theirs after this task's release. Say so, and change
		// nothing.
		return StartResult{Running: true}, nil
	}

	s.mu.Lock()
	// Edits that arrived while the table was asked are in s.current, so merge into that.
	next, err := apply(s.current, edits)
	if !s.closed && err == nil {
		s.current = next
		s.engine.Start(cloneAll(next))
		s.hub.publish("simulator:state", map[string]bool{"running": true})
		s.mu.Unlock()
		return StartResult{Started: true, Running: true}, nil
	}
	closed := s.closed
	s.mu.Unlock()
	// Release at once: the claim must not outlive a start that did not happen.
	s.releaseAfterFailedStart()
	if closed {
		return StartResult{}, ErrClosed
	}
	return StartResult{}, err
}

// claim takes the claim. The caller holds simMu and this task's engine is not running, so this task
// is the only one that can hold the claim, and a claim the table says is held is a leftover of its
// own: a write that landed whose answer was lost (a reset connection, the deadline, an SDK retry that
// met its own first write), or a release that failed. So a lost claim is released and made once more,
// with a warning, and not answered as a loss: that would make every later start a loser, and every
// stop a noop, until the task restarted. If the second claim is lost too, someone else did make it,
// and it is a loss.
//
// Any error from the table means the write may have landed. The claim is then given back at once,
// and if that fails too, owned stays true as a maybe, so that a stop releases it.
func (s *Service) claim() (claimed bool, err error) {
	ctx := context.Background()
	for attempt := 0; attempt < 2; attempt++ {
		ok, err := s.state.Claim(ctx)
		if err != nil {
			s.giveBackMaybeClaim()
			return false, s.stateFailure("claim", err)
		}
		if ok {
			s.owned = true
			return true, nil
		}
		if attempt == 0 {
			s.log.Warn("The state table says a simulation is running, and this task runs none: treating the claim as a leftover of its own, releasing it and claiming again")
			if err := s.state.Release(ctx); err != nil {
				s.owned = true // the table may still say running, so a stop retries the release
				return false, s.stateFailure("release", err)
			}
			s.owned = false
		}
	}
	return false, nil
}

// giveBackMaybeClaim releases a claim that may or may not have been written. The caller holds simMu.
func (s *Service) giveBackMaybeClaim() {
	if err := s.state.Release(context.Background()); err != nil {
		s.owned = true
		s.log.Error("Could not give back a claim that may have been written. A stop retries it", "error", err)
		return
	}
	s.owned = false
}

// releaseAfterFailedStart gives the claim back. The caller holds simMu.
func (s *Service) releaseAfterFailedStart() {
	if err := s.state.Release(context.Background()); err != nil {
		// Stays owned: a later stop retries, and a later start reclaims it (see claim).
		s.log.Error("Could not give back the claim of a start that failed", "error", err)
		return
	}
	s.owned = false
}

// stateFailure logs what went wrong and returns what the person is told: not the AWS error,
// which names the account's resources.
func (s *Service) stateFailure(what string, err error) error {
	s.log.Error("The simulation's state could not be recorded", "step", what, "error", err)
	return fmt.Errorf("%w, so the demo cannot tell whether a simulation is already running. Try again in a moment", ErrState)
}

// UpdateAPI changes one API. The change is kept whether or not the simulation is
// running, and takes effect at once if it is.
func (s *Service) UpdateAPI(edit simulator.APIConfig) (running bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, ErrClosed
	}
	next, err := apply(s.current, []simulator.APIConfig{edit})
	if err != nil {
		return false, err
	}
	s.current = next
	for _, c := range next {
		if c.Name == edit.Name {
			return s.engine.UpdateConfig(cloneAll([]simulator.APIConfig{c})[0]), nil
		}
	}
	return false, nil
}

// StopSimulation stops producing and records the simulation as stopped. It is safe to call
// when nothing is running, and then does nothing. It reports whether it changed anything: the
// engine was running, or a release that failed earlier is now done.
//
// The engine stops first, whatever the table says: the cluster is billed. If the table cannot
// be written, the simulation is stopped but the table is not, so the error says to try again,
// and the next stop retries the write.
func (s *Service) StopSimulation() (changed bool, err error) {
	s.simMu.Lock()
	defer s.simMu.Unlock()

	s.mu.Lock()
	changed = s.engine.IsRunning()
	s.stopLocked()
	s.mu.Unlock()

	if s.owned {
		if err := s.state.Release(context.Background()); err != nil {
			s.log.Error("The simulation stopped but its state could not be recorded", "error", err)
			return changed, fmt.Errorf("%w: the simulation has stopped, but the table that records it could not be updated. Stop it again in a moment", ErrState)
		}
		s.owned = false
		changed = true
	}
	return changed, nil
}

func (s *Service) stopLocked() {
	if s.engine.IsRunning() {
		s.engine.Stop()
		s.hub.publish("simulator:state", map[string]bool{"running": false})
	}
}

// HealthBacklog is the monitor's recent events, oldest first.
func (s *Service) HealthBacklog() []health.HealthEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]health.HealthEvent{}, s.health...)
}

// ReportBacklog is the AI reports so far, oldest first.
func (s *Service) ReportBacklog() []reports.Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]reports.Report{}, s.reports...)
}
