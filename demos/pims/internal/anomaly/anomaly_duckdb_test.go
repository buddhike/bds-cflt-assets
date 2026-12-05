package anomaly

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"pims/internal/history"
	"pims/internal/query"
	"pims/internal/sim"
)

// These tests run the check's SQL in a real DuckDB, on a history made by the generator, so the SQL,
// the baseline's shape and the generator agree. They need the DuckDB CLI: PIMS_TEST_DUCKDB names the
// binary (the version docker/Dockerfile pins), or one called duckdb is on the PATH. They skip without.
func duckdbBinary(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("PIMS_TEST_DUCKDB"); p != "" {
		return p
	}
	if p, err := exec.LookPath("duckdb"); err == nil {
		return p
	}
	t.Skip("set PIMS_TEST_DUCKDB to a DuckDB CLI to run")
	return ""
}

// localExec is query.Execer over the local CLI instead of the container: the runner builds the same
// script, so the rows come back through the same parser the page's check uses.
type localExec struct {
	bin, db string
}

func (e localExec) ExecLimit(ctx context.Context, _ string, stdin io.Reader, _ []string, _ int, _ ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, e.bin, "-batch", "-bail", e.db)
	cmd.Stdin = stdin
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("duckdb: %v: %s", err, errb.String())
	}
	return out.Bytes(), nil
}

// fixtureDirs are removed when the tests are done: a fixture is shared by the tests that use it.
var fixtureDirs []string

func TestMain(m *testing.M) {
	code := m.Run()
	for _, d := range fixtureDirs {
		_ = os.RemoveAll(d)
	}
	os.Exit(code)
}

type fixture struct {
	runner    *query.Runner
	badTue    time.Time // the demo practice's outage Tuesday
	goodTue   time.Time // an ordinary Tuesday after it
	otherBad  []history.BadDay
	demoAvg   float64
	firstDay  time.Time
	practices int
	// dir and typ are where the tables are and the timestamp type they use; pool and practice are the
	// registered patients and their practices, which the scenario's day is booked from.
	dir, typ string
	ex       localExec
	pool     []int64
	practice map[int64]int64
}

var (
	fixOnce sync.Map // timestamp type to *fixture
	fixMu   sync.Mutex
)

func csvFile(t *testing.T, path string, rows [][]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := csv.NewWriter(f)
	_ = w.WriteAll(rows)
	w.Flush()
	if err := f.Close(); err != nil || w.Error() != nil {
		t.Fatal(err, w.Error())
	}
}

func ts(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02 15:04:05")
}

// newFixture loads a year of the generator's history into DuckDB tables whose timestamps are of the
// given type (TIMESTAMP or TIMESTAMPTZ: Tableflow chooses, so the SQL must take both).
func newFixture(t *testing.T, typ string) *fixture {
	t.Helper()
	bin := duckdbBinary(t)
	dir, err := os.MkdirTemp("", "pims-anomaly-")
	if err != nil {
		t.Fatal(err)
	}
	fixtureDirs = append(fixtureDirs, dir)
	g, err := history.New(history.Config{Seed: 20261205, SimStart: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC), Years: 1, TotalPatients: 6000, InitialPatients: 2000})
	if err != nil {
		t.Fatal(err)
	}
	appts := [][]string{}
	pats := [][]string{}
	var pool []int64
	practice := map[int64]int64{}
	for {
		m, ok := g.Next(true)
		if !ok {
			break
		}
		for _, p := range m.Patients {
			pool = append(pool, p.ID)
			practice[p.ID] = p.PracticeID
			pats = append(pats, []string{fmt.Sprint(p.ID), fmt.Sprint(p.PracticeID), p.FirstName, p.LastName, p.Phone})
		}
		for _, a := range m.Appointments {
			appts = append(appts, []string{fmt.Sprint(a.ID), fmt.Sprint(a.PatientID), fmt.Sprint(a.PracticeID), a.Provider, ts(a.ScheduledAt), a.Confirmation, ts(a.ConfirmedAt)})
		}
	}
	csvFile(t, filepath.Join(dir, "appointments.csv"), appts)
	csvFile(t, filepath.Join(dir, "patients.csv"), pats)
	var prs [][]string
	for _, p := range sim.Practices() {
		prs = append(prs, []string{fmt.Sprint(p.ID), p.Name})
	}
	csvFile(t, filepath.Join(dir, "practices.csv"), prs)
	db := filepath.Join(dir, "fixture.db")
	script := fmt.Sprintf(`SET TimeZone = 'UTC';
CREATE TABLE appointments (id BIGINT, patient_id BIGINT, practice_id BIGINT, provider VARCHAR, scheduled_at %[1]s, confirmation_status VARCHAR, confirmed_at %[1]s);
COPY appointments FROM '%[2]s/appointments.csv' (HEADER false, NULLSTR '');
CREATE TABLE patients (id BIGINT, practice_id BIGINT, first_name VARCHAR, last_name VARCHAR, phone VARCHAR);
COPY patients FROM '%[2]s/patients.csv' (HEADER false, NULLSTR '');
CREATE TABLE practices (id BIGINT, name VARCHAR);
COPY practices FROM '%[2]s/practices.csv' (HEADER false);
`, typ, dir)
	ex := localExec{bin, db}
	if out, err := ex.ExecLimit(context.Background(), "", strings.NewReader(script), nil, 0); err != nil {
		t.Fatalf("load the fixture: %v\n%s", err, out)
	}
	r, err := query.New(ex, "duckdb", nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{runner: r, firstDay: g.First(), dir: dir, typ: typ, ex: ex, pool: pool, practice: practice}
	for _, b := range g.BadDays() {
		if b.Kind == "reminder outage" && b.PracticeID == history.DemoPracticeID {
			f.badTue = b.Date
		} else if b.Kind == "reminder outage" {
			f.otherBad = append(f.otherBad, b)
		}
	}
	if f.badTue.IsZero() {
		t.Fatal("no outage on a demo Tuesday in the fixture")
	}
	f.goodTue = f.badTue.AddDate(0, 0, 28)
	return f
}

