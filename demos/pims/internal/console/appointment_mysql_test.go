package console

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"pims/internal/sim"
)

func (f *fixture) book(p Patient, in AppointmentInput) Appointment {
	f.t.Helper()
	a, err := f.m.CreateAppointment(context.Background(), p.MRN, in)
	if err != nil {
		f.t.Fatalf("CreateAppointment: %v", err)
	}
	return a
}

// setStatus changes an appointment as the simulator does, behind the console's back.
func (f *fixture) setStatus(id int64, status string) {
	f.t.Helper()
	if _, err := f.db.Exec(`UPDATE appointments SET status = ? WHERE id = ?`, status, id); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) cancel(id int64) Appointment {
	f.t.Helper()
	a, err := f.m.UpdateAppointment(context.Background(), id, AppointmentInput{Status: "CANCELLED"})
	if err != nil {
		f.t.Fatalf("cancel: %v", err)
	}
	return a
}

// at is a booking with a provider (an index into the roster) at a time on the test day.
func at(provider int, clock string) AppointmentInput {
	in := validAppointment()
	in.Provider = sim.Providers()[provider].Name
	in.ScheduledAt = testDay + "T" + clock
	return in
}

func onDay(in AppointmentInput, day string) AppointmentInput {
	in.ScheduledAt = day + in.ScheduledAt[len(day):]
	return in
}

func withLength(in AppointmentInput, minutes int) AppointmentInput {
	in.DurationMinutes = minutes
	return in
}

func wantConflict(t *testing.T, err error, text string) {
	t.Helper()
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if !strings.Contains(err.Error(), text) {
		t.Errorf("err = %q, want it to say %q", err, text)
	}
}

func TestCreateAppointment(t *testing.T) {
	f := newFixture(t)
	p := f.createPatient(validPatient())
	in := withLength(at(3, "10:30"), 30) // a paediatrician
	a := f.book(p, in)

	if a.ID == 0 || a.PatientID != p.ID || a.Status != "SCHEDULED" {
		t.Errorf("unexpected appointment: %+v", a)
	}
	if a.Provider != in.Provider || a.Department != "Paediatrics" || a.ScheduledAt != testDay+"T10:30" || a.DurationMinutes != 30 || a.Reason != in.Reason {
		t.Errorf("the saved appointment differs from the input: %+v", a)
	}
	var date string
	if err := f.db.QueryRow(`SELECT CAST(appointment_date AS CHAR) FROM appointments WHERE id = ?`, a.ID).Scan(&date); err != nil {
		t.Fatal(err)
	}
	if date != testDay {
		t.Errorf("appointment_date = %q, want %s, as the schema's check requires", date, testDay)
	}

	blank := at(4, "10:30")
	blank.Reason = ""
	b := f.book(f.createPatient(validPatient()), blank)
	var reason sql.NullString
	if err := f.db.QueryRow(`SELECT reason FROM appointments WHERE id = ?`, b.ID).Scan(&reason); err != nil || reason.Valid {
		t.Errorf("reason = %+v, %v; want NULL when left blank", reason, err)
	}
}

func TestCreateAppointmentRefusals(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.createPatient(validPatient())

	if _, err := f.m.CreateAppointment(ctx, "MC000000000", at(0, "09:00")); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown patient: err = %v, want ErrNotFound", err)
	}
	bad := at(0, "09:00")
	bad.Provider = "Dr Nobody"
	if _, err := f.m.CreateAppointment(ctx, p.MRN, bad); !errors.Is(err, ErrInvalid) {
		t.Errorf("unknown provider: err = %v, want ErrInvalid", err)
	}
	if got, err := f.m.Appointments(ctx, p.MRN); err != nil || len(got) != 0 {
		t.Errorf("refused bookings left %d appointments, %v", len(got), err)
	}
}

