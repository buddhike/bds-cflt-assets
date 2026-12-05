package schema

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

func TestStatementsSplitsSchema(t *testing.T) {
	stmts := Statements()
	if len(stmts) != len(Tables) {
		t.Fatalf("got %d statements, want %d", len(stmts), len(Tables))
	}
	for i, table := range Tables {
		if !strings.HasPrefix(stmts[i], "CREATE TABLE IF NOT EXISTS "+table) {
			t.Errorf("statement %d = %.40q, want CREATE TABLE %s first", i, stmts[i], table)
		}
		for _, col := range []string{"created_at", "updated_at", "PRIMARY KEY"} {
			if !strings.Contains(stmts[i], col) {
				t.Errorf("table %s is missing %s", table, col)
			}
		}
	}
}

func TestDSNIsUTCAndHidesPasswordFromLogs(t *testing.T) {
	c := Conn{Host: "127.0.0.1", Port: 33306, User: "root", Password: "pw"}
	cfg, err := mysql.ParseDSN(c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.ParseTime || cfg.Loc != time.UTC || cfg.DBName != Database {
		t.Fatalf("unexpected DSN config: %+v", cfg)
	}
	if v := c.LogValue().String(); strings.Contains(v, "pw") {
		t.Fatalf("LogValue leaked password: %s", v)
	}
}

// TestInstallAgainstMySQL runs the installer twice against a real MySQL,
// for example one run with `docker run` (see docs/CONTRIBUTING.md), to prove it is idempotent and
// that the same-day rule is enforced. Set PIMS_TEST_MYSQL_ROOT_PASSWORD and
// optionally PIMS_TEST_MYSQL_PORT (default 33306).
func TestInstallAgainstMySQL(t *testing.T) {
	pw := os.Getenv("PIMS_TEST_MYSQL_ROOT_PASSWORD")
	if pw == "" {
		t.Skip("set PIMS_TEST_MYSQL_ROOT_PASSWORD to run")
	}
	port := 33306
	if p := os.Getenv("PIMS_TEST_MYSQL_PORT"); p != "" {
		port, _ = strconv.Atoi(p)
	}
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)
	db, err := Open(ctx, Conn{Host: "127.0.0.1", Port: port, User: "root", Password: pw}, log)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for i := range 2 {
		if err := Install(ctx, db, "dbz-test-password", log); err != nil {
			t.Fatalf("install #%d: %v", i+1, err)
		}
	}

	mrn := fmt.Sprintf("T%d", time.Now().UnixNano()%1e12)
	const practice = 900001
	if _, err := db.ExecContext(ctx, `INSERT INTO practices (id, name, city, timezone, opened_at) VALUES (?, 'Schema Test Practice', 'Testville', 'UTC', '2000-01-01') ON DUPLICATE KEY UPDATE id = id`, practice); err != nil {
		t.Fatal(err)
	}
	res, err := db.ExecContext(ctx, `INSERT INTO patients (practice_id, mrn, first_name, last_name, date_of_birth, sex) VALUES (?, ?, 'Test', 'Patient', '1980-01-01', 'F')`, practice, mrn)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := res.LastInsertId()
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM appointments WHERE patient_id = ?`, pid)
		_, _ = db.ExecContext(ctx, `DELETE FROM patients WHERE id = ?`, pid)
		_, _ = db.ExecContext(ctx, `DELETE FROM practices WHERE id = ?`, practice)
	})

	book := func(at string, provider string) error {
		_, err := db.ExecContext(ctx, `INSERT INTO appointments (patient_id, practice_id, provider, department, scheduled_at, appointment_date, duration_minutes)
			VALUES (?, ?, ?, 'General Practice', ?, DATE(?), 15)`, pid, practice, provider, at, at)
		return err
	}
	if err := book("2030-01-07 09:00:00", "Dr Test A "+mrn); err != nil {
		t.Fatal(err)
	}
	err = book("2030-01-07 14:00:00", "Dr Test B "+mrn)
	var me *mysql.MySQLError
	if !errors.As(err, &me) || me.Number != 1062 {
		t.Fatalf("second same-day appointment: err = %v, want duplicate key (1062)", err)
	}

	var created, updated sql.NullTime
	if err := db.QueryRowContext(ctx, `SELECT created_at, updated_at FROM patients WHERE id = ?`, pid).Scan(&created, &updated); err != nil {
		t.Fatal(err)
	}
	if !created.Valid || time.Since(created.Time).Abs() > time.Minute {
		t.Fatalf("created_at = %v, want close to now in UTC", created.Time)
	}

	var typ, conf string
	var remind, confirmed sql.NullTime
	if err := db.QueryRowContext(ctx, `SELECT appointment_type, confirmation_status, reminder_sent_at, confirmed_at FROM appointments WHERE patient_id = ?`, pid).Scan(&typ, &conf, &remind, &confirmed); err != nil {
		t.Fatal(err)
	}
	if typ != "FOLLOW_UP" || conf != "PENDING" || remind.Valid || confirmed.Valid {
		t.Fatalf("a new appointment is %s %s reminded %v confirmed %v, want FOLLOW_UP PENDING with neither time set", typ, conf, remind, confirmed)
	}
	if _, err := db.ExecContext(ctx, `UPDATE appointments SET confirmation_status = 'MAYBE' WHERE patient_id = ?`, pid); err == nil {
		t.Fatal("a confirmation status outside the list was accepted")
	}
}

// Every column checkCurrent insists on must be one the schema creates, or a fresh
// install would be refused.
func TestNewColumnsAreInTheSchema(t *testing.T) {
	tables := map[string]string{}
	for _, s := range Statements() {
		name := strings.Fields(strings.TrimPrefix(s, "CREATE TABLE IF NOT EXISTS"))[0]
		tables[name] = s
	}
	for _, c := range newColumns {
		table, col, ok := strings.Cut(c, ".")
		if !ok {
			t.Fatalf("%q is not table.column", c)
		}
		def, ok := tables[table]
		if !ok {
			t.Errorf("%s: schema.sql has no table %s", c, table)
			continue
		}
		found := false
		for _, line := range strings.Split(def, "\n") {
			if f := strings.Fields(line); len(f) > 0 && f[0] == col {
				found = true
			}
		}
		if !found {
			t.Errorf("%s is in newColumns but not in schema.sql", c)
		}
	}
}

// TestCheckCurrentAgainstMySQL builds the tables in a scratch database: a fresh one
// is current, and one that lacks a column added later is ErrOutdated, naming it.
func TestCheckCurrentAgainstMySQL(t *testing.T) {
	pw := os.Getenv("PIMS_TEST_MYSQL_ROOT_PASSWORD")
	if pw == "" {
		t.Skip("set PIMS_TEST_MYSQL_ROOT_PASSWORD to run")
	}
	port := 33306
	if p := os.Getenv("PIMS_TEST_MYSQL_PORT"); p != "" {
		port, _ = strconv.Atoi(p)
	}
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)
	admin, err := Open(ctx, Conn{Host: "127.0.0.1", Port: port, User: "root", Password: pw}, log)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	scratch := fmt.Sprintf("pims_outdated_%d", time.Now().UnixNano()%1e12)
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+scratch); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.ExecContext(ctx, "DROP DATABASE "+scratch) })

	cfg, err := mysql.ParseDSN(Conn{Host: "127.0.0.1", Port: port, User: "root", Password: pw}.DSN())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = scratch
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range Statements() {
		if _, err := db.ExecContext(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkCurrent(ctx, db, scratch); err != nil {
		t.Fatalf("a fresh install: %v", err)
	}

	if _, err := db.ExecContext(ctx, "ALTER TABLE appointments DROP COLUMN confirmed_at"); err != nil {
		t.Fatal(err)
	}
	err = checkCurrent(ctx, db, scratch)
	if !errors.Is(err, ErrOutdated) {
		t.Fatalf("without confirmed_at: err = %v, want ErrOutdated", err)
	}
	if !strings.Contains(err.Error(), "appointments.confirmed_at") {
		t.Errorf("the error %q does not name appointments.confirmed_at", err)
	}
	if msg := ErrOutdated.Error(); !strings.Contains(msg, "recreate the local database") || !strings.Contains(msg, "volume") {
		t.Errorf("ErrOutdated tells the operator %q, not what to do", msg)
	}
}
