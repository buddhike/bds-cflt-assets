package sim

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// scnStore is a fake the scenario can write through: patients for every practice and the same-day
// reminder.
type scnStore struct {
	*fakeStore
	snap Snapshot
}

func (s *scnStore) Load(context.Context, time.Time) (Snapshot, error) { return s.snap, nil }

func (s *scnStore) ResendReminder(_ context.Context, id int64, scheduledAt, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.call(); err != nil {
		return err
	}
	a, err := s.scheduled(id)
	if err != nil {
		return err
	}
	if a.Confirmation != ConfirmationPending || !a.ScheduledAt.Equal(scheduledAt) {
		s.conflicts++
		return ErrConflict
	}
	a.ReminderSentAt = at
	return nil
}

func newScnStore(perPractice int) *scnStore {
	s := &scnStore{fakeStore: newFakeStore(), snap: Snapshot{PatientPractices: map[int64]int64{}}}
	for _, pr := range practices {
		_, _ = s.EnsurePractice(context.Background(), pr)
		for range perPractice {
			id := s.id()
			s.snap.Patients = append(s.snap.Patients, id)
			s.snap.PatientPractices[id] = pr.ID
		}
	}
	return s
}

// A Tuesday in the future of the test's wall clock, whatever it is.
var scnDay = time.Date(2031, 3, 4, 0, 0, 0, 0, time.UTC)

func TestPlanIsDeterministicAndKeepsTheRules(t *testing.T) {
	store := newScnStore(400)
	a, err := planScenario(store.snap, scnDay, 7)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := planScenario(store.snap, scnDay, 7)
	if len(a) != len(b) {
		t.Fatalf("two plans of one seed: %d and %d appointments", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("appointment %d differs between two plans of one seed", i)
		}
	}
	if other, _ := planScenario(store.snap, scnDay, 8); len(other) == len(a) && other[0] == a[0] && other[len(other)-1] == a[len(a)-1] {
		t.Error("another seed gave the same day")
	}
	patientDay, slots := map[int64]bool{}, map[string]bool{}
	type blk struct {
		practice int64
		start    time.Time
	}
	n, early, yes := map[blk]int{}, map[blk]int{}, map[blk]int{}
	for _, p := range a {
		if p.ScheduledAt.Before(scnDay.Add(8*time.Hour)) || !p.ScheduledAt.Before(scnDay.Add(17*time.Hour)) || p.ScheduledAt.Weekday() != time.Tuesday {
			t.Fatalf("appointment at %s is outside the Tuesday's clinic hours", p.ScheduledAt)
		}
		if patientDay[p.PatientID] {
			t.Fatalf("patient %d has two appointments that day", p.PatientID)
		}
		patientDay[p.PatientID] = true
		k := p.Provider + p.ScheduledAt.String()
		if slots[k] {
			t.Fatalf("%s is double booked at %s", p.Provider, p.ScheduledAt)
		}
		slots[k] = true
		if pr, _ := practiceByID(p.PracticeID); pr.ID == 0 || providerPractice(p.Provider) != p.PracticeID || store.snap.PatientPractices[p.PatientID] != p.PracticeID {
			t.Fatalf("appointment %+v: the patient, provider and practice do not agree", p)
		}
		if p.Type == TypeUrgent {
			t.Fatal("an urgent appointment is not reminded, so it is not in the day")
		}
		if want := scnDay.Add(-48*time.Hour + 9*time.Hour); p.first.Before(want) || !p.first.Before(want.Add(15*time.Minute)) {
			t.Fatalf("first reminder at %s", p.first)
		}
		bk := blk{p.PracticeID, p.ScheduledAt.Truncate(30 * time.Minute)}
		n[bk]++
		if !p.early.IsZero() {
			early[bk]++
			yes[bk]++
			if !p.early.After(p.first) || !p.early.Before(scnDay) {
				t.Fatalf("an answer before the day at %s (reminded %s)", p.early, p.first)
			}
			if !p.batchAt.IsZero() || !p.answerAt.IsZero() {
				t.Fatal("an appointment answered before the day is reminded again")
			}
		}
		if !p.batchAt.IsZero() {
			batch := scnDay.Add(SameDayBatch(p.PracticeID))
			if !InSameDayBatch(p.PracticeID, p.ScheduledAt) || p.batchAt.Before(batch) || !p.batchAt.Before(batch.Add(2*time.Minute)) {
				t.Fatalf("same-day reminder at %s for %s at practice %d", p.batchAt, p.ScheduledAt, p.PracticeID)
			}
		}
		if !p.answerAt.IsZero() {
			yes[bk]++
			if d := p.answerAt.Sub(p.batchAt); d < time.Minute || d > 45*time.Minute || !p.answerAt.Before(p.ScheduledAt) {
				t.Fatalf("batch answer %s after a reminder at %s for %s", d, p.batchAt, p.ScheduledAt)
			}
		}
	}
	// The demo practice's nine o'clock blocks: 14 each, 4 answered before the day (31%), 11 in all (79%).
	for _, h := range []time.Duration{9 * time.Hour, 9*time.Hour + 30*time.Minute} {
		k := blk{DefaultPracticeID, scnDay.Add(h)}
		if n[k] != 14 || early[k] != 4 || yes[k] != 11 {
			t.Errorf("demo block %s: %d appointments, %d answered before the day, %d confirmed; want 14, 4, 11", scnDay.Add(h).Format("15:04"), n[k], early[k], yes[k])
		}
	}
	// 08:00 and 08:30 are too early for the batch: those who confirm did so before the day.
	for _, h := range []time.Duration{8 * time.Hour, 8*time.Hour + 30*time.Minute} {
		k := blk{DefaultPracticeID, scnDay.Add(h)}
		if n[k] == 0 || early[k] != yes[k] || yes[k] == 0 {
			t.Errorf("demo block %s: %d appointments, %d early, %d confirmed", scnDay.Add(h).Format("15:04"), n[k], early[k], yes[k])
		}
	}
	others := 0
	for k := range n {
		if k.practice != DefaultPracticeID {
			others++
		}
	}
	if others < 7*8 {
		t.Errorf("%d blocks at the other practices, want a background of 8 for each of seven", others)
	}
}

