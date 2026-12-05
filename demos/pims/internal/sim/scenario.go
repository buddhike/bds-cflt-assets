package sim

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"runtime/debug"
	"slices"
	"sync"
	"time"
)

// The "Normal day?" scenario plays one Tuesday of the clinic group on a clock of its own. The
// clock starts at 07:30 UTC when the day's appointments are in, runs at ScenarioSpeed, and at 08:00
// every practice's same-day reminder batch goes out and the patients answer it within minutes
// (shape.go). With the failure on, the demo practice's batch never goes: its mornings stay at the
// share that answered the reminder of two days before, which is what the page's check finds.
//
// The scenario is a simulation and follows the simulator's rules. It writes with the same Store, plans
// with the same model (one appointment per patient per day, no provider double booked), runs only when
// a person starts it, and every time it writes is the scenario's clock, never the wall clock.
const (
	// ScenarioStartClock is the time of day the scenario clock starts at, and ScenarioFailClock the
	// time the demo practice's reminder service fails. The toggle can change until then.
	ScenarioStartClock = 7*time.Hour + 30*time.Minute
	ScenarioFailClock  = 8 * time.Hour
	// ScenarioEndClock is when the day is over and the scenario ends by itself: closing time.
	ScenarioEndClock = closeHour * time.Hour
	// DefaultScenarioSpeed is how many scenario minutes pass in a minute of wall time. Tableflow adds
	// about three minutes of wall time to every row, so a clock that ran at the simulator's pace
	// (two minutes an event, several events a second) would be hours ahead of what the tables show.
	DefaultScenarioSpeed = 6.0
	MinScenarioSpeed     = 1.0
	MaxScenarioSpeed     = 30.0
)

// ErrScenarioTooLate is returned when the failure is changed after the scenario clock has reached 08:00.
var ErrScenarioTooLate = errors.New("the failure can only be changed before 08:00 on the scenario's clock")

// ScenarioStore is what the scenario writes through: the simulator's Store, and the same-day
// reminder, which updates a reminder the appointment already has.
type ScenarioStore interface {
	Store
	// ResendReminder records the time of the same-day reminder, on a SCHEDULED, PENDING appointment
	// that still starts at scheduledAt (the start the scenario knows).
	ResendReminder(ctx context.Context, id int64, scheduledAt, at time.Time) error
}

// ScenarioConfig says what to play.
type ScenarioConfig struct {
	// Day is the Tuesday, at midnight UTC.
	Day time.Time
	// Fail is whether the demo practice's same-day reminder service fails at 08:00.
	Fail bool
	// Speed is scenario minutes per wall minute, clamped to [MinScenarioSpeed, MaxScenarioSpeed];
	// DefaultScenarioSpeed when zero.
	Speed float64
	// Seed makes the day reproducible: the same seed, day and database give the same appointments.
	Seed uint64
	// Now is the wall clock that drives the scenario clock; time.Now when nil.
	Now func() time.Time
	// Tick is how often the run looks at the clock; 200 ms when zero.
	Tick time.Duration
	// OpTimeout bounds each write and LoadTimeout the read that begins a run; 5 s and 30 s when zero.
	OpTimeout, LoadTimeout time.Duration
	// OnEnd is called once, from the run's goroutine, when it ends: finished is true when the day
	// ran out, and err is why it stopped if it failed. A stop calls it with neither.
	OnEnd func(finished bool, err error)
	// OnPanic is called with a panic's value and stack when the run panics, before OnEnd: the run ends as
	// a failure (ErrScenarioPanicked) and the activity log says only that. The value can hold anything
	// the store handed it, so it is the caller's to put in a log that is not shown to everyone.
	OnPanic func(value any, stack []byte)
}

