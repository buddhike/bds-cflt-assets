package sim

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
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