func providerPractice(name string) int64 {
	p, ok := LookupProvider(name)
	if !ok {
		return 0
	}
	return p.PracticeID
}

func TestPlanNeedsRoomAtTheDemoPractice(t *testing.T) {
	store := newScnStore(400)
	// Every demo patient already has an appointment that day.
	for _, id := range store.snap.Patients {
		if store.snap.PatientPractices[id] == DefaultPracticeID {
			store.snap.Booked = append(store.snap.Booked, Appointment{PatientID: id, Provider: "Dr Nobody", ScheduledAt: scnDay.Add(15 * time.Hour)})
		}
	}
	if _, err := planScenario(store.snap, scnDay, 7); !errors.Is(err, ErrScenarioNoRoom) {
		t.Fatalf("a day with no free patients: %v, want ErrScenarioNoRoom", err)
	}
}

// wallClock is the scenario's wall clock, moved by the test.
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

// playTo moves the wall clock until the scenario clock reads at, and waits until the run has written
// everything due by then.
func playTo(t *testing.T, r *ScenarioRun, w *wallClock, at time.Duration) {
	t.Helper()
	want := r.Day().Add(at)
	for r.ClockAt(w.now()).Before(want) {
		w.add(10 * time.Second)
	}
	// The run looks every millisecond; it is caught up once nothing is due.
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		caught := r.next >= len(r.events) || r.events[r.next].at.After(want)
		r.mu.Unlock()
		if caught {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the run did not catch up to %s", want)
		}
		time.Sleep(time.Millisecond)
	}
}

func startScn(t *testing.T, store *scnStore, cfg ScenarioConfig) (*ScenarioRun, *wallClock) {
	t.Helper()
	w := &wallClock{t: time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)} // the wall clock is nothing like the scenario's
	cfg.Day, cfg.Seed, cfg.Now, cfg.Tick = scnDay, 7, w.now, time.Millisecond
	if cfg.Speed == 0 {
		cfg.Speed = MaxScenarioSpeed
	}
	r, err := StartScenario(context.Background(), store, slog.New(slog.DiscardHandler), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Stop)
	return r, w
}

