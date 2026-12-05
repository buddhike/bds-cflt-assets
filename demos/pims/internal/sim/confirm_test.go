package sim

import (
	"context"
	"errors"
	"testing"
	"time"
)

func monday(h, min int) time.Time { return time.Date(2030, 3, 4, h, min, 0, 0, time.UTC) }

func appt(id int64, at time.Time) Appointment {
	return Appointment{ID: id, PatientID: id, PracticeID: 1, Provider: "Dr Test", ScheduledAt: at, Duration: 15 * time.Minute, Confirmation: ConfirmationPending}
}

// answersAt is a fate in which every patient confirms, at fraction of the wait.
func answersAt(fraction float64) func(int64) (bool, float64) {
	return func(int64) (bool, float64) { return true, fraction }
}

func TestRemindableIsTheEarliestAppointmentInsideTheLeadWithNoReminder(t *testing.T) {
	m := newModel(monday(9, 0))
	past := appt(1, monday(8, 30))     // already begun
	reminded := appt(2, monday(10, 0)) // already reminded
	reminded.ReminderSentAt = monday(8, 0)
	soon := appt(3, monday(11, 0))                               // the one
	far := appt(4, time.Date(2030, 3, 8, 10, 0, 0, 0, time.UTC)) // beyond 48 hours
	for _, a := range []Appointment{far, soon, past, reminded} {
		m.insertScheduled(a)
	}
	i := m.remindable()
	if i < 0 || m.scheduled[i].ID != 3 {
		t.Fatalf("remindable = %d (%+v), want appointment 3", i, m.scheduled)
	}
	m.scheduled[i].ReminderSentAt = m.now
	if got := m.remindable(); got != -1 {
		t.Errorf("remindable = %d after reminding it, want none: the far one is out of the window", got)
	}
}

func TestConfirmableWaitsForTheAnswerTimeAndSkipsAnswered(t *testing.T) {
	m := newModel(monday(9, 0))
	a := appt(1, monday(15, 0))
	a.ReminderSentAt = monday(9, 0)
	b := appt(2, monday(16, 0))
	b.ReminderSentAt = monday(9, 0)
	b.Confirmation = ConfirmationConfirmed
	unreminded := appt(3, monday(12, 0))
	for _, x := range []Appointment{a, b, unreminded} {
		m.insertScheduled(x)
	}
	// 6 hours of wait, half of it: three hours after the reminder.
	if got := m.confirmable(answersAt(0.5)); got != -1 {
		t.Fatalf("confirmable = %d at the moment of the reminder", got)
	}
	m.now = monday(11, 59)
	if got := m.confirmable(answersAt(0.5)); got != -1 {
		t.Fatalf("confirmable = %d before the patient has had time to answer", got)
	}
	m.now = monday(12, 0)
	i := m.confirmable(answersAt(0.5))
	if i < 0 || m.scheduled[i].ID != 1 {
		t.Fatalf("confirmable = %d, want appointment 1 (2 was answered, 3 not reminded)", i)
	}
	never := func(int64) (bool, float64) { return false, 0.5 }
	if got := m.confirmable(never); got != -1 {
		t.Errorf("confirmable = %d for a patient who will not answer", got)
	}
}

func TestAnswerComesBeforeTheAppointmentWhenItIsSoon(t *testing.T) {
	m := newModel(monday(9, 0))
	a := appt(1, monday(10, 0)) // one hour away: the wait is the hour, not six
	a.ReminderSentAt = monday(9, 0)
	m.insertScheduled(a)
	m.now = monday(9, 30)
	if i := m.confirmable(answersAt(0.5)); i != 0 {
		t.Fatalf("confirmable = %d at half way through the hour", i)
	}
}