// ScenarioStats is where a scenario is, for the UI.
type ScenarioStats struct {
	Running bool `json:"running"`
	// Day is the Tuesday (2006-01-02) and Clock the scenario clock, which stops where the run ended.
	Day   string    `json:"day"`
	Clock time.Time `json:"clock"`
	// Speed is scenario minutes per wall minute.
	Speed float64 `json:"speed"`
	// Fail is the failure toggle, and Locked says it can no longer change (the clock is past 08:00).
	Fail   bool `json:"fail"`
	Locked bool `json:"locked"`
	// Appointments is how many the day holds, and DemoAppointments how many of them are the demo practice's.
	Appointments     int `json:"appointments"`
	DemoAppointments int `json:"demoAppointments"`
	// Reminders and Confirmations count what the clock has written so far, Suppressed what the failure
	// kept from the demo practice, and Conflicts and Errors what the database refused.
	Reminders     int `json:"reminders"`
	Confirmations int `json:"confirmations"`
	Suppressed    int `json:"suppressed"`
	Conflicts     int `json:"conflicts"`
	Errors        int `json:"errors"`
}

// A planned appointment and when each thing happens to it.
type planned struct {
	Appointment
	first    time.Time // the reminder of two days before, always sent
	early    time.Time // the answer to it, before the day; zero if none
	batchAt  time.Time // the same-day reminder, for an appointment in the batch not answered before
	answerAt time.Time // the answer to that, zero if never
}

type eventKind int

const (
	evRemind eventKind = iota
	evConfirm
)

type event struct {
	at   time.Time
	kind eventKind
	idx  int
}

// demoBlocks is how many appointments the demo practice has in each half hour from 08:00: the Tuesday
// mornings are full (as the history's are) and the afternoon is quieter. Others have fewer.
var demoBlocks = [...]int{7, 7, 14, 14, 9, 9, 9, 9, 4, 4, 6, 6, 6, 6, 6, 6, 5, 5}

// minPlanned is the fewest appointments the demo practice's two nine o'clock blocks can hold for
// the scenario to be worth playing: a busy database that took the slots leaves too little to measure.
const minPlanned = 8

// ErrScenarioNoRoom is returned when the day has too few free slots at the demo practice.
var ErrScenarioNoRoom = errors.New("the demo practice has too few free appointments that Tuesday to play the scenario")

// planScenario books the day. It is a pure function of the snapshot, the day and the seed, so a test
// can look at the plan without a database: it picks, for each practice and half hour, free slots and
// patients of the practice, and decides who answers the reminder of two days before, who waits for the
// batch, and who never answers. The demo practice's and the others' blocks are cut to the nearest
// whole number of the rates in shape.go, as the history's quota blocks are, so the day is as
// steady as the baseline it is measured against.
func planScenario(snap Snapshot, day time.Time, seed uint64) ([]planned, error) {
	rng := rand.New(rand.NewPCG(seed^0x5ce7a710, uint64(day.Unix())))
	m := newModel(day.Add(ScenarioStartClock))
	m.now = day.Add(ScenarioStartClock)
	key := dateKey(day)
	for _, a := range snap.Booked {
		if dateKey(a.ScheduledAt) == key {
			m.book(a)
		}
	}
	pool := map[int64][]int64{}
	for _, id := range snap.Patients {
		pr := cmp.Or(snap.PatientPractices[id], DefaultPracticeID)
		pool[pr] = append(pool[pr], id)
	}
	var out []planned
	for _, pr := range practices {
		ids := slices.Clone(pool[pr.ID])
		slices.Sort(ids)
		rng.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
		next := 0
		provs := providersAt[pr.ID]
		first, blocks := 0, 0
		var size func(b int) int
		if pr.ID == DefaultPracticeID {
			blocks, size = len(demoBlocks), func(b int) int { return demoBlocks[b] }
		} else {
			first, blocks = 2, 8 // 09:00 to 12:59
			size = func(int) int { return 4 + rng.IntN(3) }
		}
		for b := first; b < first+blocks; b++ {
			start := day.Add(time.Duration(openHour)*time.Hour + time.Duration(b)*30*time.Minute)
			type cand struct {
				prov provider
				at   time.Time
			}
			var cands []cand
			for _, pv := range provs {
				cands = append(cands, cand{pv, start}, cand{pv, start.Add(slot)})
			}
			rng.Shuffle(len(cands), func(i, j int) { cands[i], cands[j] = cands[j], cands[i] })
			var block []planned
			want := size(b)
			for _, c := range cands {
				if len(block) == want {
					break
				}
				// The next patient of the practice who is free that day.
				for ; next < len(ids) && !m.canBook(ids[next], c.prov.Name, c.at, slot); next++ {
				}
				if next >= len(ids) {
					break
				}
				a := Appointment{
					PatientID: ids[next], PracticeID: pr.ID, Provider: c.prov.Name, Department: c.prov.Department,
					ScheduledAt: c.at, Duration: slot, Reason: appointmentReasons[c.prov.Department][rng.IntN(len(appointmentReasons[c.prov.Department]))],
					Type: []string{TypeFollowUp, TypeFollowUp, TypeFollowUp, TypeAnnual, TypeTelehealth}[rng.IntN(5)], Confirmation: ConfirmationPending,
				}
				next++
				m.book(a)
				block = append(block, planned{Appointment: a})
			}
			answers(block, pr.ID, day, rng)
			out = append(out, block...)
		}
	}
	demo := 0
	for _, p := range out {
		if p.PracticeID == DefaultPracticeID && p.ScheduledAt.Hour() == 9 {
			demo++
		}
	}
	if demo < minPlanned {
		return nil, ErrScenarioNoRoom
	}
	return out, nil
}