// confirmedBy counts the demo practice's appointments in a half hour that were confirmed by a time.
func (s *scnStore) confirmedBy(practice int64, start time.Time, by time.Time) (n, confirmed int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.appointments {
		if a.PracticeID == practice && a.ScheduledAt.Truncate(30*time.Minute).Equal(start) {
			n++
			if a.Confirmation == ConfirmationConfirmed && !a.ConfirmedAt.After(by) {
				confirmed++
			}
		}
	}
	return
}

func TestScenarioWithoutTheFailureConfirmsAfterTheBatch(t *testing.T) {
	store := newScnStore(400)
	r, w := startScn(t, store, ScenarioConfig{})
	if st := r.Stats(); !st.Running || !st.Clock.Equal(scnDay.Add(7*time.Hour+30*time.Minute)) || st.Locked || st.Appointments == 0 {
		t.Fatalf("at the start: %+v", st)
	}
	block := scnDay.Add(9 * time.Hour)
	// Before the start nothing is in the database but the day's appointments and the answers before the day.
	if n, c := store.confirmedBy(DefaultPracticeID, block, scnDay.Add(8*time.Hour+30*time.Minute)); n != 14 || c != 4 {
		t.Fatalf("at 07:30 the 09:00 block is %d of %d confirmed, want 4 of 14", c, n)
	}
	playTo(t, r, w, 8*time.Hour+30*time.Minute)
	if n, c := store.confirmedBy(DefaultPracticeID, block, scnDay.Add(9*time.Hour)); n != 14 || c < 10 || c > 11 {
		t.Errorf("after the batch the 09:00 block is %d of %d confirmed, want 11 of 14 (or 10 if one is late)", c, n)
	}
	st := r.Stats()
	if st.Suppressed != 0 || st.Reminders == 0 || st.Confirmations == 0 || st.Errors != 0 {
		t.Errorf("stats = %+v", st)
	}
	// The same-day reminder's time is the batch's, on the scenario's clock.
	store.mu.Lock()
	for _, a := range store.appointments {
		if a.PracticeID == DefaultPracticeID && a.ScheduledAt.Equal(block) && a.ReminderSentAt.Hour() == 8 {
			if a.ReminderSentAt.Year() != 2031 || a.ReminderSentAt.Minute() > 2 {
				t.Errorf("a reminder at %s", a.ReminderSentAt)
			}
		}
		if a.ConfirmedAt.Year() == 2026 {
			t.Errorf("appointment %d has a wall clock time: %s", a.ID, a.ConfirmedAt)
		}
	}
	store.mu.Unlock()
}

func TestScenarioFailureKeepsTheDemoPracticeAtItsFirstShare(t *testing.T) {
	store := newScnStore(400)
	r, w := startScn(t, store, ScenarioConfig{Fail: true})
	playTo(t, r, w, 9*time.Hour)
	for _, h := range []time.Duration{9 * time.Hour, 9*time.Hour + 30*time.Minute} {
		if n, c := store.confirmedBy(DefaultPracticeID, scnDay.Add(h), scnDay.Add(11*time.Hour)); n != 14 || c != 4 {
			t.Errorf("with the failure the %s block is %d of %d confirmed, want 4 of 14", scnDay.Add(h).Format("15:04"), c, n)
		}
	}
	// The others went on as ever.
	if n, c := store.confirmedBy(2, scnDay.Add(10*time.Hour), scnDay.Add(11*time.Hour)); n == 0 || c < n/2 {
		t.Errorf("practice 2's 10:00 block is %d of %d confirmed: the failure is the demo practice's alone", c, n)
	}
	if st := r.Stats(); st.Suppressed == 0 || !st.Fail || !st.Locked {
		t.Errorf("stats = %+v", st)
	}
}