func TestRestoreKeepsReminderAndConfirmationState(t *testing.T) {
	m := newModel(monday(9, 0))
	a := appt(1, monday(11, 0))
	a.ReminderSentAt = monday(8, 0)
	a.Confirmation = ConfirmationConfirmed
	a.ConfirmedAt = monday(8, 30)
	m.restore(Snapshot{
		Patients: []int64{1, 2}, PatientPractices: map[int64]int64{1: 3, 2: 1}, Practices: []int64{1, 3},
		Booked: []Appointment{a}, Scheduled: []Appointment{a},
	})
	if m.remindable() != -1 || m.confirmable(answersAt(0.5)) != -1 {
		t.Error("a resumed run would remind or confirm an appointment again")
	}
	if m.patientPractice(1) != 3 || m.patientPractice(2) != 1 || m.patientPractice(99) != DefaultPracticeID {
		t.Errorf("patient practices: %d %d %d", m.patientPractice(1), m.patientPractice(2), m.patientPractice(99))
	}
	if !m.practices[1] || !m.practices[3] || m.practices[2] {
		t.Errorf("known practices: %v", m.practices)
	}
}

// choose offers a reminder or a confirmation only when there is something to send or answer.
func TestChooseOffersRemindersAndConfirmationsOnlyWhenThereIsWork(t *testing.T) {
	s := newTestSim(newFakeStore())
	m := s.m
	m.patients = []int64{1}
	draw := func() map[Kind]int {
		got := map[Kind]int{}
		for range 3000 {
			got[s.choose(m)]++
		}
		return got
	}
	if got := draw(); got[KindRemind] != 0 || got[KindConfirm] != 0 {
		t.Fatalf("nothing is scheduled but choose gave %v", got)
	}
	a := appt(1, m.now.Add(5*time.Hour))
	m.insertScheduled(a)
	if got := draw(); got[KindRemind] == 0 || got[KindConfirm] != 0 {
		t.Fatalf("an unreminded appointment should get reminders and no confirmations: %v", got)
	}
	m.scheduled[0].ReminderSentAt = m.now
	m.now = m.now.Add(4 * time.Hour)
	// the 5-hour wait is 4.5 hours at most, and the weighted fate says yes
	for id := int64(1); ; id++ {
		m.scheduled[0].ID = id
		if yes, f := s.gen.fate(id); yes && f < 0.6 {
			break
		}
	}
	if got := draw(); got[KindRemind] != 0 || got[KindConfirm] == 0 {
		t.Fatalf("a reminded appointment whose patient will answer should get confirmations: %v", got)
	}
}