func TestAppointmentsMustBeInTheFutureButNotTooFarAhead(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.createPatient(validPatient())

	past := time.Now().UTC().AddDate(0, 0, -7)
	for past.Weekday() == time.Saturday || past.Weekday() == time.Sunday {
		past = past.AddDate(0, 0, 1)
	}
	for name, when := range map[string]string{
		"last week":  past.Format(time.DateOnly) + "T09:00",
		"far future": weekdayFrom(time.Now().UTC().AddDate(3, 0, 0)) + "T09:00",
		"year one":   "0001-01-01T09:00",
	} {
		in := validAppointment()
		in.ScheduledAt = when
		if _, err := f.m.CreateAppointment(ctx, p.MRN, in); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}

	// An old appointment that was left scheduled can still be cancelled, and its reason
	// edited: only moving it to a time is held to the window.
	res, err := f.db.Exec(`INSERT INTO appointments (patient_id, practice_id, provider, department, scheduled_at, appointment_date, duration_minutes, reason, status)
		VALUES (?, 1, ?, 'General Practice', ?, ?, 15, 'Old', 'SCHEDULED')`, p.ID, sim.Providers()[0].Name, past.Format(time.DateOnly)+" 09:00:00", past.Format(time.DateOnly))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	edit := validAppointment()
	edit.ScheduledAt = past.Format(time.DateOnly) + "T09:00"
	edit.Reason = "Still old"
	if got, err := f.m.UpdateAppointment(ctx, id, edit); err != nil || got.Reason != "Still old" {
		t.Errorf("editing the reason of an old appointment: %+v, %v", got, err)
	}
	edit.ScheduledAt = past.Format(time.DateOnly) + "T10:00"
	if _, err := f.m.UpdateAppointment(ctx, id, edit); !errors.Is(err, ErrInvalid) {
		t.Errorf("moving it to another time in the past: err = %v, want ErrInvalid", err)
	}
	if got := f.cancel(id); got.Status != "CANCELLED" {
		t.Errorf("cancelling an old appointment: %+v", got)
	}
}

func weekdayFrom(d time.Time) string {
	for d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
		d = d.AddDate(0, 0, 1)
	}
	return d.Format(time.DateOnly)
}

func TestOneAppointmentPerPatientPerDay(t *testing.T) {
	f := newFixture(t)
	p := f.createPatient(validPatient())
	f.book(p, at(0, "09:00"))

	_, err := f.m.CreateAppointment(context.Background(), p.MRN, at(1, "14:00"))
	wantConflict(t, err, "already has an appointment on "+testDay)

	// Another patient is free to book that day.
	f.book(f.createPatient(validPatient()), at(1, "14:00"))
}

func TestProviderCannotBeDoubleBooked(t *testing.T) {
	f := newFixture(t)
	f.book(f.createPatient(validPatient()), withLength(at(0, "09:15"), 30)) // 09:15 to 09:45
	ctx := context.Background()
	other := f.createPatient(validPatient())

	for _, tt := range []struct {
		clock string
		mins  int
	}{
		{"09:15", 15}, // the same start
		{"09:30", 15}, // inside it
		{"09:00", 30}, // ends after it starts
		{"09:45", 15}, // starts where it ends is fine: see below
	} {
		_, err := f.m.CreateAppointment(ctx, other.MRN, withLength(at(0, tt.clock), tt.mins))
		if tt.clock == "09:45" {
			if err != nil {
				t.Errorf("a booking that starts where another ends: %v", err)
			}
			continue
		}
		wantConflict(t, err, "is already booked between "+tt.clock)
	}
	// Ending exactly where another starts is fine too, and so is another provider at the same time.
	third := f.createPatient(validPatient())
	f.book(third, withLength(at(0, "09:00"), 15))
	f.book(f.createPatient(validPatient()), at(1, "09:15"))
}

