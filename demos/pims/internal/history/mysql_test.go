package history

import (
	"context"
	"database/sql"
	"log/slog"
	"math"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	"pims/internal/schema"
	"pims/internal/sim"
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
	// A decade ago, where no other test has rows.
	cfg := Config{Seed: 17, SimStart: time.Date(2012, 1, 1, 0, 0, 0, 0, time.UTC), Years: 1, TotalPatients: 1500, InitialPatients: 400}
	want, err := Count(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Other tests share this database, and once these rows exist their auto-increment ids follow
	// them. So the test owns the ids its own load writes, which are consecutive from the base, and
	// touches no others.
	owns := map[string]int64{"patients": want.Patients, "appointments": want.Appointments, "visits": want.Visits}
	clean := func() {
		for _, table := range []string{"visits", "appointments", "patients"} {
			if _, err := db.ExecContext(ctx, `DELETE FROM `+table+` WHERE id > ? AND id <= ?`, PatientIDBase, PatientIDBase+owns[table]); err != nil {
				t.Errorf("clean up: %v", err)
			}
		}
	}
	clean()
	t.Cleanup(clean)

	sink := NewMySQL(db)
	count := func(table string) int64 {
		var n int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE id > ? AND id <= ?`, PatientIDBase, PatientIDBase+owns[table]).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Someone using the console while the history loads gets an auto-increment id. It must come after
	// the history's, or INSERT IGNORE would drop the history's row with that id.
	var consoleID int64
	t.Cleanup(func() { _, _ = db.ExecContext(ctx, `DELETE FROM patients WHERE mrn = 'MCHISTTEST1'`) })
	midLoad := func(_ context.Context, months int, _ int64) error {
		if months != 3 || consoleID != 0 {
			return nil
		}
		res, err := db.ExecContext(ctx, `INSERT INTO patients (practice_id, mrn, first_name, last_name, date_of_birth, sex) VALUES (1, 'MCHISTTEST1', 'Console', 'Patient', '1990-01-01', 'F')`)
		if err != nil {
			return err
		}
		consoleID, err = res.LastInsertId()
		return err
	}
	for pass := range 2 {
		pl, err := Run(ctx, Options{Config: cfg, Sink: sink, OnMonth: midLoad})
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
	if got, err := sink.CountRows(ctx, want.Patients, want.Appointments, want.Visits); err != nil || got != (RowCounts{want.Patients, want.Appointments, want.Visits}) {
		t.Errorf("CountRows = %+v (%v), want the plan's rows", got, err)
	}
	if consoleID <= PatientIDBase+want.Patients {
		t.Errorf("a patient written during the load got id %d, inside the history's ids (up to %d)", consoleID, PatientIDBase+want.Patients)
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
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM appointments a JOIN patients p ON p.id = a.patient_id WHERE a.id > ? AND a.id <= ? AND p.practice_id <> a.practice_id`, PatientIDBase, PatientIDBase+owns["appointments"]).Scan(&check); err != nil || check.Int64 != 0 {
		t.Errorf("%d appointments at another practice than their patient's (%v)", check.Int64, err)
	}
}

// TestMySQLSinkGivesUpOnAStatementThatIsStuck holds a table lock from another connection, as a long
// transaction would, and checks that neither a batch nor the ALTER waits for ever.
func TestMySQLSinkGivesUpOnAStatementThatIsStuck(t *testing.T) {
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
	oldS, oldR := StatementTimeout, ReserveTimeout
	StatementTimeout, ReserveTimeout = 500*time.Millisecond, 1*time.Second
	t.Cleanup(func() { StatementTimeout, ReserveTimeout = oldS, oldR })

	holder, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(ctx, `LOCK TABLES patients WRITE`); err != nil {
		t.Fatal(err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			_, _ = holder.ExecContext(ctx, `UNLOCK TABLES`)
			_ = holder.Close()
		}
	}
	t.Cleanup(release)

	sink := NewMySQL(db)
	began := time.Now()
	err = sink.WritePatients(ctx, []Patient{{ID: PatientIDBase + 900001, PracticeID: 1, MRN: "M009000001", FirstName: "A", LastName: "B", DateOfBirth: time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC), Sex: "F"}})
	if err == nil || time.Since(began) > 10*time.Second {
		t.Fatalf("a batch behind a lock: err = %v after %s, want it to give up", err, time.Since(began))
	}
	began = time.Now()
	err = sink.ReserveIDs(ctx, PatientIDBase+2, AppointmentIDBase+2, VisitIDBase+2)
	if err == nil || time.Since(began) > 10*time.Second {
		t.Fatalf("the ALTER behind a lock: err = %v after %s, want it to give up", err, time.Since(began))
	}
	release()
	if err := sink.ReserveIDs(ctx, PatientIDBase+2, AppointmentIDBase+2, VisitIDBase+2); err != nil {
		t.Fatalf("without the lock: %v", err)
	}
}