func TestStepRemindsThenConfirmsWithTheSimulatorClock(t *testing.T) {
	store := newFakeStore()
	s := newTestSim(store)
	m := s.m
	ctx := context.Background()
	if err := s.registerAt(ctx, m, 2); err != nil {
		t.Fatal(err)
	}
	if err := s.bookAppointment(ctx, m); err != nil {
		t.Fatal(err)
	}
	if len(m.scheduled) != 1 {
		t.Fatalf("%d scheduled", len(m.scheduled))
	}
	id := m.scheduled[0].ID
	if got := store.appointments[id]; got.PracticeID != 2 {
		t.Fatalf("the appointment is at practice %d, the patient's is 2", got.PracticeID)
	}
	// Make sure this one will answer, so the test does not depend on a draw.
	for ; ; id++ {
		if yes, _ := s.gen.fate(id); yes {
			break
		}
	}
	if id != m.scheduled[0].ID {
		old := m.scheduled[0].ID
		fa := store.appointments[old]
		delete(store.appointments, old)
		fa.ID = id
		store.appointments[id] = fa
		m.scheduled[0].ID = id
	}
	if err := s.confirmAppointment(ctx, m); err != nil || store.appointments[id].Confirmation != ConfirmationPending {
		t.Fatalf("confirmed before any reminder: %v", err)
	}
	remindedAt := m.now
	if err := s.sendReminder(ctx, m); err != nil {
		t.Fatal(err)
	}
	got := store.appointments[id]
	if !got.ReminderSentAt.Equal(remindedAt.Truncate(time.Second)) || got.ReminderSentAt.Year() != 2030 {
		t.Fatalf("reminder at %v, want the simulator's clock, %v", got.ReminderSentAt, remindedAt)
	}
	if err := s.sendReminder(ctx, m); err != nil || m.remindable() != -1 {
		t.Fatalf("a second reminder: %v", err)
	}
	// Let the patient's time pass, a tick at a time, as the run does.
	for i := 0; i < 400 && store.appointments[id].Confirmation != ConfirmationConfirmed; i++ {
		m.tick(stepPerEvent)
		if m.scheduled[0].ScheduledAt.Before(m.now) {
			break
		}
		if err := s.confirmAppointment(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	got = store.appointments[id]
	if got.Confirmation != ConfirmationConfirmed || got.ConfirmedAt.Before(got.ReminderSentAt) || !got.ConfirmedAt.Before(got.ScheduledAt) {
		t.Fatalf("confirmation %s at %v, reminded %v, scheduled %v", got.Confirmation, got.ConfirmedAt, got.ReminderSentAt, got.ScheduledAt)
	}
	if store.conflicts != 0 {
		t.Errorf("%d conflicts", store.conflicts)
	}
}

func TestPatientCancellationSetsTheConfirmationToo(t *testing.T) {
	store := newFakeStore()
	s := newTestSim(store)
	m := s.m
	ctx := context.Background()
	if err := s.register(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := s.bookAppointment(ctx, m); err != nil {
		t.Fatal(err)
	}
	id := m.scheduled[0].ID
	if err := s.cancelAppointment(ctx, m); err != nil {
		t.Fatal(err)
	}
	if got := store.appointments[id]; got.Status != StatusCancelled || got.Confirmation != ConfirmationCancelledByPatient {
		t.Errorf("after a cancellation: %s, %s", got.Status, got.Confirmation)
	}
	// A no-show is not a cancellation and keeps whatever the patient had answered.
	if err := s.register(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := s.bookAppointment(ctx, m); err != nil {
		t.Fatal(err)
	}
	id = m.scheduled[0].ID
	m.now = m.scheduled[0].ScheduledAt.Add(time.Hour)
	if err := s.noShow(ctx, m); err != nil {
		t.Fatal(err)
	}
	if got := store.appointments[id]; got.Status != StatusNoShow || got.Confirmation != ConfirmationPending {
		t.Errorf("after a no-show: %s, %s", got.Status, got.Confirmation)
	}
}

func TestAConflictOnAReminderDropsTheAppointmentFromTheModel(t *testing.T) {
	store := newFakeStore()
	s := newTestSim(store)
	m := s.m
	ctx := context.Background()
	if err := s.register(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := s.bookAppointment(ctx, m); err != nil {
		t.Fatal(err)
	}
	// Someone (the console) cancelled it since the model last heard.
	store.appointments[m.scheduled[0].ID].Status = StatusCancelled
	m.scheduled[0].ScheduledAt = m.now.Add(time.Hour)
	err := s.sendReminder(ctx, m)
	if !errors.Is(err, ErrConflict) || len(m.scheduled) != 0 {
		t.Fatalf("err = %v, %d scheduled: a stale appointment must be forgotten", err, len(m.scheduled))
	}
}

func TestUrgentAppointmentsAreBookedForTodayOrTomorrow(t *testing.T) {
	s := newTestSim(newFakeStore())
	now := s.m.now
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	for range 500 {
		at := s.candidateSlot(now, 15*time.Minute, TypeUrgent)
		if d := at.Sub(day); d < 0 || d >= 48*time.Hour {
			t.Fatalf("an urgent slot at %v is more than a day after %v", at, now)
		}
	}
}

func TestASimulatorFindingAHalfLoadedHistoryNumbersAboveTheWholeRange(t *testing.T) {
	for _, tc := range []struct{ max, want int64 }{
		{12, 12},                               // the seed's and the simulator's own
		{HistoryMRNBase + 4000, HistoryMRNEnd}, // inside the history's range: part written
		{HistoryMRNEnd + 7, HistoryMRNEnd + 7}, // already above it
	} {
		m := newModel(time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC))
		m.restore(Snapshot{MaxMRN: tc.max})
		if m.mrnSeq != tc.want {
			t.Errorf("max mrn %d: next numbers follow %d, want %d", tc.max, m.mrnSeq, tc.want)
		}
	}
}