// answers decides how one half hour of a practice answers its reminders. All were reminded two days
// before. Of n, the nearest whole number to the practice's rate will confirm: of them DemoPreDayRate of n
// for the demo practice, and PreDayShare of them for the others, before the day, and the rest after the
// batch; an appointment too early for the batch can only be answered before the day.
func answers(block []planned, practice int64, day time.Time, rng *rand.Rand) {
	n := len(block)
	if n == 0 {
		return
	}
	yes := min(int(math.Round(ConfirmedRate(practice)*float64(n))), n)
	hour := block[0].ScheduledAt.Hour()
	inBatch := InSameDayBatch(practice, block[0].ScheduledAt)
	early := yes
	if inBatch {
		if practice == DefaultPracticeID {
			early = min(int(math.Round(DemoPreDayRate*float64(n))), yes)
		} else {
			early = int(math.Round(PreDayShare(practice, hour) * float64(yes)))
		}
	}
	rng.Shuffle(n, func(i, j int) { block[i], block[j] = block[j], block[i] })
	batch := day.Add(SameDayBatch(practice))
	// Those who answer the batch (from early to yes) take evenly spread quantiles of the answer delay, and
	// the reminders' times are spread by a low-discrepancy sequence, so the block's answers come in at the
	// pace the baseline's median has, whatever the seed.
	after := yes - early
	offset := rng.Float64()
	for i := range block {
		p := &block[i]
		p.first = day.Add(-reminderLead + 9*time.Hour + time.Duration(rng.IntN(15))*time.Minute)
		switch {
		case i < early:
			var delay time.Duration
			if rng.Float64() < 0.6 {
				delay = time.Duration(5+rng.IntN(235)) * time.Minute
			} else {
				delay = 4*time.Hour + time.Duration(rng.IntN(30*60))*time.Minute
			}
			p.early = p.first.Add(delay)
		case inBatch:
			_, frac := math.Modf(float64(i)*goldenConjugate + offset)
			p.batchAt = batch.Add(time.Duration(frac * float64(BatchJitter)).Truncate(time.Second))
			if i < yes {
				q := (float64(i-early) + rng.Float64()) / float64(after)
				p.answerAt = p.batchAt.Add(AnswerDelay(q)).Truncate(time.Second)
			}
		}
	}
}

