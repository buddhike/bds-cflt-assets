package sim

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"pims/internal/schema"
)

// TestCheckInRefusesAnAppointmentGivenToAnotherProvider needs a real MySQL, as
// TestMySQLStoreEndToEnd does. The console can change who an appointment is with
// while the simulator still holds the old copy.
func TestCheckInRefusesAnAppointmentGivenToAnotherProvider(t *testing.T) {
	pw := os.Getenv("PIMS_TEST_MYSQL_ROOT_PASSWORD")
	if pw == "" {
		t.Skip("set PIMS_TEST_MYSQL_ROOT_PASSWORD to run")
	}
	port := 33306
	if p := os.Getenv("PIMS_TEST_MYSQL_PORT"); p != "" {
		var err error
		if port, err = strconv.Atoi(p); err != nil {
			t.Fatalf("PIMS_TEST_MYSQL_PORT=%q is not a port", p)
		}
	}
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)
	db, err := schema.Open(ctx, schema.Conn{Host: "127.0.0.1", Port: port, User: "root", Password: pw}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() }) // registered first, so it runs after the cleanup below
	if err := schema.Install(ctx, db, "dbz", log); err != nil {
		t.Fatal(err)
	}
	store := NewMySQLStore(db)
	if _, err := store.EnsurePractice(ctx, practices[0]); err != nil {
		t.Fatal(err)
	}

	pid, err := store.InsertPatient(ctx, Patient{MRN: "TSTCHK" + strconv.FormatInt(time.Now().UnixNano()%1e9, 10), FirstName: "Test", LastName: "Patient", DateOfBirth: time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC), Sex: "F"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, q := range []string{`DELETE FROM visits WHERE patient_id = ?`, `DELETE FROM appointments WHERE patient_id = ?`, `DELETE FROM patients WHERE id = ?`} {
			arg := pid
			if _, err := db.ExecContext(ctx, q, arg); err != nil {
				t.Errorf("clean up: %v", err)
			}
		}
	})
	book := func(day int) Appointment {
		a := Appointment{
			PatientID: pid, Provider: "Dr Amelia Hart", Department: "General Practice", Reason: "Check-up",
			ScheduledAt: time.Date(2040, 1, day, 9, 0, 0, 0, time.UTC), Duration: 15 * time.Minute,
		}
		a.ID, err = store.InsertAppointment(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	visit := func(a Appointment) Visit {
		id := a.ID
		return Visit{PatientID: pid, AppointmentID: &id, Type: VisitScheduled, Provider: a.Provider, Department: a.Department, Reason: a.Reason, CheckIn: a.ScheduledAt}
	}
	count := func(query string, args ...any) (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// As the simulator holds it, the appointment is checked in.
	same := book(2)
	if _, err := store.CheckIn(ctx, visit(same)); err != nil {
		t.Fatalf("CheckIn of an unchanged appointment: %v", err)
	}

	// Someone gives another appointment to another provider; the simulator's copy is stale.
	moved := book(3)
	if _, err := db.ExecContext(ctx, `UPDATE appointments SET provider = 'Dr Rajesh Iyer' WHERE id = ?`, moved.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CheckIn(ctx, visit(moved)); !errors.Is(err, ErrConflict) {
		t.Fatalf("CheckIn of a re-assigned appointment: err = %v, want ErrConflict", err)
	}
	var status string
	if err := db.QueryRowContext(ctx, `SELECT status FROM appointments WHERE id = ?`, moved.ID).Scan(&status); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if status != StatusScheduled {
		t.Errorf("the refused appointment is %s, want it left SCHEDULED", status)
	}
	if n := count(`SELECT COUNT(*) FROM visits WHERE appointment_id = ?`, moved.ID); n != 0 {
		t.Errorf("%d visits for the refused appointment: the check-in's visit was not rolled back", n)
	}
}

// openTestDB opens the shared test database with the schema installed, or skips the test.
func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	pw := os.Getenv("PIMS_TEST_MYSQL_ROOT_PASSWORD")
	if pw == "" {
		t.Skip("set PIMS_TEST_MYSQL_ROOT_PASSWORD to run")
	}
	port := 33306
	if p := os.Getenv("PIMS_TEST_MYSQL_PORT"); p != "" {
		var err error
		if port, err = strconv.Atoi(p); err != nil {
			t.Fatalf("PIMS_TEST_MYSQL_PORT=%q is not a port", p)
		}
	}
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)
	db, err := schema.Open(ctx, schema.Conn{Host: "127.0.0.1", Port: port, User: "root", Password: pw}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := schema.Install(ctx, db, "dbz", log); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestPracticesAndConfirmationAgainstMySQL writes a practice, a patient and appointments
// through the store and reads them back through Load, as a resumed run does.
func TestPracticesAndConfirmationAgainstMySQL(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	store := NewMySQLStore(db)
	prac := practices[4]

	// A practice goes in once and a second try changes nothing.
	if _, err := db.ExecContext(ctx, `DELETE FROM practices WHERE id = ? AND NOT EXISTS (SELECT 1 FROM patients WHERE practice_id = ?)`, prac.ID, prac.ID); err != nil {
		t.Fatal(err)
	}
	if created, err := store.EnsurePractice(ctx, prac); err != nil {
		t.Fatal(err)
	} else if !created {
		// it was kept by another test's patient: that is fine, but then nothing is created.
		t.Log("the practice was already there")
	}
	if created, err := store.EnsurePractice(ctx, prac); err != nil || created {
		t.Fatalf("second EnsurePractice = %v, %v, want false", created, err)
	}

	mrn := "TSTPRC" + strconv.FormatInt(time.Now().UnixNano()%1e9, 10)
	pid, err := store.InsertPatient(ctx, Patient{PracticeID: prac.ID, MRN: mrn, FirstName: "Test", LastName: "Patient", DateOfBirth: time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC), Sex: "F"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, q := range []string{`DELETE FROM appointments WHERE patient_id = ?`, `DELETE FROM patients WHERE id = ?`} {
			if _, err := db.ExecContext(ctx, q, pid); err != nil {
				t.Errorf("clean up: %v", err)
			}
		}
	})
	prov := providersAt[prac.ID][0]
	book := func(day int, typ string) Appointment {
		a := Appointment{
			PatientID: pid, PracticeID: prac.ID, Provider: prov.Name, Department: prov.Department, Reason: "Check-up", Type: typ,
			ScheduledAt: time.Date(2041, 2, day, 9, 0, 0, 0, time.UTC), Duration: 15 * time.Minute,
		}
		if a.ID, err = store.InsertAppointment(ctx, a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	a, b, c := book(3, TypeTelehealth), book(4, TypeUrgent), book(5, TypeAnnual)
	row := func(id int64) (typ, conf string, remind, confirmed sql.NullTime, status string) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT appointment_type, confirmation_status, reminder_sent_at, confirmed_at, status FROM appointments WHERE id = ?`, id).
			Scan(&typ, &conf, &remind, &confirmed, &status); err != nil {
			t.Fatal(err)
		}
		return
	}
	if typ, conf, remind, confirmed, _ := row(a.ID); typ != TypeTelehealth || conf != ConfirmationPending || remind.Valid || confirmed.Valid {
		t.Fatalf("a new appointment: %s %s %v %v", typ, conf, remind, confirmed)
	}

	// The times are the ones given, on the simulator's clock, not the time of the write.
	remindedAt := time.Date(2041, 2, 1, 8, 30, 0, 0, time.UTC)
	confirmedAt := time.Date(2041, 2, 1, 10, 0, 0, 0, time.UTC)
	if err := store.SendReminder(ctx, a.ID, a.ScheduledAt, remindedAt); err != nil {
		t.Fatal(err)
	}
	if err := store.SendReminder(ctx, a.ID, a.ScheduledAt, remindedAt); !errors.Is(err, ErrConflict) {
		t.Fatalf("a second reminder: %v, want ErrConflict", err)
	}
	if err := store.ConfirmAppointment(ctx, a.ID, a.ScheduledAt, confirmedAt); err != nil {
		t.Fatal(err)
	}
	if err := store.ConfirmAppointment(ctx, a.ID, a.ScheduledAt, confirmedAt); !errors.Is(err, ErrConflict) {
		t.Fatalf("confirming twice: %v, want ErrConflict", err)
	}
	if _, conf, remind, confirmed, _ := row(a.ID); conf != ConfirmationConfirmed || !remind.Time.Equal(remindedAt) || !confirmed.Time.Equal(confirmedAt) {
		t.Fatalf("after confirming: %s reminded %v confirmed %v", conf, remind, confirmed)
	}

	// A copy of an appointment that has since moved is stale: it is refused, and nothing is
	// written. The row is c's, moved by someone else (the console) to another start.
	moved := c.ScheduledAt.Add(30 * time.Minute)
	if _, err := db.ExecContext(ctx, `UPDATE appointments SET scheduled_at = ? WHERE id = ?`, moved, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.SendReminder(ctx, c.ID, c.ScheduledAt, remindedAt); !errors.Is(err, ErrConflict) {
		t.Fatalf("a reminder for a stale start: %v, want ErrConflict", err)
	}
	if err := store.ConfirmAppointment(ctx, c.ID, c.ScheduledAt, confirmedAt); !errors.Is(err, ErrConflict) {
		t.Fatalf("confirming a stale start: %v, want ErrConflict", err)
	}
	if _, conf, remind, _, _ := row(c.ID); conf != ConfirmationPending || remind.Valid {
		t.Fatalf("a stale copy wrote %s %v", conf, remind)
	}
	if err := store.SendReminder(ctx, c.ID, moved, remindedAt); err != nil {
		t.Fatalf("a reminder for the current start: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE appointments SET reminder_sent_at = NULL WHERE id = ?`, c.ID); err != nil {
		t.Fatal(err)
	}

	// A patient's cancellation sets both; it does not reach one that is no longer scheduled.
	if err := store.CancelAppointment(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, conf, _, _, status := row(b.ID); conf != ConfirmationCancelledByPatient || status != StatusCancelled {
		t.Fatalf("after a cancellation: %s %s", conf, status)
	}
	if err := store.CancelAppointment(ctx, b.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("cancelling twice: %v, want ErrConflict", err)
	}
	if err := store.SendReminder(ctx, b.ID, b.ScheduledAt, remindedAt); !errors.Is(err, ErrConflict) {
		t.Fatalf("a reminder for a cancelled appointment: %v, want ErrConflict", err)
	}
	if err := store.ConfirmAppointment(ctx, b.ID, b.ScheduledAt, confirmedAt); !errors.Is(err, ErrConflict) {
		t.Fatalf("confirming a cancelled appointment: %v, want ErrConflict", err)
	}
	// A no-show keeps the confirmation it had.
	if err := store.SetAppointmentStatus(ctx, c.ID, StatusNoShow); err != nil {
		t.Fatal(err)
	}
	if _, conf, _, _, _ := row(c.ID); conf != ConfirmationPending {
		t.Errorf("a no-show is %s, want PENDING", conf)
	}

	snap, err := store.Load(ctx, time.Date(2041, 2, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if snap.PatientPractices[pid] != prac.ID || !slices.Contains(snap.Practices, prac.ID) {
		t.Errorf("Load: patient at practice %d, practices %v", snap.PatientPractices[pid], snap.Practices)
	}
	var found *Appointment
	for i := range snap.Booked {
		if snap.Booked[i].ID == a.ID {
			found = &snap.Booked[i]
		}
	}
	if found == nil || found.PracticeID != prac.ID || found.Type != TypeTelehealth || found.Confirmation != ConfirmationConfirmed ||
		!found.ReminderSentAt.Equal(remindedAt) || !found.ConfirmedAt.Equal(confirmedAt) {
		t.Errorf("Load: appointment %+v", found)
	}
}

// TestScenarioPlaysOnMySQL needs a real MySQL. It plays the "Normal day?" scenario through the real
// store and reads the day back in SQL, as the page's check reads it from Iceberg: as of 07:30 the demo
// practice's nine o'clock block is at its first share, and once the 08:00 batch has been answered it
// is at 78%. With the failure on it stays where it was.
func TestScenarioPlaysOnMySQL(t *testing.T) {
	pw := os.Getenv("PIMS_TEST_MYSQL_ROOT_PASSWORD")
	if pw == "" {
		t.Skip("set PIMS_TEST_MYSQL_ROOT_PASSWORD to run")
	}
	port := 33306
	if p := os.Getenv("PIMS_TEST_MYSQL_PORT"); p != "" {
		var err error
		if port, err = strconv.Atoi(p); err != nil {
			t.Fatalf("PIMS_TEST_MYSQL_PORT=%q is not a port", p)
		}
	}
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)
	db, err := schema.Open(ctx, schema.Conn{Host: "127.0.0.1", Port: port, User: "root", Password: pw}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := schema.Install(ctx, db, "dbz", log); err != nil {
		t.Fatal(err)
	}
	store := NewMySQLStore(db)
	for _, pr := range practices {
		if _, err := store.EnsurePractice(ctx, pr); err != nil {
			t.Fatal(err)
		}
	}
	// A Tuesday far from every other test's rows.
	day := time.Date(2041, 3, 5, 0, 0, 0, 0, time.UTC)
	if day.Weekday() != time.Tuesday {
		t.Fatalf("%s is a %s", day, day.Weekday())
	}
	clean := func() {
		if _, err := db.ExecContext(ctx, `DELETE FROM appointments WHERE appointment_date = ?`, day.Format(time.DateOnly)); err != nil {
			t.Errorf("clean up appointments: %v", err)
		}
	}
	clean()
	t.Cleanup(func() {
		clean()
		if _, err := db.ExecContext(ctx, `DELETE FROM patients WHERE mrn LIKE 'SCN%'`); err != nil {
			t.Errorf("clean up patients: %v", err)
		}
	})
	stamp := time.Now().UnixNano() % 1e9
	for _, pr := range practices {
		n := 60
		if pr.ID == DefaultPracticeID {
			n = 200
		}
		for i := range n {
			_, err := store.InsertPatient(ctx, Patient{PracticeID: pr.ID, MRN: "SCN" + strconv.FormatInt(stamp%1e5, 10) + strconv.FormatInt(pr.ID, 10) + strconv.Itoa(i),
				FirstName: "Scn", LastName: "Patient", DateOfBirth: time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC), Sex: "F"})
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	asOf := func(clock string, block string) (n, confirmed int) {
		t.Helper()
		err := db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(confirmation_status = 'CONFIRMED' AND confirmed_at <= TIMESTAMP(appointment_date, ?)), 0)
			FROM appointments WHERE appointment_date = ? AND practice_id = ? AND scheduled_at >= TIMESTAMP(appointment_date, ?) AND scheduled_at < TIMESTAMP(appointment_date, ?) + INTERVAL 30 MINUTE`,
			clock, day.Format(time.DateOnly), DefaultPracticeID, block, block).Scan(&n, &confirmed)
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, fail := range []bool{false, true} {
		clean()
		w := &wallClock{t: time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)}
		r, err := StartScenario(ctx, store, log, ScenarioConfig{Day: day, Fail: fail, Seed: 5, Now: w.now, Tick: time.Millisecond, Speed: MaxScenarioSpeed})
		if err != nil {
			t.Fatal(err)
		}
		// The 09:00 block has 14 appointments, 4 of them confirmed before the day, with reminders two days before.
		if n, c := asOf("07:30:00", "09:00:00"); n != 14 || c != 4 {
			t.Fatalf("fail=%v at 07:30 the block is %d of %d confirmed, want 4 of 14", fail, c, n)
		}
		var noReminder int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM appointments WHERE appointment_date = ? AND (reminder_sent_at IS NULL OR reminder_sent_at >= ?)`, day.Format(time.DateOnly), day).Scan(&noReminder); err != nil || noReminder != 0 {
			t.Fatalf("%d appointments with no reminder from before the day (%v)", noReminder, err)
		}
		playTo(t, r, w, 8*time.Hour+40*time.Minute)
		r.Stop()
		n, c := asOf("08:40:00", "09:00:00")
		switch {
		case fail && c != 4, !fail && (c < 10 || c > 11):
			t.Errorf("fail=%v: at 08:40 the 09:00 block is %d of %d confirmed", fail, c, n)
		}
		var resent int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM appointments WHERE appointment_date = ? AND practice_id = ? AND reminder_sent_at >= ?`, day.Format(time.DateOnly), DefaultPracticeID, day).Scan(&resent); err != nil {
			t.Fatal(err)
		}
		if fail && resent != 0 || !fail && resent == 0 {
			t.Errorf("fail=%v: %d demo reminders sent on the day", fail, resent)
		}
		// Everything written has the scenario's clock: nothing is from the wall clock of 2026.
		var wallTimes int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM appointments WHERE appointment_date = ? AND (YEAR(confirmed_at) = 2026 OR YEAR(reminder_sent_at) = 2026)`, day.Format(time.DateOnly)).Scan(&wallTimes); err != nil || wallTimes != 0 {
			t.Fatalf("%d times from the wall clock (%v)", wallTimes, err)
		}
		// The second pass books the day again, on a clean day, and ResendReminder only touches a pending one.
		if err := store.ResendReminder(ctx, 1<<40, day, day); !errors.Is(err, ErrConflict) {
			t.Errorf("ResendReminder of nothing: %v, want ErrConflict", err)
		}
	}
}