func TestFailureCanChangeUntilEight(t *testing.T) {
	store := newScnStore(400)
	r, w := startScn(t, store, ScenarioConfig{})
	playTo(t, r, w, 7*time.Hour+50*time.Minute)
	if err := r.SetFail(true); err != nil {
		t.Fatalf("at 07:50: %v", err)
	}
	if err := r.SetFail(false); err != nil {
		t.Fatal(err)
	}
	if err := r.SetFail(true); err != nil {
		t.Fatal(err)
	}
	playTo(t, r, w, 8*time.Hour+10*time.Minute)
	if err := r.SetFail(false); !errors.Is(err, ErrScenarioTooLate) {
		t.Fatalf("after 08:00: %v, want ErrScenarioTooLate", err)
	}
	if st := r.Stats(); !st.Fail || !st.Locked {
		t.Errorf("a refused change moved the toggle: %+v", st)
	}
	if n, c := store.confirmedBy(DefaultPracticeID, scnDay.Add(9*time.Hour), scnDay.Add(12*time.Hour)); c != 4 {
		t.Errorf("turned on at 07:50, the 09:00 block is %d of %d confirmed, want 4", c, n)
	}
}

func TestScenarioStopAndEnd(t *testing.T) {
	store := newScnStore(400)
	var ended atomic.Int32
	var finished atomic.Bool
	r, w := startScn(t, store, ScenarioConfig{OnEnd: func(f bool, err error) {
		ended.Add(1)
		finished.Store(f)
		if err != nil {
			t.Errorf("OnEnd err = %v", err)
		}
	}})
	playTo(t, r, w, 8*time.Hour+5*time.Minute)
	r.Stop()
	r.Stop() // safe twice
	if ended.Load() != 1 || finished.Load() {
		t.Fatalf("a stop called OnEnd %d times, finished=%v", ended.Load(), finished.Load())
	}
	st := r.Stats()
	if st.Running || !st.Locked {
		t.Fatalf("after a stop: %+v", st)
	}
	frozen := st.Clock
	w.add(time.Hour)
	if got := r.Stats().Clock; !got.Equal(frozen) {
		t.Errorf("the clock moved after the stop: %s then %s", frozen, got)
	}
	if err := r.SetFail(true); !errors.Is(err, ErrScenarioTooLate) {
		t.Errorf("a stopped run took the toggle: %v", err)
	}

	// A day that runs out ends by itself.
	r2, w2 := startScn(t, newScnStore(400), ScenarioConfig{OnEnd: func(f bool, err error) { finished.Store(f) }})
	finished.Store(false)
	playTo(t, r2, w2, 17*time.Hour)
	select {
	case <-r2.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the run did not end at closing time")
	}
	if !finished.Load() || r2.Stats().Running || !r2.Stats().Clock.Equal(scnDay.Add(17*time.Hour)) {
		t.Errorf("end of day: finished=%v stats=%+v", finished.Load(), r2.Stats())
	}
}

func TestScenarioEndsAfterRepeatedDatabaseErrors(t *testing.T) {
	store := newScnStore(400)
	var got atomic.Value
	done := make(chan struct{})
	r, w := startScn(t, store, ScenarioConfig{OnEnd: func(f bool, err error) { got.Store(err); close(done) }})
	store.mu.Lock()
	store.failAfter = store.calls // from now on every write fails
	store.mu.Unlock()
	w.add(40 * time.Minute) // past 08:00 at speed 30 is 80 minutes; more than enough for the batch to be due
	w.add(40 * time.Minute)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the run kept going against a database that fails")
	}
	if err, _ := got.Load().(error); err == nil {
		t.Error("the run ended without saying why")
	}
	if st := r.Stats(); st.Errors < maxConsecutiveErrors {
		t.Errorf("errors = %d", st.Errors)
	}
}

func TestScenarioRefusesWhatIsNotATuesday(t *testing.T) {
	store := newScnStore(400)
	_, err := StartScenario(context.Background(), store, slog.New(slog.DiscardHandler), ScenarioConfig{Day: scnDay.AddDate(0, 0, 1)})
	if err == nil {
		t.Fatal("a Wednesday was accepted")
	}
}

func TestScenarioStopDuringBookingGivesUp(t *testing.T) {
	store := newScnStore(400)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := StartScenario(ctx, store, slog.New(slog.DiscardHandler), ScenarioConfig{Day: scnDay})
	if !errors.Is(err, ErrScenarioStopped) {
		t.Fatalf("a cancelled start: %v, want ErrScenarioStopped", err)
	}
}