// goldenConjugate spreads a sequence's fractional parts evenly (the golden ratio's).
const goldenConjugate = 0.6180339887498949

// ScenarioRun is one playing of the day.
type ScenarioRun struct {
	cfg   ScenarioConfig
	store ScenarioStore
	log   *slog.Logger
	now   func() time.Time

	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	start    time.Time // wall time of 07:30
	fail     bool
	plan     []planned
	events   []event
	next     int
	stats    ScenarioStats
	ended    bool
	endClock time.Time
}

// ErrScenarioPanicked is what a run that panicked ends with. Its text is fixed on purpose.
var ErrScenarioPanicked = errors.New("the scenario hit an internal error")

// ErrScenarioStopped is returned by StartScenario when a stop cancelled it.
var ErrScenarioStopped = errors.New("the scenario was stopped while it started")

// StartScenario books the day, which writes the appointments with their reminders and the answers
// to them that came before the day, and then starts the clock at 07:30. The caller's ctx bounds the
// booking only: the run goes on until Stop, the end of the day or repeated database errors, and ends by
// itself then (OnEnd). A failure while booking leaves the rows written so far: a run on another Tuesday
// does not meet them in its own day, but they sit among the prior same-weekday days that make the check's
// baseline for every later scenario Tuesday, and the caller treats the failed Tuesday as played.
func StartScenario(ctx context.Context, store ScenarioStore, log *slog.Logger, cfg ScenarioConfig) (*ScenarioRun, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	cfg.Speed = min(max(cmp.Or(cfg.Speed, DefaultScenarioSpeed), MinScenarioSpeed), MaxScenarioSpeed)
	if cfg.Tick <= 0 {
		cfg.Tick = 200 * time.Millisecond
	}
	cfg.OpTimeout = cmp.Or(cfg.OpTimeout, 5*time.Second)
	cfg.LoadTimeout = cmp.Or(cfg.LoadTimeout, 30*time.Second)
	cfg.Day = time.Date(cfg.Day.Year(), cfg.Day.Month(), cfg.Day.Day(), 0, 0, 0, 0, time.UTC)
	if cfg.Day.Weekday() != time.Tuesday {
		return nil, fmt.Errorf("the scenario's day %s is a %s, not a Tuesday", dateKey(cfg.Day), cfg.Day.Weekday())
	}
	r := &ScenarioRun{cfg: cfg, store: store, log: log.With("component", "scenario"), now: cfg.Now, done: make(chan struct{}), fail: cfg.Fail}

	lctx, cancel := context.WithTimeout(ctx, cfg.LoadTimeout)
	snap, err := store.Load(lctx, cfg.Day)
	cancel()
	if err != nil {
		return nil, r.startFailed(ctx, fmt.Errorf("load the clinic: %w", err))
	}
	plan, err := planScenario(snap, cfg.Day, cfg.Seed)
	if err != nil {
		return nil, err
	}
	r.plan = plan
	if err := r.book(ctx); err != nil {
		return nil, r.startFailed(ctx, err)
	}
	for i, p := range r.plan {
		if !p.batchAt.IsZero() {
			r.events = append(r.events, event{p.batchAt, evRemind, i})
		}
		if !p.answerAt.IsZero() {
			r.events = append(r.events, event{p.answerAt, evConfirm, i})
		}
	}
	slices.SortStableFunc(r.events, func(a, b event) int { return a.at.Compare(b.at) })

	runCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	r.cancel = stop
	r.mu.Lock()
	r.start = r.now()
	r.stats = ScenarioStats{Running: true, Day: dateKey(cfg.Day), Speed: cfg.Speed, Appointments: len(r.plan), Fail: r.fail}
	for _, p := range r.plan {
		if p.PracticeID == DefaultPracticeID {
			r.stats.DemoAppointments++
		}
	}
	r.mu.Unlock()
	r.log.Info("Scenario started", "day", dateKey(cfg.Day), "appointments", len(r.plan), "fail", cfg.Fail, "speed", cfg.Speed)
	go r.run(runCtx)
	return r, nil
}