// TestDemoPracticeBaselineInMySQL measures the demo practice's Tuesday-morning confirmation rate
// the way the page that looks for an abnormal day does, in SQL on the loaded rows, not on the
// generator's own structs: CONFIRMED over the appointments that are not CANCELLED_BY_PATIENT, per
// Tuesday and half hour (09:00 and 09:30, the stored clock being UTC).
func TestDemoPracticeBaselineInMySQL(t *testing.T) {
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
	cfg := Config{Seed: 23, SimStart: time.Date(2013, 1, 1, 0, 0, 0, 0, time.UTC), Years: 2, TotalPatients: 5000, InitialPatients: 1500}
	plan, err := Count(cfg)
	if err != nil {
		t.Fatal(err)
	}
	clean := func() {
		for _, c := range []struct {
			table string
			n     int64
		}{{"visits", plan.Visits}, {"appointments", plan.Appointments}, {"patients", plan.Patients}} {
			if _, err := db.ExecContext(ctx, `DELETE FROM `+c.table+` WHERE id > ? AND id <= ?`, PatientIDBase, PatientIDBase+c.n); err != nil {
				t.Errorf("clean up: %v", err)
			}
		}
	}
	clean()
	t.Cleanup(clean)
	if _, err := Run(ctx, Options{Config: cfg, Sink: NewMySQL(db)}); err != nil {
		t.Fatal(err)
	}

	rows, err := db.QueryContext(ctx, `SELECT DATE_FORMAT(scheduled_at, '%Y-%m-%d'), FLOOR(MINUTE(scheduled_at) / 30), COUNT(*),
		SUM(confirmation_status = 'CONFIRMED') / COUNT(*)
		FROM appointments
		WHERE id > ? AND id <= ? AND practice_id = ? AND DAYOFWEEK(scheduled_at) = 3 AND HOUR(scheduled_at) = 9
		  AND confirmation_status != 'CANCELLED_BY_PATIENT'
		GROUP BY 1, 2`, AppointmentIDBase, AppointmentIDBase+plan.Appointments, DemoPracticeID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type block struct {
		n    int
		rate float64
	}
	byDate := map[string][]block{}
	for rows.Next() {
		var date string
		var half, n int
		var rate float64
		if err := rows.Scan(&date, &half, &n, &rate); err != nil {
			t.Fatal(err)
		}
		byDate[date] = append(byDate[date], block{n, rate})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	bad := map[string]bool{}
	for _, b := range plan.BadDays {
		if b.Kind == kindOutage && b.PracticeID == DemoPracticeID {
			bad[b.Date.Format(time.DateOnly)] = true
		}
	}
	if len(bad) == 0 {
		t.Fatal("the plan has no bad Tuesday for the demo practice")
	}
	var ordinary []float64
	var badSeen, badLow int
	for date, blocks := range byDate {
		for _, b := range blocks {
			if bad[date] {
				if b.n >= 6 { // enough appointments for a rate to mean something
					badSeen++
					if b.rate < 0.5 {
						badLow++
					}
				}
			} else if b.n >= 8 {
				ordinary = append(ordinary, b.rate)
			}
		}
	}
	if badSeen == 0 || badLow != badSeen {
		t.Errorf("the demo practice's bad Tuesday has %d measurable blocks, %d of them below 50%%: want some, all well under 78%%", badSeen, badLow)
	}
	if len(ordinary) < 100 {
		t.Fatalf("only %d measurable ordinary blocks: the baseline is too thin to say anything", len(ordinary))
	}
	sort.Float64s(ordinary)
	if m := ordinary[len(ordinary)/2]; math.Abs(m-DemoConfirmRate) > 0.03 {
		t.Errorf("median ordinary block %.3f, want 0.78", m)
	}
	if ordinary[0] < DemoConfirmRate-0.2 {
		t.Errorf("an ordinary block confirmed %.2f: it should be indistinguishable from the baseline", ordinary[0])
	}

	// The as-of rate, the way the page's check computes it: the share of the day's blocks confirmed
	// by a time of the morning. Before the 08:00 batch it is the reminder of two days before's
	// share, and by 08:20 the day's. The median is over the ordinary days.
	asOf := func(clock string) float64 {
		rows, err := db.QueryContext(ctx, `SELECT DATE_FORMAT(scheduled_at, '%Y-%m-%d'), COUNT(*),
			SUM(confirmation_status = 'CONFIRMED' AND confirmed_at <= TIMESTAMP(DATE(scheduled_at), ?)) / COUNT(*)
			FROM appointments
			WHERE id > ? AND id <= ? AND practice_id = ? AND DAYOFWEEK(scheduled_at) = 3 AND HOUR(scheduled_at) = 9
			  AND confirmation_status != 'CANCELLED_BY_PATIENT'
			GROUP BY DATE(scheduled_at)`, clock, AppointmentIDBase, AppointmentIDBase+plan.Appointments, DemoPracticeID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var rates []float64
		for rows.Next() {
			var date string
			var n int
			var r float64
			if err := rows.Scan(&date, &n, &r); err != nil {
				t.Fatal(err)
			}
			if n >= 10 && !bad[date] {
				rates = append(rates, r)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(rates) < 50 {
			t.Fatalf("%d ordinary Tuesdays measurable at %s", len(rates), clock)
		}
		sort.Float64s(rates)
		return rates[len(rates)/2]
	}
	if r := asOf("08:00:00"); math.Abs(r-sim.DemoPreDayRate) > 0.05 {
		t.Errorf("at 08:00 the median day is %.3f confirmed, want about 0.31", r)
	}
	if r := asOf("08:20:00"); math.Abs(r-DemoConfirmRate) > 0.04 {
		t.Errorf("at 08:20 the median day is %.3f confirmed, want about 0.78", r)
	}
}