func TestCheckedInAndCompletedAppointmentsStillHoldTheProvider(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for i, status := range []string{"CHECKED_IN", "COMPLETED"} {
		a := f.book(f.createPatient(validPatient()), at(i, "09:00"))
		f.setStatus(a.ID, status)
		_, err := f.m.CreateAppointment(ctx, f.createPatient(validPatient()).MRN, at(i, "09:00"))
		wantConflict(t, err, "is already booked")
	}
}

func TestCancelledAppointmentFreesTheProviderButHoldsItsExactStart(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := f.book(f.createPatient(validPatient()), withLength(at(0, "09:00"), 30))
	f.cancel(a.ID)

	other := f.createPatient(validPatient())
	// The schema's unique key on provider and start still holds the cancelled start, and the
	// answer says so up front, rather than letting the database refuse a booking that was offered.
	_, err := f.m.CreateAppointment(ctx, other.MRN, at(0, "09:00"))
	wantConflict(t, err, "has a cancelled appointment at 09:00 that still holds that start time")
	// But the provider's time is free: a booking that starts later and overlaps it is not refused.
	f.book(other, at(0, "09:15"))
}

func TestNoShowAppointmentHoldsItsStartToo(t *testing.T) {
	f := newFixture(t)
	a := f.book(f.createPatient(validPatient()), at(0, "09:00"))
	f.setStatus(a.ID, "NO_SHOW")
	_, err := f.m.CreateAppointment(context.Background(), f.createPatient(validPatient()).MRN, at(0, "09:00"))
	wantConflict(t, err, "has a no show appointment at 09:00")
}

func TestAppointmentsAreListedLatestFirst(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.createPatient(validPatient())

	if got, err := f.m.Appointments(ctx, p.MRN); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("a patient with none: %v, %v; want an empty, non-nil list", got, err)
	}
	early := f.book(p, at(0, "09:00"))
	late := f.book(p, onDay(at(0, "09:00"), dayAt(1)))

	got, err := f.m.Appointments(ctx, " "+strings.ToLower(p.MRN))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != late.ID || got[1].ID != early.ID {
		t.Errorf("got %+v, want %d then %d", got, late.ID, early.ID)
	}
	if _, err := f.m.Appointments(ctx, "MC000000000"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown patient: err = %v, want ErrNotFound", err)
	}
}

func TestAppointmentsListStopsAtTheLimitKeepingTheLatest(t *testing.T) {
	f := newFixture(t)
	p := f.createPatient(validPatient())
	var last Appointment
	for i := range maxAppointments + 1 {
		last = f.book(p, onDay(at(0, "09:00"), weekdayAt(i)))
	}
	got, err := f.m.Appointments(context.Background(), p.MRN)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != maxAppointments || got[0].ID != last.ID {
		t.Errorf("%d appointments, first %d; want %d, starting with the latest (%d)", len(got), got[0].ID, maxAppointments, last.ID)
	}
}

func TestUpdateAppointment(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.createPatient(validPatient())
	a := f.book(p, at(0, "09:00"))

	edit := withLength(onDay(at(5, "13:45"), dayAt(2)), 30) // a cardiologist, on a Wednesday
	edit.Reason = ""
	got, err := f.m.UpdateAppointment(ctx, a.ID, edit)
	if err != nil {
		t.Fatalf("UpdateAppointment: %v", err)
	}
	if got.ID != a.ID || got.PatientID != p.ID || got.Status != "SCHEDULED" {
		t.Errorf("identity changed: %+v", got)
	}
	if got.Provider != edit.Provider || got.Department != "Cardiology" || got.ScheduledAt != dayAt(2)+"T13:45" || got.DurationMinutes != 30 || got.Reason != "" {
		t.Errorf("edits not saved: %+v", got)
	}
	var date string
	if err := f.db.QueryRow(`SELECT CAST(appointment_date AS CHAR) FROM appointments WHERE id = ?`, a.ID).Scan(&date); err != nil || date != dayAt(2) {
		t.Errorf("appointment_date = %q, %v; want it to follow the new time", date, err)
	}

	// Saving the same details again is not an error, though MySQL changes no row.
	if _, err := f.m.UpdateAppointment(ctx, a.ID, edit); err != nil {
		t.Errorf("saving unchanged details: %v", err)
	}
	// An appointment may move within its own time.
	edit.ScheduledAt = dayAt(2) + "T14:00"
	if _, err := f.m.UpdateAppointment(ctx, a.ID, edit); err != nil {
		t.Errorf("moving into its own old slot: %v", err)
	}
}