// startFailed says why the start failed. Only a cancelled context is a stop: one that ran out of time (the
// caller's limit on the booking) is a failure of the database like any other, and keeps its cause for the log.
func (r *ScenarioRun) startFailed(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ErrScenarioStopped
	}
	return err
}

// book writes the day's appointments, each with its reminder of two days before and, for those who
// answered it, the answer. An appointment the database refuses as a clash is left out of the day.
func (r *ScenarioRun) book(ctx context.Context) error {
	for _, pr := range practices {
		if err := r.op(ctx, func(c context.Context) error { _, err := r.store.EnsurePractice(c, pr); return err }); err != nil {
			return fmt.Errorf("add practice %d: %w", pr.ID, err)
		}
	}
	kept := r.plan[:0]
	for _, p := range r.plan {
		var id int64
		err := r.op(ctx, func(c context.Context) (err error) { id, err = r.store.InsertAppointment(c, p.Appointment); return })
		if errors.Is(err, ErrConflict) {
			continue
		}
		if err != nil {
			return fmt.Errorf("book appointment: %w", err)
		}
		p.ID = id
		if err := r.op(ctx, func(c context.Context) error { return r.store.SendReminder(c, id, p.ScheduledAt, p.first) }); err != nil && !errors.Is(err, ErrConflict) {
			return fmt.Errorf("send reminder: %w", err)
		}
		if !p.early.IsZero() {
			if err := r.op(ctx, func(c context.Context) error { return r.store.ConfirmAppointment(c, id, p.ScheduledAt, p.early) }); err != nil && !errors.Is(err, ErrConflict) {
				return fmt.Errorf("confirm appointment: %w", err)
			}
		}
		kept = append(kept, p)
	}
	r.plan = kept
	return nil
}

func (r *ScenarioRun) op(ctx context.Context, fn func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c, cancel := context.WithTimeout(ctx, r.cfg.OpTimeout)
	defer cancel()
	return fn(c)
}

// ClockAt is the scenario clock at a wall time.
func (r *ScenarioRun) ClockAt(wall time.Time) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.clockAtLocked(wall)
}

func (r *ScenarioRun) clockAtLocked(wall time.Time) time.Time {
	d := time.Duration(float64(wall.Sub(r.start)) * r.cfg.Speed)
	return r.cfg.Day.Add(ScenarioStartClock + d)
}

// Start is the wall time the scenario clock was at 07:30.
func (r *ScenarioRun) Start() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.start
}

// Day is the Tuesday, at midnight UTC.
func (r *ScenarioRun) Day() time.Time { return r.cfg.Day }

// Speed is scenario minutes per wall minute.
func (r *ScenarioRun) Speed() float64 { return r.cfg.Speed }

// SetFail turns the demo practice's failure at 08:00 on or off, until the clock reaches 08:00.
func (r *ScenarioRun) SetFail(fail bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ended || !r.clockAtLocked(r.now()).Before(r.cfg.Day.Add(ScenarioFailClock)) {
		return ErrScenarioTooLate
	}
	r.fail = fail
	return nil
}

// Stats returns where the run is.
func (r *ScenarioRun) Stats() ScenarioStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.stats
	st.Fail = r.fail
	if r.ended {
		st.Clock = r.endClock
	} else {
		st.Clock = r.clockAtLocked(r.now())
	}
	st.Locked = r.ended || !st.Clock.Before(r.cfg.Day.Add(ScenarioFailClock))
	return st
}

// Stop ends the run and waits for the write in flight, which its context has cancelled.
func (r *ScenarioRun) Stop() {
	r.cancel()
	<-r.done
}

// Done is closed when the run has ended.
func (r *ScenarioRun) Done() <-chan struct{} { return r.done }