func fixtures(t *testing.T, typ string) *fixture {
	fixMu.Lock()
	defer fixMu.Unlock()
	if v, ok := fixOnce.Load(typ); ok {
		return v.(*fixture)
	}
	f := newFixture(t, typ)
	fixOnce.Store(typ, f)
	return f
}

// check runs the check for a day as of a time of day.
func (f *fixture) check(t *testing.T, day time.Time, asOf time.Duration) Report {
	t.Helper()
	p := Params{Day: day, AsOf: day.Add(asOf)}
	res, err := f.runner.Run(context.Background(), Render(SQL(p), func(table string) string { return table }))
	if err != nil {
		t.Fatalf("run the check: %v", err)
	}
	rep, err := Parse(res, p)
	if err != nil {
		t.Fatalf("parse the check: %v", err)
	}
	return rep
}

func (r Report) practice(id int64) *Practice {
	for i := range r.Practices {
		if r.Practices[i].ID == id {
			return &r.Practices[i]
		}
	}
	return nil
}

func forBoth(t *testing.T, fn func(t *testing.T, f *fixture)) {
	for _, typ := range []string{"TIMESTAMP", "TIMESTAMPTZ"} {
		t.Run(typ, func(t *testing.T) { fn(t, fixtures(t, typ)) })
	}
}

// On the demo practice's outage Tuesday the check finds the nine o'clock blocks once the batch
// should have been answered, and lists who has not confirmed.
func TestTheOutageTuesdayIsFlaggedOnceTheBatchIsDue(t *testing.T) {
	forBoth(t, func(t *testing.T, f *fixture) {
		// Before the batch nothing is wrong: a normal morning is at 31% too.
		for _, at := range []time.Duration{7*time.Hour + 30*time.Minute, 8 * time.Hour} {
			rep := f.check(t, f.badTue, at)
			for _, p := range rep.Practices {
				if p.Flagged {
					t.Errorf("as of %s: practice %d flagged before the batch could have been answered: %+v", at, p.ID, p.Alert)
				}
			}
		}
		for _, at := range []time.Duration{8*time.Hour + 15*time.Minute, 8*time.Hour + 30*time.Minute} {
			rep := f.check(t, f.badTue, at)
			if rep.Status != "ok" {
				t.Fatalf("status %q: %s", rep.Status, rep.Message)
			}
			demo := rep.practice(history.DemoPracticeID)
			if demo == nil || !demo.Flagged || demo.Alert == nil {
				t.Fatalf("as of %s the demo practice is not flagged: %+v", at, demo)
			}
			a := demo.Alert
			if len(a.Blocks) != 2 || a.Blocks[0].Hour() != 9 || a.Blocks[0].Minute() != 0 || a.Blocks[1].Minute() != 30 {
				t.Errorf("flagged blocks %v, want the 9:00 and 9:30 blocks", a.Blocks)
			}
			if a.Rate < 0.2 || a.Rate > 0.45 || a.Baseline < 0.72 || a.Baseline > 0.82 {
				t.Errorf("rate %.2f against a baseline of %.2f, want about 0.31 against 0.78", a.Rate, a.Baseline)
			}
			if a.Appointments < 20 || a.Unconfirmed != a.Appointments-a.Confirmed || len(a.Patients) != a.Unconfirmed {
				t.Errorf("%d appointments, %d unconfirmed, %d patients listed", a.Appointments, a.Unconfirmed, len(a.Patients))
			}
			for _, p := range a.Patients {
				if p.Name == "" || p.Phone == "" || p.Provider == "" || p.ScheduledAt.Hour() != 9 {
					t.Errorf("patient %+v", p)
				}
			}
			if !strings.HasPrefix(a.Message, "Confirmation rate ") || !strings.Contains(a.Message, "for the 9:00 and 9:30 blocks") {
				t.Errorf("message %q", a.Message)
			}
			if a.Excess < 5 || a.Excess > a.Unconfirmed {
				t.Errorf("excess %d of %d unconfirmed", a.Excess, a.Unconfirmed)
			}
		}
	})
}