func TestUpdateAppointmentRefusals(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.createPatient(validPatient())
	a := f.book(p, at(0, "09:00"))
	f.book(f.createPatient(validPatient()), at(1, "09:00"))
	b := f.book(p, onDay(at(0, "09:00"), dayAt(1)))

	// Onto another patient's provider and time.
	_, err := f.m.UpdateAppointment(ctx, a.ID, at(1, "09:00"))
	wantConflict(t, err, "is already booked")
	// Onto a day the patient already has an appointment.
	_, err = f.m.UpdateAppointment(ctx, a.ID, onDay(at(0, "11:00"), dayAt(1)))
	wantConflict(t, err, "already has an appointment on "+dayAt(1))
	// Not valid at all.
	if _, err := f.m.UpdateAppointment(ctx, a.ID, withLength(at(0, "09:00"), 7)); !errors.Is(err, ErrInvalid) {
		t.Errorf("invalid edit: err = %v, want ErrInvalid", err)
	}
	if _, err := f.m.UpdateAppointment(ctx, 1<<40, at(0, "09:00")); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown appointment: err = %v, want ErrNotFound", err)
	}
	if _, err := f.m.UpdateAppointment(ctx, 1<<40, AppointmentInput{Status: "CANCELLED"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("cancelling an unknown appointment: err = %v, want ErrNotFound", err)
	}

	// None of that changed the appointment.
	got, err := f.m.Appointments(ctx, p.MRN)
	if err != nil || len(got) != 2 || got[1].ID != a.ID || got[1].ScheduledAt != testDay+"T09:00" || got[0].ID != b.ID {
		t.Errorf("refused edits changed the records: %+v, %v", got, err)
	}
}

// An edit that does not touch the time is not refused for a clash that was there
// already, which can happen when the simulator books beside a console booking.
func TestEditingTheReasonOfAnOverlappedAppointment(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := f.book(f.createPatient(validPatient()), withLength(at(0, "10:00"), 30))
	// Another writer's booking inside it, which the console's own checks would have refused.
	other := f.createPatient(validPatient())
	if _, err := f.db.Exec(`INSERT INTO appointments (patient_id, practice_id, provider, department, scheduled_at, appointment_date, duration_minutes, status)
		VALUES (?, 1, ?, ?, ?, ?, 15, 'SCHEDULED')`, other.ID, sim.Providers()[0].Name, sim.Providers()[0].Department, testDay+" 10:15:00", testDay); err != nil {
		t.Fatal(err)
	}

	edit := withLength(at(0, "10:00"), 30)
	edit.Reason = "Changed the reason only"
	if got, err := f.m.UpdateAppointment(ctx, a.ID, edit); err != nil || got.Reason != edit.Reason {
		t.Errorf("reason-only edit: %+v, %v", got, err)
	}
	// Lengthening it, or moving it, is held to the rules again.
	edit.DurationMinutes = 45
	_, err := f.m.UpdateAppointment(ctx, a.ID, edit)
	wantConflict(t, err, "is already booked")
}