func (r *ScenarioRun) run(ctx context.Context) {
	finished, runErr := false, error(nil)
	// First, so it runs last whatever a callback does: Stop waits for it.
	defer close(r.done)
	defer func() {
		r.mu.Lock()
		r.ended = true
		r.endClock = r.clockAtLocked(r.now())
		if end := r.cfg.Day.Add(ScenarioEndClock); r.endClock.After(end) {
			r.endClock = end
		}
		r.stats.Running = false
		r.mu.Unlock()
		r.log.Info("Scenario ended", "finished", finished)
		if r.cfg.OnEnd != nil {
			r.callback("OnEnd", func() { r.cfg.OnEnd(finished, runErr) })
		}
	}()
	// A panic (a bug, or a store that misbehaves) must not take the process down nor leave the claim at
	// running: it ends the run as a failure, which the deferred function above then reports. It is
	// declared after that one so it runs first.
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		finished, runErr = false, ErrScenarioPanicked
		r.log.Error("The scenario failed", "reason", "internal error")
		if r.cfg.OnPanic != nil {
			stack := debug.Stack()
			r.callback("OnPanic", func() { r.cfg.OnPanic(v, stack) })
		}
	}()
	tick := time.NewTicker(r.cfg.Tick)
	defer tick.Stop()
	consecutive := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		clock := r.ClockAt(r.now())
		for {
			ev, ok := r.due(clock)
			if !ok {
				break
			}
			err := r.fire(ctx, ev)
			if ctx.Err() != nil {
				return
			}
			switch {
			case err == nil:
				consecutive = 0
			case errors.Is(err, ErrConflict):
				r.count(func(s *ScenarioStats) { s.Conflicts++ })
			default:
				r.count(func(s *ScenarioStats) { s.Errors++ })
				consecutive++
				r.log.Warn("A scenario write failed", "consecutive", consecutive)
				if consecutive >= maxConsecutiveErrors {
					runErr = err
					return
				}
			}
		}
		if !clock.Before(r.cfg.Day.Add(ScenarioEndClock)) {
			finished = true
			return
		}
	}
}

func (r *ScenarioRun) count(fn func(*ScenarioStats)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn(&r.stats)
}

// callback runs one of the caller's hooks so that a panic in it cannot stop the run from finishing (Stop
// waits for that). The value is not logged: it can hold anything the caller handed it.
func (r *ScenarioRun) callback(name string, fn func()) {
	defer func() {
		if recover() != nil {
			r.log.Error("A scenario callback failed", "callback", name, "reason", "internal error")
		}
	}()
	fn()
}

// due pops the next event whose time the clock has reached. An event of the demo practice's
// batch is dropped, and counted, while the failure is on. The toggle is locked from 08:00, which
// no batch event comes before, so it cannot change between the clock reaching the event and this
// reading it.
func (r *ScenarioRun) due(clock time.Time) (event, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for r.next < len(r.events) && !r.events[r.next].at.After(clock) {
		ev := r.events[r.next]
		r.next++
		if r.fail && r.plan[ev.idx].PracticeID == DefaultPracticeID {
			r.stats.Suppressed++
			continue
		}
		return ev, true
	}
	return event{}, false
}

func (r *ScenarioRun) fire(ctx context.Context, ev event) error {
	p := r.plan[ev.idx]
	switch ev.kind {
	case evRemind:
		err := r.op(ctx, func(c context.Context) error { return r.store.ResendReminder(c, p.ID, p.ScheduledAt, ev.at) })
		if err == nil {
			r.count(func(s *ScenarioStats) { s.Reminders++ })
		}
		return err
	default:
		err := r.op(ctx, func(c context.Context) error { return r.store.ConfirmAppointment(c, p.ID, p.ScheduledAt, ev.at) })
		if err == nil {
			r.count(func(s *ScenarioStats) { s.Confirmations++ })
		}
		return err
	}
}