// An ordinary Tuesday is never flagged, whatever the time, and the practices that have no failure
// stay unflagged on the outage Tuesday.
func TestOrdinaryMorningsAreNotFlagged(t *testing.T) {
	forBoth(t, func(t *testing.T, f *fixture) {
		for at := 7*time.Hour + 30*time.Minute; at <= 13*time.Hour; at += 10 * time.Minute {
			rep := f.check(t, f.goodTue, at)
			if rep.Flagged != 0 {
				for _, p := range rep.Practices {
					if p.Flagged {
						t.Errorf("an ordinary Tuesday as of %s: practice %d flagged: %+v", at, p.ID, p.Alert)
					}
				}
			}
			if demo := rep.practice(history.DemoPracticeID); demo == nil || demo.Appointments == 0 && at < 15*time.Hour {
				t.Fatalf("as of %s the demo practice has no watched blocks: %+v", at, demo)
			}
		}
		for at := 8 * time.Hour; at <= 12*time.Hour; at += 20 * time.Minute {
			rep := f.check(t, f.badTue, at)
			for _, p := range rep.Practices {
				if p.Flagged && p.ID != history.DemoPracticeID {
					t.Errorf("as of %s practice %d is flagged on the demo practice's outage day", at, p.ID)
				}
			}
		}
	})
}

// With nothing to compare with the query still answers: the blocks are there, with no baseline and no flag.
func TestThinDataStillReturnsRows(t *testing.T) {
	forBoth(t, func(t *testing.T, f *fixture) {
		// The first Tuesday has no prior weeks at all.
		day := f.firstDay
		for day.Weekday() != time.Tuesday {
			day = day.AddDate(0, 0, 1)
		}
		rep := f.check(t, day, 8*time.Hour+15*time.Minute)
		if rep.Status != "ok" || len(rep.Practices) == 0 {
			t.Fatalf("thin data: status %q, %d practices", rep.Status, len(rep.Practices))
		}
		for _, p := range rep.Practices {
			for _, b := range p.Blocks {
				if b.Baseline != nil || b.Flagged {
					t.Fatalf("practice %d block %s has a baseline or a flag with no history: %+v", p.ID, b.Start, b)
				}
			}
		}
		// A day with no appointments at all is "waiting".
		empty := f.check(t, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), 9*time.Hour)
		if empty.Status != "waiting" || len(empty.Practices) != 0 {
			t.Errorf("a day with no rows: %q, %d practices", empty.Status, len(empty.Practices))
		}
	})
}

// The baseline is the shape of the day at that time, not the day's end: as of 08:05 it has not
// reached 78%, and by 08:20 it has.
func TestTheBaselineFollowsTheTimeOfDay(t *testing.T) {
	forBoth(t, func(t *testing.T, f *fixture) {
		at := func(d time.Duration) float64 {
			rep := f.check(t, f.goodTue, d)
			for _, b := range rep.practice(history.DemoPracticeID).Blocks {
				if b.Start.Hour() == 9 && b.Start.Minute() == 0 && b.Baseline != nil {
					return *b.Baseline
				}
			}
			t.Fatalf("as of %s: no baseline for the 09:00 block", d)
			return 0
		}
		if b := at(8 * time.Hour); b < 0.25 || b > 0.4 {
			t.Errorf("baseline as of 08:00 = %.2f, want about 0.31", b)
		}
		if b := at(8*time.Hour + 20*time.Minute); b < 0.72 || b > 0.82 {
			t.Errorf("baseline as of 08:20 = %.2f, want about 0.78", b)
		}
	})
}
