package anomaly

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pims/internal/history"
	"pims/internal/sim"
)

// These tests play the scenario's own Tuesday (sim.StartScenario, on a fake store that keeps what it is
// told to write) and run the check's SQL over it, against the generator's history as the baseline. They
// are what says that the day the page plays is a day the page's check reads the way it should: with the
// failure the demo practice's 9:00 and 9:30 blocks flag, soon after 08:00; without it nothing flags at any
// time. They need the DuckDB CLI like the rest of this package (PIMS_TEST_DUCKDB).

// scenarioStore is the scenario's Store: patients from the history, and what the day writes kept.
type scenarioStore struct {
	sim.Store // nil: the scenario calls only what is below
	pool      []int64
	practice  map[int64]int64

	mu    sync.Mutex
	next  int64
	appts map[int64]*sim.Appointment
	order []int64
}

func (s *scenarioStore) Load(context.Context, time.Time) (sim.Snapshot, error) {
	return sim.Snapshot{Patients: s.pool, PatientPractices: s.practice}, nil
}

func (s *scenarioStore) EnsurePractice(context.Context, sim.Practice) (bool, error) {
	return false, nil
}

func (s *scenarioStore) InsertAppointment(_ context.Context, a sim.Appointment) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	a.ID = s.next
	a.Confirmation = sim.ConfirmationPending
	s.appts[a.ID] = &a
	s.order = append(s.order, a.ID)
	return a.ID, nil
}

func (s *scenarioStore) SendReminder(_ context.Context, id int64, _ time.Time, at time.Time) error {
	return s.resend(id, at)
}

func (s *scenarioStore) ResendReminder(_ context.Context, id int64, _ time.Time, at time.Time) error {
	return s.resend(id, at)
}

func (s *scenarioStore) resend(id int64, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appts[id].ReminderSentAt = at
	return nil
}

func (s *scenarioStore) ConfirmAppointment(_ context.Context, id int64, scheduledAt, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.appts[id]
	if a == nil || a.Confirmation != sim.ConfirmationPending || !a.ScheduledAt.Equal(scheduledAt) {
		return sim.ErrConflict
	}
	a.Confirmation, a.ConfirmedAt = sim.ConfirmationConfirmed, at
	return nil
}

// playedDay plays the scenario's Tuesday from the start to the end of the day and loads what it wrote into a
// table of its own next to the fixture's, returning that table's name.
func (f *fixture) playedDay(t *testing.T, seed uint64, fail bool) (day time.Time, table string) {
	t.Helper()
	store := &scenarioStore{pool: f.pool, practice: f.practice, appts: map[int64]*sim.Appointment{}}
	var wall struct {
		sync.Mutex
		t time.Time
	}
	wall.t = time.Date(2030, 1, 1, 10, 0, 0, 0, time.UTC) // nothing like the scenario's clock
	now := func() time.Time { wall.Lock(); defer wall.Unlock(); return wall.t }
	day = time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC) // the first Tuesday after the history
	run, err := sim.StartScenario(context.Background(), store, slog.New(slog.DiscardHandler), sim.ScenarioConfig{
		Day: day, Fail: fail, Speed: sim.MaxScenarioSpeed, Seed: seed, Now: now, Tick: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("start the scenario: %v", err)
	}
	t.Cleanup(run.Stop)
	wall.Lock()
	wall.t = wall.t.Add(30 * time.Minute) // 15 hours of the scenario's clock: past the end of the day
	wall.Unlock()
	select {
	case <-run.Done():
	case <-time.After(60 * time.Second):
		t.Fatal("the scenario did not play the day")
	}
	if st := run.Stats(); st.Errors != 0 || st.Conflicts != 0 || st.DemoAppointments == 0 {
		t.Fatalf("the day: %+v", st)
	}
	var rows [][]string
	for _, id := range store.order {
		a := store.appts[id]
		rows = append(rows, []string{fmt.Sprint(a.ID), fmt.Sprint(a.PatientID), fmt.Sprint(a.PracticeID), a.Provider, ts(a.ScheduledAt), a.Confirmation, ts(a.ConfirmedAt)})
	}
	table = fmt.Sprintf("scn_%d_%t_%d", seed, fail, playedDays.Add(1)) // the fixture is shared: a table per day played
	file := filepath.Join(f.dir, table+".csv")
	csvFile(t, file, rows)
	script := fmt.Sprintf(`SET TimeZone = 'UTC';
CREATE TABLE %[1]s (id BIGINT, patient_id BIGINT, practice_id BIGINT, provider VARCHAR, scheduled_at %[2]s, confirmation_status VARCHAR, confirmed_at %[2]s);
COPY %[1]s FROM '%[3]s' (HEADER false, NULLSTR '');
`, table, f.typ, file)
	if out, err := f.ex.ExecLimit(context.Background(), "", strings.NewReader(script), nil, 0); err != nil {
		t.Fatalf("load the day: %v\n%s", err, out)
	}
	return day, table
}