func TestCancelChangesOnlyTheStatus(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.createPatient(validPatient())
	a := f.book(p, at(0, "09:00"))

	// The rest of the input is not looked at: it is neither validated nor written.
	got, err := f.m.UpdateAppointment(ctx, a.ID, AppointmentInput{Status: "cancelled", Provider: sim.Providers()[3].Name, ScheduledAt: "nonsense", DurationMinutes: 99, Reason: "something else"})
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if got.Status != "CANCELLED" || got.Provider != a.Provider || got.ScheduledAt != a.ScheduledAt || got.DurationMinutes != a.DurationMinutes || got.Reason != a.Reason || got.Department != a.Department {
		t.Errorf("cancel changed more than the status:\n was %+v\n now %+v", a, got)
	}
}

func TestOnlyAScheduledAppointmentCanBeChanged(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.createPatient(validPatient())
	cancelled := f.book(p, at(0, "09:00"))
	f.cancel(cancelled.ID)
	_, err := f.m.UpdateAppointment(ctx, cancelled.ID, at(0, "09:00"))
	wantConflict(t, err, "is cancelled, and only a scheduled appointment can be changed")
	_, err = f.m.UpdateAppointment(ctx, cancelled.ID, AppointmentInput{Status: "CANCELLED"})
	wantConflict(t, err, "is cancelled")

	// A patient who has checked in is the visit's business, not the console's.
	in := f.book(f.createPatient(validPatient()), at(1, "09:00"))
	f.setStatus(in.ID, "CHECKED_IN")
	_, err = f.m.UpdateAppointment(ctx, in.ID, at(1, "09:15"))
	wantConflict(t, err, "is checked in")
	_, err = f.m.UpdateAppointment(ctx, in.ID, AppointmentInput{Status: "CANCELLED"})
	wantConflict(t, err, "is checked in")
}

// The simulator checks a patient in with an UPDATE guarded by the status. The
// console holds the row for as long as it works on it, so a check-in that lands
// in between is seen rather than overwritten.
func TestUpdateWaitsForTheRowAndThenSeesWhatChanged(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := f.book(f.createPatient(validPatient()), at(0, "09:00"))

	tx, err := f.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var status string
	if err := tx.QueryRow(`SELECT status FROM appointments WHERE id = ? FOR UPDATE`, a.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.m.UpdateAppointment(ctx, a.ID, AppointmentInput{Status: "CANCELLED"})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the update did not wait for the row: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := tx.Exec(`UPDATE appointments SET status = 'CHECKED_IN' WHERE id = ?`, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	wantConflict(t, <-done, "is checked in")
	if err := f.db.QueryRow(`SELECT status FROM appointments WHERE id = ?`, a.ID).Scan(&status); err != nil || status != "CHECKED_IN" {
		t.Errorf("status = %q, %v; want the check-in left alone", status, err)
	}
}

func TestConcurrentBookingsOfOnePatientDayLeaveOne(t *testing.T) {
	f := newFixture(t)
	p := f.createPatient(validPatient())
	const n = 6
	var (
		mu      sync.Mutex
		ok      int
		refused int
		wg      sync.WaitGroup
	)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.m.CreateAppointment(context.Background(), p.MRN, at(i, "09:00"))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrConflict):
				refused++
			default:
				t.Errorf("CreateAppointment: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok != 1 || refused != n-1 {
		t.Errorf("%d booked and %d refused, want 1 and %d", ok, refused, n-1)
	}
}

// Two requests for overlapping times of one provider, with different starts, which
// no unique key stops: the console's own lock must.
func TestConcurrentOverlappingBookingsLeaveOne(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a, b := f.createPatient(validPatient()), f.createPatient(validPatient())
	for i := range 20 {
		day := weekdayAt(i)
		var (
			mu sync.Mutex
			ok int
			wg sync.WaitGroup
		)
		for _, req := range []struct {
			p  Patient
			in AppointmentInput
		}{
			{a, withLength(onDay(at(0, "09:00"), day), 30)},
			{b, withLength(onDay(at(0, "09:15"), day), 15)},
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := f.m.CreateAppointment(ctx, req.p.MRN, req.in)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					ok++
				case !errors.Is(err, ErrConflict):
					t.Errorf("CreateAppointment: %v", err)
				}
			}()
		}
		wg.Wait()
		if ok != 1 {
			t.Fatalf("day %d: %d of two overlapping bookings were accepted, want 1", i, ok)
		}
	}
}