// panickyStore panics on the same-day reminder, as a bug in a store would.
type panickyStore struct{ *scnStore }

func (panickyStore) ResendReminder(context.Context, int64, time.Time, time.Time) error {
	panic("store exploded: patient Jane Quotedname")
}

// A panic in the run ends it as a failure with the fixed error, hands the cause to OnPanic only, and
// still calls OnEnd, which is what writes the claim.
func TestAPanicInTheRunEndsItAsAFailure(t *testing.T) {
	store := panickyStore{newScnStore(400)}
	var ended, panicked atomic.Value
	var logs strings.Builder
	w := &wallClock{t: time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)}
	done := make(chan struct{})
	r, err := StartScenario(context.Background(), store, slog.New(slog.NewTextHandler(&lockedWriter{w: &logs}, nil)), ScenarioConfig{
		Day: scnDay, Seed: 7, Now: w.now, Tick: time.Millisecond, Speed: MaxScenarioSpeed,
		OnPanic: func(v any, stack []byte) { panicked.Store(fmt.Sprint(v) + string(stack)) },
		OnEnd:   func(f bool, err error) { ended.Store(err); close(done) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Stop)
	w.add(time.Hour) // past the batch
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a panic in the run was not handled: OnEnd never came")
	}
	if err, _ := ended.Load().(error); !errors.Is(err, ErrScenarioPanicked) {
		t.Errorf("ended with %v, want ErrScenarioPanicked", err)
	}
	if s, _ := panicked.Load().(string); !strings.Contains(s, "Quotedname") || !strings.Contains(s, "goroutine") {
		t.Errorf("OnPanic got %q: want the value and the stack", s)
	}
	<-r.Done()
	if r.Stats().Running {
		t.Error("the run still says it is running")
	}
	if strings.Contains(logsString(&logs), "Quotedname") {
		t.Error("the panic's value reached the run's own log")
	}
}

type lockedWriter struct {
	w *strings.Builder
}

var logMu sync.Mutex

func (l *lockedWriter) Write(p []byte) (int, error) {
	logMu.Lock()
	defer logMu.Unlock()
	return l.w.Write(p)
}

func logsString(b *strings.Builder) string {
	logMu.Lock()
	defer logMu.Unlock()
	return b.String()
}

func TestAnswerDelayIsTheHistorysDistribution(t *testing.T) {
	if got := AnswerDelay(0); got != AnswerMin {
		t.Errorf("AnswerDelay(0) = %v, want %v", got, AnswerMin)
	}
	split := 1 - AnswerTailShare
	if lo, hi := AnswerDelay(split-1e-9), AnswerDelay(split); lo >= AnswerMin+AnswerSpan+time.Millisecond || hi != AnswerTailMin {
		t.Errorf("around the tail: %v then %v", lo, hi)
	}
	if got := AnswerDelay(1); got >= AnswerTailMin+AnswerTailSpan || got < AnswerTailMin {
		t.Errorf("AnswerDelay(1) = %v, want inside the tail", got)
	}
	prev := time.Duration(0)
	for q := 0.0; q < 1; q += 0.001 {
		d := AnswerDelay(q)
		if d < prev {
			t.Fatalf("AnswerDelay falls at %.3f: %v after %v", q, d, prev)
		}
		prev = d
	}
	// The same constants the history draws from: the shares of its answers within five and eight minutes.
	within := func(limit time.Duration) float64 {
		n := 0
		for i := range 10000 {
			if AnswerDelay((float64(i)+0.5)/10000) <= limit {
				n++
			}
		}
		return float64(n) / 10000
	}
	if got := within(AnswerMin + AnswerSpan); got < 0.959 || got > 0.961 {
		t.Errorf("%.3f answer within the usual span, want 0.96", got)
	}
}

// answeredBy is the share of a batch's answers that have come in t after the batch goes out, in expectation:
// the reminders go out evenly over BatchJitter and each answer comes AnswerDelay after its own.
func answeredBy(t time.Duration) float64 {
	const grid = 200
	n := 0
	for i := range grid {
		jit := time.Duration((float64(i) + 0.5) / grid * float64(BatchJitter))
		for j := range grid {
			if jit+AnswerDelay((float64(j)+0.5)/grid) <= t {
				n++
			}
		}
	}
	return float64(n) / (grid * grid)
}

