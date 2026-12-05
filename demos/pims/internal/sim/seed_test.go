package sim

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"
)

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

// loadingStore is a fakeStore whose Load tells what is in it, as MySQLStore's does.
type loadingStore struct {
	*fakeStore
	loads int
}

func (l *loadingStore) Load(context.Context, time.Time) (Snapshot, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loads++
	var snap Snapshot
	snap.PatientPractices = map[int64]int64{}
	for id := range l.practices {
		snap.Practices = append(snap.Practices, id)
	}
	slices.Sort(snap.Practices)
	for id, p := range l.patients {
		snap.Patients = append(snap.Patients, id)
		snap.PatientPractices[id] = p.PracticeID
	}
	for _, a := range l.appointments {
		snap.Booked = append(snap.Booked, a.Appointment)
		if a.Status == StatusScheduled {
			snap.Scheduled = append(snap.Scheduled, a.Appointment)
		}
	}
	for _, v := range l.visits {
		if v.CheckIn.After(snap.Latest) {
			snap.Latest = v.CheckIn
		}
		if v.Status == "IN_PROGRESS" {
			snap.OpenVisits = append(snap.OpenVisits, v.Visit)
		}
	}
	return snap, nil
}

func TestSeedWritesExactlyOneRecordToEachTable(t *testing.T) {
	st := &loadingStore{fakeStore: newFakeStore()}
	s := New(st, discard(), 7)
	res, err := s.Seed(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res != (SeedResult{Practices: 1, Patients: 1, Appointments: 1, Visits: 1}) || res.Total() != 4 {
		t.Fatalf("Seed = %+v", res)
	}
	if len(st.practices) != 1 || len(st.patients) != 1 || len(st.appointments) != 1 || len(st.visits) != 1 {
		t.Fatalf("tables hold %d practices, %d patients, %d appointments, %d visits", len(st.practices), len(st.patients), len(st.appointments), len(st.visits))
	}
	// The appointment and the visit are the seeded patient's, and the appointment is still ahead.
	var pid int64
	for id := range st.patients {
		pid = id
	}
	for _, a := range st.appointments {
		if a.PatientID != pid || a.Status != StatusScheduled || a.Confirmation != ConfirmationPending || a.Type == "" || !a.ReminderSentAt.IsZero() {
			t.Errorf("appointment %+v", a)
		}
		if _, ok := st.practices[a.PracticeID]; !ok || a.PracticeID != st.patients[pid].PracticeID {
			t.Errorf("appointment %d is at practice %d, which is not the patient's, %d", a.ID, a.PracticeID, st.patients[pid].PracticeID)
		}
	}
	for _, v := range st.visits {
		if v.PatientID != pid || v.Status != "IN_PROGRESS" || v.Type != VisitWalkIn && v.Type != VisitEmergency {
			t.Errorf("visit %+v", v)
		}
	}
}

func TestSeedIsNotASimulation(t *testing.T) {
	st := &loadingStore{fakeStore: newFakeStore()}
	s := New(st, discard(), 7)
	if _, err := s.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := s.Stats()
	if got.Running || got.Events != 0 || len(got.ByKind) != 0 || s.cancel != nil {
		t.Errorf("a seed changed the simulation's state: %+v", got)
	}
	// And the simulator can start straight after.
	if err := s.Start(context.Background(), MaxRate); err != nil {
		t.Fatalf("Start after a seed: %v", err)
	}
	s.Stop()
}

func TestSeedingAgainstASeededClinicWritesNothing(t *testing.T) {
	st := &loadingStore{fakeStore: newFakeStore()}
	s := New(st, discard(), 7)
	if _, err := s.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, err := s.Seed(context.Background())
	if err != nil || res.Total() != 0 {
		t.Fatalf("second Seed = %+v, %v", res, err)
	}
	if len(st.patients) != 1 || len(st.appointments) != 1 || len(st.visits) != 1 {
		t.Errorf("a retried setup added records: %d patients, %d appointments, %d visits", len(st.patients), len(st.appointments), len(st.visits))
	}
}

func TestSeedFillsOnlyTheTablesThatAreEmpty(t *testing.T) {
	// The console can register a patient while setup is still going.
	st := &loadingStore{fakeStore: newFakeStore()}
	_, _ = st.EnsurePractice(context.Background(), practices[2])
	pid, _ := st.InsertPatient(context.Background(), Patient{PracticeID: practices[2].ID, MRN: "MC000000001", FirstName: "A", LastName: "B", Sex: "F"})
	s := New(st, discard(), 7)
	res, err := s.Seed(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res != (SeedResult{Appointments: 1, Visits: 1}) {
		t.Fatalf("Seed = %+v, want an appointment and a visit only", res)
	}
	if len(st.patients) != 1 || len(st.practices) != 1 {
		t.Errorf("%d patients and %d practices, want the ones that were there", len(st.patients), len(st.practices))
	}
	for _, a := range st.appointments {
		if a.PracticeID != practices[2].ID {
			t.Errorf("the appointment is at practice %d, not the patient's, %d", a.PracticeID, practices[2].ID)
		}
		if a.PatientID != pid {
			t.Errorf("the appointment is for patient %d, not the only one, %d", a.PatientID, pid)
		}
	}
}

func TestSeedReportsAFailedWriteAndLeavesTheSimulatorFree(t *testing.T) {
	st := &loadingStore{fakeStore: newFakeStore()}
	st.failAfter = 2 // the practice and the patient go in, the appointment does not
	s := New(st, discard(), 7)
	res, err := s.Seed(context.Background())
	if err == nil || res.Patients != 1 || res.Appointments != 0 {
		t.Fatalf("Seed = %+v, %v", res, err)
	}
	if len(st.practices) != 1 || len(st.patients) != 1 {
		t.Fatalf("%d practices and %d patients written", len(st.practices), len(st.patients))
	}
	st.failAfter = 0
	// The next try finishes what is missing, and still writes a single record to each table.
	res, err = s.Seed(context.Background())
	if err != nil || res != (SeedResult{Appointments: 1, Visits: 1}) {
		t.Fatalf("retry = %+v, %v", res, err)
	}
	if len(st.patients) != 1 || len(st.appointments) != 1 || len(st.visits) != 1 {
		t.Errorf("tables hold %d, %d, %d", len(st.patients), len(st.appointments), len(st.visits))
	}
}

func TestSeedAndStartTakeTurns(t *testing.T) {
	st := &loadingStore{fakeStore: newFakeStore()}
	s := New(st, discard(), 7)
	if err := s.Start(context.Background(), MaxRate); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if _, err := s.Seed(context.Background()); !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("Seed while the simulator runs = %v, want ErrAlreadyRunning: the generator has one writer at a time", err)
	}

	// And the other way: a Start that arrives while Seed has the generator is refused, not interleaved.
	s2 := New(&blockingLoad{loadingStore: &loadingStore{fakeStore: newFakeStore()}, release: make(chan struct{}), entered: make(chan struct{})}, discard(), 7)
	b := s2.store.(*blockingLoad)
	done := make(chan error, 1)
	go func() { _, err := s2.Seed(context.Background()); done <- err }()
	<-b.entered
	if err := s2.Start(context.Background(), 1); !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("Start during a seed = %v, want ErrAlreadyRunning", err)
	}
	close(b.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := s2.Start(context.Background(), 1); err != nil {
		t.Errorf("Start after the seed = %v", err)
	}
	s2.Stop()
}

type blockingLoad struct {
	*loadingStore
	entered chan struct{}
	release chan struct{}
}

func (b *blockingLoad) Load(ctx context.Context, from time.Time) (Snapshot, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-b.release
	return b.loadingStore.Load(ctx, from)
}

// stallingStore blocks a write until its context ends, as a MySQL that has stopped answering does.
type stallingStore struct {
	*loadingStore
	stallPatient, stallLoad bool
	sawDeadline             bool
}

func (s *stallingStore) InsertPatient(ctx context.Context, p Patient) (int64, error) {
	if s.stallPatient {
		_, s.sawDeadline = ctx.Deadline()
		<-ctx.Done()
		return 0, ctx.Err()
	}
	return s.loadingStore.InsertPatient(ctx, p)
}

func (s *stallingStore) Load(ctx context.Context, from time.Time) (Snapshot, error) {
	if s.stallLoad {
		<-ctx.Done()
		return Snapshot{}, ctx.Err()
	}
	return s.loadingStore.Load(ctx, from)
}

func TestSeedGivesEachWriteTheSimulatorsTimeLimitSoAStalledMySQLCannotHangSetup(t *testing.T) {
	st := &stallingStore{loadingStore: &loadingStore{fakeStore: newFakeStore()}, stallPatient: true}
	s := New(st, discard(), 7)
	s.opTO = 50 * time.Millisecond
	done := make(chan error, 1)
	go func() { _, err := s.Seed(context.Background()); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Seed = %v, want the write's deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Seed hung on a write that never answers")
	}
	if !st.sawDeadline {
		t.Error("the write was given no deadline")
	}
	// The generator is free again: a start is not refused for ever.
	st.stallPatient = false
	if err := s.Start(context.Background(), MaxRate); err != nil {
		t.Fatalf("Start after a seed that timed out: %v", err)
	}
	s.Stop()
}

func TestSeedGivesTheLoadATimeLimitToo(t *testing.T) {
	st := &stallingStore{loadingStore: &loadingStore{fakeStore: newFakeStore()}, stallLoad: true}
	s := New(st, discard(), 7)
	s.loadTO = 50 * time.Millisecond
	done := make(chan error, 1)
	go func() { _, err := s.Seed(context.Background()); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Seed = %v, want the load's deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Seed hung on a load that never answers")
	}
}

// conflictingWrites loses a race on its first few writes, as when the console books the same slot
// or takes the same MRN while the seed runs.
type conflictingWrites struct {
	*loadingStore
	patient, appointment, visit int
}

func (c *conflictingWrites) InsertPatient(ctx context.Context, p Patient) (int64, error) {
	if c.patient > 0 {
		c.patient--
		return 0, fmt.Errorf("insert patient: %w", ErrConflict)
	}
	return c.loadingStore.InsertPatient(ctx, p)
}

func (c *conflictingWrites) InsertAppointment(ctx context.Context, a Appointment) (int64, error) {
	if c.appointment > 0 {
		c.appointment--
		return 0, fmt.Errorf("book appointment: %w", ErrConflict)
	}
	return c.loadingStore.InsertAppointment(ctx, a)
}

func (c *conflictingWrites) CheckIn(ctx context.Context, v Visit) (int64, error) {
	if c.visit > 0 {
		c.visit--
		return 0, fmt.Errorf("check in: %w", ErrConflict)
	}
	return c.loadingStore.CheckIn(ctx, v)
}

func TestSeedTriesAgainWhenARaceIsLostAsTheSimulatorDoes(t *testing.T) {
	st := &conflictingWrites{loadingStore: &loadingStore{fakeStore: newFakeStore()}, patient: 2, appointment: 2, visit: 2}
	s := New(st, discard(), 7)
	res, err := s.Seed(context.Background())
	if err != nil || res != (SeedResult{Practices: 1, Patients: 1, Appointments: 1, Visits: 1}) {
		t.Fatalf("Seed = %+v, %v: a console booking the same slot must not fail the step", res, err)
	}
	if len(st.patients) != 1 || len(st.appointments) != 1 || len(st.visits) != 1 {
		t.Errorf("tables hold %d, %d, %d: a lost race must not leave a second record", len(st.patients), len(st.appointments), len(st.visits))
	}
	// A retry after a lost MRN race takes the next MRN, not the same one again.
	var mrns []string
	for _, p := range st.patients {
		mrns = append(mrns, p.MRN)
	}
	if len(mrns) != 1 || mrns[0] == "M000000001" {
		t.Errorf("MRNs %v: after two lost races the third try should have used a new number", mrns)
	}
}

func TestSeedGivesUpOnARaceThatIsLostEveryTime(t *testing.T) {
	st := &conflictingWrites{loadingStore: &loadingStore{fakeStore: newFakeStore()}, appointment: 1000}
	s := New(st, discard(), 7)
	res, err := s.Seed(context.Background())
	if !errors.Is(err, ErrConflict) || res.Patients != 1 || res.Appointments != 0 {
		t.Fatalf("Seed = %+v, %v, want the conflict after the patient was written", res, err)
	}
	if st.appointment < 1000-seedAttempts {
		t.Errorf("%d attempts: the retry is not bounded", 1000-st.appointment)
	}
}

// A simulation that has run has filled the practices table. A seed after it, which only finds a
// table empty if somebody emptied it, adds no practice of its own to the full roster.
func TestSeedAddsNoPracticeWhenTheRosterIsThere(t *testing.T) {
	st := &loadingStore{fakeStore: newFakeStore()}
	for _, p := range practices {
		_, _ = st.EnsurePractice(context.Background(), p)
	}
	s := New(st, discard(), 7)
	res, err := s.Seed(context.Background())
	if err != nil || res.Practices != 0 || res.Patients != 1 {
		t.Fatalf("Seed = %+v, %v", res, err)
	}
	if len(st.practices) != len(practices) {
		t.Errorf("%d practices, want the %d of the roster", len(st.practices), len(practices))
	}
	for _, p := range st.patients {
		if p.PracticeID != practices[0].ID {
			t.Errorf("the seeded patient is at practice %d, want the first existing one", p.PracticeID)
		}
	}
}