func TestFakeAppointmentCanBeSavedAsIs(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.createPatient(validPatient())
	// The patient already has a day taken, which a fake booking must avoid.
	taken := weekdayFrom(time.Now().UTC().AddDate(0, 0, 3))
	in := at(0, "09:00")
	in.ScheduledAt = taken + "T09:00"
	f.book(p, in)

	for range 30 {
		fake, err := f.m.FakeAppointment(ctx, p.MRN)
		if err != nil {
			t.Fatalf("FakeAppointment: %v", err)
		}
		if strings.HasPrefix(fake.ScheduledAt, taken) {
			t.Fatalf("fake appointment %+v is on a day the patient is booked", fake)
		}
		b, err := fake.clean()
		if err != nil {
			t.Fatalf("fake appointment %+v is not valid: %v", fake, err)
		}
		if err := f.m.checkWindow(b.start); err != nil {
			t.Fatalf("fake appointment %+v is outside the booking window: %v", fake, err)
		}
	}
	// Saved as it is, one is accepted.
	fake, err := f.m.FakeAppointment(ctx, p.MRN)
	if err != nil {
		t.Fatal(err)
	}
	f.book(p, fake)

	if _, err := f.m.FakeAppointment(ctx, "MC000000000"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown patient: err = %v, want ErrNotFound", err)
	}
}

// A start held by a cancelled appointment is one the schema would refuse, so the
// check that FakeAppointment offers slots through must refuse it too.
func TestCheckSlotRefusesAStartACancelledAppointmentHolds(t *testing.T) {
	f := newFixture(t)
	p := f.createPatient(validPatient())
	prov := sim.Providers()[0]
	day := weekdayFrom(time.Now().UTC().AddDate(0, 0, 1))
	held := day + " 09:00:00"
	if _, err := f.db.Exec(`INSERT INTO appointments (patient_id, practice_id, provider, department, scheduled_at, appointment_date, duration_minutes, status)
		VALUES (?, ?, ?, ?, ?, ?, 15, 'CANCELLED')`, f.createPatient(validPatient()).ID, prov.PracticeID, prov.Name, prov.Department, held, day); err != nil {
		t.Fatal(err)
	}
	b := booking{provider: prov.Name, department: prov.Department, duration: 15 * time.Minute}
	b.start, _ = time.Parse(time.DateTime, held)
	err := checkSlot(context.Background(), f.db, p.ID, b, existing{})
	wantConflict(t, err, "still holds that start time")
}