// The check flags a block whose rate is below 0.6 of the baseline's at the same time of day. Whatever the
// seed, the scenario's demo practice blocks, with no failure, must follow the baseline's ramp closely
// enough never to fall below it by chance: this is the check's own rule applied to the plan and the
// expectation of the history's shape, with a margin for the history's own scatter.
func TestAnyDayWithoutTheFailureFollowsTheBaselineRamp(t *testing.T) {
	store := newScnStore(1500)
	var worst = 10.0
	for seed := uint64(1); seed <= 300; seed++ {
		plan, err := planScenario(store.snap, scnDay, seed)
		if err != nil {
			t.Fatal(err)
		}
		blocks := map[time.Time][]planned{}
		for _, p := range plan {
			if p.PracticeID == DefaultPracticeID && p.ScheduledAt.Hour() == 9 {
				k := p.ScheduledAt.Truncate(30 * time.Minute)
				blocks[k] = append(blocks[k], p)
			}
		}
		for start, ps := range blocks {
			n := len(ps)
			if n < 6 {
				continue
			}
			for at := 7*time.Hour + 50*time.Minute; at <= 8*time.Hour+30*time.Minute; at += time.Minute {
				asOf := scnDay.Add(at)
				confirmed := 0
				for _, p := range ps {
					if (!p.early.IsZero() && !p.early.After(asOf)) || (!p.answerAt.IsZero() && !p.answerAt.After(asOf)) {
						confirmed++
					}
				}
				early := math.Round(DemoPreDayRate * float64(n))
				yes := math.Round(DemoConfirmedRate * float64(n))
				base := (early + (yes-early)*answeredBy(at-8*time.Hour)) / float64(n)
				if at < 8*time.Hour {
					base = early / float64(n)
				}
				ratio := float64(confirmed) / float64(n) / base
				worst = min(worst, ratio)
				if ratio < 0.65 {
					t.Fatalf("seed %d, block %s as of %s: %d of %d confirmed against an expected rate of %.2f (ratio %.2f): the check would flag a normal day",
						seed, start.Format("15:04"), at, confirmed, n, base, ratio)
				}
			}
		}
	}
	t.Logf("the lowest ratio to the expected rate over 300 seeds: %.2f", worst)
}

// A booking that outruns the caller's time limit is a failure of the database, not a stop: only a cancelled
// context is ErrScenarioStopped.
func TestABookingThatRunsOutOfTimeIsNotAStop(t *testing.T) {
	store := newScnStore(400)
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()
	_, err := StartScenario(ctx, store, slog.New(slog.DiscardHandler), ScenarioConfig{Day: scnDay})
	if err == nil || errors.Is(err, ErrScenarioStopped) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a booking out of time: %v, want a failure that wraps the deadline", err)
	}
}

// A panic in a callback cannot keep Stop waiting: done is closed whatever OnEnd and OnPanic do.
func TestAPanickingCallbackCannotHangStop(t *testing.T) {
	for name, store := range map[string]ScenarioStore{"OnEnd": newScnStore(400), "OnPanic": panickyStore{newScnStore(400)}} {
		t.Run(name, func(t *testing.T) {
			w := &wallClock{t: time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)}
			r, err := StartScenario(context.Background(), store, slog.New(slog.DiscardHandler), ScenarioConfig{
				Day: scnDay, Seed: 7, Now: w.now, Tick: time.Millisecond, Speed: MaxScenarioSpeed,
				OnEnd:   func(bool, error) { panic("end hook exploded") },
				OnPanic: func(any, []byte) { panic("panic hook exploded") },
			})
			if err != nil {
				t.Fatal(err)
			}
			w.add(time.Hour) // the panicky store panics on the batch
			stopped := make(chan struct{})
			go func() { r.Stop(); close(stopped) }()
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("Stop hung behind a callback that panicked")
			}
			select {
			case <-r.Done():
			default:
				t.Fatal("done is not closed")
			}
		})
	}
}
