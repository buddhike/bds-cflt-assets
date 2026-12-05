package history

import (
	"context"
	"database/sql"
	"log/slog"
	"os"
	"strconv"
	"testing"
	"time"

	"pims/internal/schema"
)

// TestMySQLSinkWritesTheWholeHistoryOnceAndOnlyOnce needs a real MySQL, as the other opt-in tests do
// (PIMS_TEST_MYSQL_ROOT_PASSWORD, PIMS_TEST_MYSQL_PORT). INSERT IGNORE turns a foreign key failure
// or a clash on a unique key into a warning, so the test counts the rows: all of them must be there,
// and a second load must add none.
func TestMySQLSinkWritesTheWholeHistoryOnceAndOnlyOnce(t *testing.T) {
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
	clean := func() {
		for _, q := range []string{
			`DELETE FROM visits WHERE id > ?`, `DELETE FROM appointments WHERE id > ?`, `DELETE FROM patients WHERE id > ?`,
		} {
			if _, err := db.ExecContext(ctx, q, PatientIDBase); err != nil {
				t.Errorf("clean up: %v", err)
			}
		}
	}
	clean()
	t.Cleanup(clean)

	// A decade ago, where no other test has rows.
	cfg := Config{Seed: 17, SimStart: time.Date(2012, 1, 1, 0, 0, 0, 0, time.UTC), Years: 1, TotalPatients: 1500, InitialPatients: 400}
	sink := NewMySQL(db)
	count := func(table string) int64 {
		var n int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE id > ?`, PatientIDBase).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for pass := range 2 {
		pl, err := Run(ctx, Options{Config: cfg, Sink: sink})
		if err != nil {
			t.Fatalf("load %d: %v", pass+1, err)
		}
		if got := count("patients"); got != pl.Patients {
			t.Errorf("load %d: %d patients, want %d", pass+1, got, pl.Patients)
		}
		if got := count("appointments"); got != pl.Appointments {
			t.Errorf("load %d: %d appointments, want %d", pass+1, got, pl.Appointments)
		}
		if got := count("visits"); got != pl.Visits {
			t.Errorf("load %d: %d visits, want %d", pass+1, got, pl.Visits)
		}
	}
	var n int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM practices`).Scan(&n); err != nil || n < 8 {
		t.Errorf("%d practices (%v), want the roster", n, err)
	}
	earliest, err := sink.Earliest(ctx)
	if err != nil || earliest.IsZero() {
		t.Fatalf("earliest = %s, %v", earliest, err)
	}
	var check sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM appointments a JOIN patients p ON p.id = a.patient_id WHERE a.id > ? AND p.practice_id <> a.practice_id`, PatientIDBase).Scan(&check); err != nil || check.Int64 != 0 {
		t.Errorf("%d appointments at another practice than their patient's (%v)", check.Int64, err)
	}
}