// The appointment is at the practice of its provider, which the console adds first if the
// simulator has not yet, and a change of provider moves it. The patient the console registers
// belongs to the first practice. A cancellation sets the confirmation as the simulator's does.
func TestAppointmentsFollowTheirProvidersPractice(t *testing.T) {
	f := newFixture(t)
	p := f.createPatient(validPatient())
	last := sim.Providers()[len(sim.Providers())-1]
	if last.PracticeID == sim.DefaultPracticeID {
		t.Fatalf("the last provider, %+v, should be at another practice", last)
	}
	// As on a task where nothing but the console has written yet.
	if _, err := f.db.Exec(`DELETE FROM practices WHERE id = ? AND NOT EXISTS (SELECT 1 FROM appointments WHERE practice_id = ?)`, last.PracticeID, last.PracticeID); err != nil {
		t.Fatal(err)
	}

	practiceOf := func(table string, id int64) (n int64) {
		t.Helper()
		if err := f.db.QueryRow(`SELECT practice_id FROM `+table+` WHERE id = ?`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if got := practiceOf("patients", p.ID); got != sim.DefaultPracticeID {
		t.Errorf("the registered patient is at practice %d, want the default %d", got, sim.DefaultPracticeID)
	}

	in := at(0, "09:00")
	in.Provider = last.Name
	a := f.book(p, in)
	if got := practiceOf("appointments", a.ID); got != last.PracticeID {
		t.Fatalf("the appointment is at practice %d, its provider's is %d", got, last.PracticeID)
	}
	var typ, conf string
	if err := f.db.QueryRow(`SELECT appointment_type, confirmation_status FROM appointments WHERE id = ?`, a.ID).Scan(&typ, &conf); err != nil {
		t.Fatal(err)
	}
	if typ != sim.TypeFollowUp || conf != sim.ConfirmationPending {
		t.Errorf("a console booking is %s %s, want FOLLOW_UP PENDING", typ, conf)
	}

	edit := in
	edit.Provider = sim.Providers()[0].Name
	if _, err := f.m.UpdateAppointment(context.Background(), a.ID, edit); err != nil {
		t.Fatal(err)
	}
	if got := practiceOf("appointments", a.ID); got != sim.Providers()[0].PracticeID {
		t.Errorf("after the change of provider the appointment is at practice %d", got)
	}

	f.cancel(a.ID)
	if err := f.db.QueryRow(`SELECT confirmation_status FROM appointments WHERE id = ?`, a.ID).Scan(&conf); err != nil {
		t.Fatal(err)
	}
	if conf != sim.ConfirmationCancelledByPatient {
		t.Errorf("a console cancellation set the confirmation to %s, want the simulator's CANCELLED_BY_PATIENT", conf)
	}
}

// A reminder and an answer belong to the start and the provider they were sent for. A
// change of either starts the appointment again; any other edit leaves them.
func TestRescheduleResetsReminderAndConfirmation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p := f.createPatient(validPatient())
	a := f.book(p, at(0, "09:00"))

	state := func() (conf string, remind, confirmed sql.NullTime) {
		t.Helper()
		if err := f.db.QueryRow(`SELECT confirmation_status, reminder_sent_at, confirmed_at FROM appointments WHERE id = ?`, a.ID).
			Scan(&conf, &remind, &confirmed); err != nil {
			t.Fatal(err)
		}
		return
	}
	answered := func() {
		t.Helper()
		if _, err := f.db.Exec(`UPDATE appointments SET reminder_sent_at = '2041-01-01 08:00:00', confirmation_status = 'CONFIRMED', confirmed_at = '2041-01-01 09:00:00' WHERE id = ?`, a.ID); err != nil {
			t.Fatal(err)
		}
	}

	// The reason is not part of what was confirmed.
	answered()
	edit := at(0, "09:00")
	edit.Reason = "Something else"
	if _, err := f.m.UpdateAppointment(ctx, a.ID, edit); err != nil {
		t.Fatal(err)
	}
	if conf, remind, confirmed := state(); conf != sim.ConfirmationConfirmed || !remind.Valid || !confirmed.Valid {
		t.Fatalf("a new reason reset the confirmation: %s %v %v", conf, remind, confirmed)
	}

	// A new start does.
	if _, err := f.m.UpdateAppointment(ctx, a.ID, at(0, "10:00")); err != nil {
		t.Fatal(err)
	}
	if conf, remind, confirmed := state(); conf != sim.ConfirmationPending || remind.Valid || confirmed.Valid {
		t.Fatalf("a new start left %s %v %v", conf, remind, confirmed)
	}

	// So does a new provider.
	answered()
	if _, err := f.m.UpdateAppointment(ctx, a.ID, at(1, "10:00")); err != nil {
		t.Fatal(err)
	}
	if conf, remind, confirmed := state(); conf != sim.ConfirmationPending || remind.Valid || confirmed.Valid {
		t.Fatalf("a new provider left %s %v %v", conf, remind, confirmed)
	}
}