// checkDay runs the check over the history and a played day.
func (f *fixture) checkDay(t *testing.T, day time.Time, table string, asOf time.Duration) Report {
	t.Helper()
	p := Params{Day: day, AsOf: day.Add(asOf)}
	sql := Render(SQL(p), func(name string) string {
		if name == "appointments" {
			return "(SELECT * FROM appointments UNION ALL SELECT * FROM " + table + ")"
		}
		return name
	})
	res, err := f.runner.Run(context.Background(), sql)
	if err != nil {
		t.Fatalf("run the check: %v", err)
	}
	rep, err := Parse(res, p)
	if err != nil {
		t.Fatalf("parse the check: %v", err)
	}
	return rep
}

// asOfTimes are the times the check is run at: every ten minutes from the start of the clock to one o'clock,
// and every minute around the batch, where the first flag has to come.
func asOfTimes() []time.Duration {
	var out []time.Duration
	for at := sim.ScenarioStartClock; at <= 13*time.Hour; at += 10 * time.Minute {
		out = append(out, at)
	}
	for at := 7*time.Hour + 55*time.Minute; at <= 8*time.Hour+15*time.Minute; at += time.Minute {
		out = append(out, at)
	}
	return out
}

// playedDays numbers the tables of the days played into a fixture.
var playedDays atomic.Int64

var scenarioSeeds = []uint64{1, 2, 3, 4, 5, 20261205}

// With the failure the demo practice's batch never goes: its 9:00 and 9:30 blocks flag soon after 08:00 (as
// of), and nothing else does, whatever the seed.
func TestTheScenarioDayWithTheFailureFlagsTheDemoPractice(t *testing.T) {
	forBoth(t, func(t *testing.T, f *fixture) {
		for _, seed := range scenarioSeeds {
			day, table := f.playedDay(t, seed, true)
			var first time.Duration
			for _, at := range asOfTimes() {
				rep := f.checkDay(t, day, table, at)
				if rep.Status != "ok" {
					t.Fatalf("seed %d as of %s: %q %s", seed, at, rep.Status, rep.Message)
				}
				for _, p := range rep.Practices {
					if p.Flagged && p.ID != history.DemoPracticeID {
						t.Errorf("seed %d as of %s: practice %d flagged on the demo practice's failure: %+v", seed, at, p.ID, p.Alert)
					}
				}
				if demo := rep.practice(history.DemoPracticeID); demo != nil && demo.Flagged && (first == 0 || at < first) {
					first = at
				}
			}
			if first < 8*time.Hour || first > 8*time.Hour+10*time.Minute {
				t.Errorf("seed %d: the first flag is as of %s, want between 08:00 and 08:10", seed, first)
			}
			for _, at := range []time.Duration{8*time.Hour + 15*time.Minute, 8*time.Hour + 30*time.Minute} {
				rep := f.checkDay(t, day, table, at)
				demo := rep.practice(history.DemoPracticeID)
				if demo == nil || !demo.Flagged || demo.Alert == nil || len(demo.Alert.Blocks) != 2 ||
					demo.Alert.Blocks[0].Hour() != 9 || demo.Alert.Blocks[0].Minute() != 0 || demo.Alert.Blocks[1].Minute() != 30 {
					t.Fatalf("seed %d as of %s: the 9:00 and 9:30 blocks are not the ones flagged: %+v", seed, at, demo)
				}
				a := demo.Alert
				if a.Rate > 0.4 || a.Baseline < 0.7 || a.Unconfirmed < 10 || len(a.Patients) != a.Unconfirmed {
					t.Errorf("seed %d as of %s: rate %.2f against %.2f, %d unconfirmed, %d listed", seed, at, a.Rate, a.Baseline, a.Unconfirmed, len(a.Patients))
				}
			}
		}
	})
}

// Without the failure the same day is a normal one: no practice flags at any time from 07:30 to 13:00.
func TestTheScenarioDayWithoutTheFailureIsNeverFlagged(t *testing.T) {
	forBoth(t, func(t *testing.T, f *fixture) {
		for _, seed := range scenarioSeeds {
			day, table := f.playedDay(t, seed, false)
			for _, at := range asOfTimes() {
				rep := f.checkDay(t, day, table, at)
				if rep.Status != "ok" {
					t.Fatalf("seed %d as of %s: %q %s", seed, at, rep.Status, rep.Message)
				}
				for _, p := range rep.Practices {
					if p.Flagged {
						t.Errorf("seed %d as of %s: practice %d flagged on a normal day: %+v", seed, at, p.ID, p.Alert)
					}
				}
			}
		}
	})
}
