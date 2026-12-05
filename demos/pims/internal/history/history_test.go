package history

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"pims/internal/sim"
)

var simStart = time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)

// small is a history big enough to have every kind of row and a few seasons, quick enough to
// keep in memory and to run under the race detector.
func small(seed uint64) Config {
	return Config{Seed: seed, SimStart: simStart, Years: 2, TotalPatients: 5000, InitialPatients: 1500}
}

func all(t *testing.T, cfg Config, text bool) []Month {
	t.Helper()
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var out []Month
	for {
		m, ok := g.Next(text)
		if !ok {
			return out
		}
		out = append(out, m)
	}
}

func digest(months []Month) [32]byte {
	h := sha256.New()
	put := func(vs ...any) {
		for _, v := range vs {
			switch v := v.(type) {
			case int64:
				_ = binary.Write(h, binary.LittleEndian, v)
			case int:
				_ = binary.Write(h, binary.LittleEndian, int64(v))
			case string:
				h.Write([]byte(v))
				h.Write([]byte{0})
			case time.Time:
				_ = binary.Write(h, binary.LittleEndian, v.UnixNano())
			}
		}
	}
	for _, m := range months {
		put(m.Label)
		for _, p := range m.Patients {
			put(p.ID, p.PracticeID, p.MRN, p.FirstName, p.LastName, p.DateOfBirth, p.Sex, p.Phone, p.Email, p.Address, p.City, p.State, p.Postcode)
		}
		for _, a := range m.Appointments {
			put(a.ID, a.PatientID, a.PracticeID, a.Provider, a.Department, a.ScheduledAt, a.DurationMinutes, a.Reason, a.Type, a.Status,
				a.ReminderSentAt, a.Confirmation, a.ConfirmedAt)
		}
		for _, v := range m.Visits {
			put(v.ID, v.PatientID, v.PracticeID, v.AppointmentID, v.Type, v.Provider, v.Department, v.Reason, v.CheckIn, v.CheckOut, v.Diagnosis)
		}
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func TestTheSameConfigGivesTheSameHistory(t *testing.T) {
	a, b := digest(all(t, small(5), true)), digest(all(t, small(5), true))
	if a != b {
		t.Fatal("two runs of one seed differ")
	}
	if c := digest(all(t, small(6), true)); c == a {
		t.Fatal("two seeds gave the same history")
	}
}

func TestSkippingTextChangesNothingElse(t *testing.T) {
	with, without := all(t, small(5), true), all(t, small(5), false)
	for i := range with {
		if len(with[i].Appointments) != len(without[i].Appointments) || len(with[i].Visits) != len(without[i].Visits) || len(with[i].Patients) != len(without[i].Patients) {
			t.Fatalf("month %s: counts differ without the text", with[i].Label)
		}
		for j, a := range with[i].Appointments {
			if a != without[i].Appointments[j] {
				t.Fatalf("appointment %d differs without the text", a.ID)
			}
		}
	}
}

var (
	mrnPattern   = regexp.MustCompile(`^M[0-9]{9}$`)
	phonePattern = regexp.MustCompile(`^[2-9][0-9]{2}5550[1][0-9]{2}$`)
)

func TestRowsFollowTheDomainRules(t *testing.T) {
	cfg := small(11)
	months := all(t, cfg, true)
	g, _ := New(cfg)
	first, last := g.First(), g.Last()
	if !last.Equal(simStart.AddDate(0, 0, -1)) {
		t.Fatalf("the history ends %s, want the day before the simulator's start", last.Format(time.DateOnly))
	}
	cal := newCalendar()

	type patient struct {
		practice int64
		month    int
	}
	patients := map[int64]patient{}
	mrns := map[string]bool{}
	type apptInfo struct {
		a     Appointment
		month int
	}
	appts := map[int64]apptInfo{}
	slots := map[string]bool{}
	perDay := map[[2]int64]bool{} // patient and day number
	type interval struct{ from, to time.Time }
	busy := map[string][]interval{}
	visitOf := map[int64]bool{}
	var lastPatient, lastAppt, lastVisit = PatientIDBase, AppointmentIDBase, VisitIDBase
	validStatus := []string{sim.StatusCompleted, sim.StatusCancelled, sim.StatusNoShow}
	validType := []string{sim.TypeNewPatient, sim.TypeFollowUp, sim.TypeAnnual, sim.TypeUrgent, sim.TypeTelehealth}
	day := func(t time.Time) int64 { return t.Unix() / 86400 }
	walkIns := 0

	for mi, m := range months {
		for _, p := range m.Patients {
			if p.ID != lastPatient+1 {
				t.Fatalf("patient ids are not consecutive at %d", p.ID)
			}
			lastPatient = p.ID
			if !mrnPattern.MatchString(p.MRN) || mrns[p.MRN] {
				t.Fatalf("patient %d has a bad or repeated MRN %q", p.ID, p.MRN)
			}
			mrns[p.MRN] = true
			if p.Sex != "F" && p.Sex != "M" && p.Sex != "X" {
				t.Fatalf("patient %d has sex %q", p.ID, p.Sex)
			}
			if !p.DateOfBirth.Before(last) || p.FirstName == "" || p.LastName == "" || !phonePattern.MatchString(p.Phone) {
				t.Fatalf("patient %d is incomplete: %+v", p.ID, p)
			}
			if p.PracticeID < 1 || p.PracticeID > 8 {
				t.Fatalf("patient %d is at practice %d", p.ID, p.PracticeID)
			}
			patients[p.ID] = patient{p.PracticeID, mi}
		}
		for _, a := range m.Appointments {
			if a.ID != lastAppt+1 {
				t.Fatalf("appointment ids are not consecutive at %d", a.ID)
			}
			lastAppt = a.ID
			appts[a.ID] = apptInfo{a, mi}
			pt, ok := patients[a.PatientID]
			if !ok {
				t.Fatalf("appointment %d is for a patient who is not registered yet", a.ID)
			}
			if pt.practice != a.PracticeID {
				t.Fatalf("appointment %d is at practice %d, the patient's is %d", a.ID, a.PracticeID, pt.practice)
			}
			pv, ok := sim.LookupProvider(a.Provider)
			if !ok || pv.PracticeID != a.PracticeID || pv.Department != a.Department {
				t.Fatalf("appointment %d: %q is not a %s provider of practice %d", a.ID, a.Provider, a.Department, a.PracticeID)
			}
			d := time.Duration(a.DurationMinutes) * time.Minute
			if !sim.WithinClinicHours(a.ScheduledAt, d) || !cal.open(midnight(a.ScheduledAt)) {
				t.Fatalf("appointment %d is at %s, outside clinic hours or on a holiday", a.ID, a.ScheduledAt)
			}
			if a.ScheduledAt.Before(first) || a.ScheduledAt.After(last.Add(24*time.Hour)) {
				t.Fatalf("appointment %d is outside the history", a.ID)
			}
			if a.DurationMinutes != 15 && a.DurationMinutes != 30 {
				t.Fatalf("appointment %d lasts %d minutes", a.ID, a.DurationMinutes)
			}
			key := fmt.Sprint(a.Provider, a.ScheduledAt)
			if slots[key] {
				t.Fatalf("%s is booked twice at %s", a.Provider, a.ScheduledAt)
			}
			slots[key] = true
			for _, iv := range busy[a.Provider+a.ScheduledAt.Format(time.DateOnly)] {
				if a.ScheduledAt.Before(iv.to) && iv.from.Before(a.ScheduledAt.Add(d)) {
					t.Fatalf("%s is double booked around %s", a.Provider, a.ScheduledAt)
				}
			}
			busy[a.Provider+a.ScheduledAt.Format(time.DateOnly)] = append(busy[a.Provider+a.ScheduledAt.Format(time.DateOnly)], interval{a.ScheduledAt, a.ScheduledAt.Add(d)})
			pd := [2]int64{a.PatientID, day(a.ScheduledAt)}
			if perDay[pd] {
				t.Fatalf("patient %d has two appointments on %s", a.PatientID, a.ScheduledAt.Format(time.DateOnly))
			}
			perDay[pd] = true
			if !slices.Contains(validStatus, a.Status) || !slices.Contains(validType, a.Type) {
				t.Fatalf("appointment %d has status %q, type %q", a.ID, a.Status, a.Type)
			}
			if a.Reason == "" {
				t.Fatalf("appointment %d has no reason", a.ID)
			}
			checkConfirmation(t, a)
		}
		for _, v := range m.Visits {
			if v.ID != lastVisit+1 {
				t.Fatalf("visit ids are not consecutive at %d", v.ID)
			}
			lastVisit = v.ID
			if v.CheckOut.Before(v.CheckIn) || v.Diagnosis == "" || len(v.Diagnosis) > 16 || v.Reason == "" {
				t.Fatalf("visit %d is incomplete or ends before it starts: %+v", v.ID, v)
			}
			if v.CheckIn.Before(first) || v.CheckIn.After(last.Add(24*time.Hour)) {
				t.Fatalf("visit %d is outside the history", v.ID)
			}
			if v.AppointmentID == 0 {
				walkIns++
				if v.Type != sim.VisitWalkIn && v.Type != sim.VisitEmergency {
					t.Fatalf("visit %d has no appointment and is %s", v.ID, v.Type)
				}
				if pt, ok := patients[v.PatientID]; !ok || pt.practice != v.PracticeID {
					t.Fatalf("walk-in %d is for a patient of another practice", v.ID)
				}
				pd := [2]int64{v.PatientID, day(v.CheckIn)}
				if perDay[pd] {
					t.Fatalf("patient %d has a walk-in and another visit on %s", v.PatientID, v.CheckIn.Format(time.DateOnly))
				}
				perDay[pd] = true
				continue
			}
			ap, ok := appts[v.AppointmentID]
			if !ok || ap.month != mi {
				t.Fatalf("visit %d names an appointment that is not in its month", v.ID)
			}
			a := ap.a
			if a.Status != sim.StatusCompleted || visitOf[a.ID] {
				t.Fatalf("visit %d is for an appointment that is %s or has a visit already", v.ID, a.Status)
			}
			visitOf[a.ID] = true
			if v.Type != sim.VisitScheduled || v.PatientID != a.PatientID || v.PracticeID != a.PracticeID || v.Provider != a.Provider || v.Department != a.Department {
				t.Fatalf("visit %d does not match its appointment %d", v.ID, a.ID)
			}
			if v.CheckIn.Before(a.ScheduledAt) {
				t.Fatalf("visit %d starts before its appointment is due", v.ID)
			}
		}
	}
	for id, ap := range appts {
		if ap.a.Status == sim.StatusCompleted && !visitOf[id] {
			t.Fatalf("completed appointment %d has no visit", id)
		}
	}
	if walkIns == 0 {
		t.Fatal("no walk-ins")
	}
}

func checkConfirmation(t *testing.T, a Appointment) {
	t.Helper()
	switch a.Confirmation {
	case sim.ConfirmationCancelledByPatient:
		if a.Status != sim.StatusCancelled || !a.ConfirmedAt.IsZero() {
			t.Fatalf("appointment %d: cancelled by the patient, but %s, confirmed at %s", a.ID, a.Status, a.ConfirmedAt)
		}
	case sim.ConfirmationConfirmed:
		if a.Status == sim.StatusCancelled || a.ReminderSentAt.IsZero() || !a.ConfirmedAt.After(a.ReminderSentAt) || a.ConfirmedAt.After(a.ScheduledAt.Add(-10*time.Minute)) {
			t.Fatalf("appointment %d: confirmed at %s, reminded at %s, due %s", a.ID, a.ConfirmedAt, a.ReminderSentAt, a.ScheduledAt)
		}
		// An answer comes before the day, or within the hour after the practice's same-day batch.
		day := midnight(a.ScheduledAt)
		if !a.ConfirmedAt.Before(day) && (!sim.InSameDayBatch(a.PracticeID, a.ScheduledAt) || a.ConfirmedAt.After(day.Add(sim.SameDayBatch(a.PracticeID)+time.Hour))) {
			t.Fatalf("appointment %d (practice %d, due %s) is confirmed at %s", a.ID, a.PracticeID, a.ScheduledAt, a.ConfirmedAt)
		}
	case sim.ConfirmationPending:
		if !a.ConfirmedAt.IsZero() || a.Status == sim.StatusCancelled {
			t.Fatalf("appointment %d: pending but confirmed at %s or %s", a.ID, a.ConfirmedAt, a.Status)
		}
	default:
		t.Fatalf("appointment %d has confirmation %q", a.ID, a.Confirmation)
	}
	if !a.ReminderSentAt.IsZero() {
		// The latest reminder: the batch of the day, for an appointment in it that was not answered
		// before the day, or else the one of two days before.
		want := midnight(a.ScheduledAt).Add(-ReminderLead).Add(ReminderHour * time.Hour)
		span := 15 * time.Minute
		if !a.ReminderSentAt.Before(midnight(a.ScheduledAt)) {
			if !sim.InSameDayBatch(a.PracticeID, a.ScheduledAt) {
				t.Fatalf("appointment %d is reminded on the day but is not in the batch", a.ID)
			}
			want, span = midnight(a.ScheduledAt).Add(sim.SameDayBatch(a.PracticeID)), 2*time.Minute
		}
		if d := a.ReminderSentAt.Sub(want); d < 0 || d >= span {
			t.Fatalf("appointment %d: reminder at %s, want about %s", a.ID, a.ReminderSentAt, want)
		}
		if a.Type == sim.TypeUrgent {
			t.Fatalf("appointment %d is urgent and was reminded", a.ID)
		}
	}
}

// The wall clock is never the history's: the same config gives the same dates whenever it runs, and
// the history ends the day before the start it is given.
func TestTheHistoryEndsTheDayBeforeTheStartWhatEverTheWallClock(t *testing.T) {
	for _, start := range []time.Time{simStart, time.Date(2031, 3, 1, 15, 4, 5, 0, time.UTC)} {
		cfg := small(1)
		cfg.SimStart = start
		g, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		wantLast := midnight(start).AddDate(0, 0, -1)
		if !g.Last().Equal(wantLast) || !g.First().Equal(wantLast.AddDate(-2, 0, 1)) {
			t.Errorf("start %s: history %s to %s", start, g.First(), g.Last())
		}
		var latest time.Time
		for {
			m, ok := g.Next(false)
			if !ok {
				break
			}
			for _, v := range m.Visits {
				if v.CheckOut.After(latest) {
					latest = v.CheckOut
				}
			}
		}
		if !latest.Before(midnight(start).Add(24 * time.Hour)) {
			t.Errorf("a visit ends %s, after the day before the start", latest)
		}
	}
}

func TestConfigIsChecked(t *testing.T) {
	for name, cfg := range map[string]Config{
		"no start":       {Seed: 1},
		"too few people": {Seed: 1, SimStart: simStart, TotalPatients: 100, InitialPatients: 100},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestPublicHolidaysAreClosed(t *testing.T) {
	cal := newCalendar()
	for _, d := range []string{"2025-01-01", "2025-01-20", "2025-05-26", "2025-07-04", "2025-09-01", "2025-11-27", "2025-11-28", "2025-12-25", "2026-07-03", "2022-12-26", "2022-06-20", "2021-12-31"} {
		day, _ := time.Parse(time.DateOnly, d)
		if cal.open(day) {
			t.Errorf("%s is open", d)
		}
	}
	for _, d := range []string{"2025-01-02", "2025-07-07", "2025-12-24"} {
		day, _ := time.Parse(time.DateOnly, d)
		if !cal.open(day) {
			t.Errorf("%s is closed", d)
		}
	}
}

// fullStats is what the full-scale tests measure, computed once.
type fullStats struct {
	patients, appointments, visits int
	byWeekday                      map[time.Weekday]int
	byHour                         [24]int
	friByHour, monByHour           [24]int
	perMonthDay                    map[time.Month]float64 // appointments per open day, per calendar month
	perYear                        map[int]int
	regsPerYear                    map[int]int
	confirmed, nonCancelled        int
	byPracticeConf                 map[int64][2]int
	noShowByHour, apptByHour       [24]int
	noShowNew, apptNew             int
	noShowConf, nConf              int
	noShowPend, nPend              int
	cancelByHour                   [24]int
	cancelNew                      int
	respWinter, dxWinter           int
	respSummer, dxSummer           int
	weekend, holiday               int
	storm                          map[time.Time][3]int // appointments, cancelled, confirmed
	dayAppts                       map[time.Time]int
	practiceBlocks                 map[string][2]int // the demo practice's Tuesday 09:00 and 09:30 blocks: not cancelled, confirmed
	// blockAsOf is the same blocks as they stood at 07:30, 08:00, 08:10 and 08:20 on the day: the
	// count, then those confirmed by each of the times.
	blockAsOf map[string][5]int
	// earlyShare is, per practice, those who confirmed an appointment of 10:00 or later before the
	// day, and all who confirmed one.
	earlyShare  map[int64][2]int
	badDays     []BadDay
	months      int
	first, last time.Time
	maxPerDay   map[[2]int64]int
}

var (
	fullOnce sync.Once
	full     fullStats
)

func fullHistory(t *testing.T) *fullStats {
	t.Helper()
	fullOnce.Do(func() {
		g, err := New(Config{Seed: 20261205, SimStart: simStart})
		if err != nil {
			t.Fatal(err)
		}
		cal := newCalendar()
		full = fullStats{
			byWeekday: map[time.Weekday]int{}, perMonthDay: map[time.Month]float64{}, perYear: map[int]int{}, regsPerYear: map[int]int{},
			byPracticeConf: map[int64][2]int{}, storm: map[time.Time][3]int{}, dayAppts: map[time.Time]int{}, practiceBlocks: map[string][2]int{}, blockAsOf: map[string][5]int{}, earlyShare: map[int64][2]int{},
			badDays: g.BadDays(), months: g.Months(), first: g.First(), last: g.Last(), maxPerDay: map[[2]int64]int{},
		}
		openDays := map[time.Month]map[time.Time]bool{}
		for d := g.First(); !d.After(g.Last()); d = d.AddDate(0, 0, 1) {
			if cal.open(d) {
				if openDays[d.Month()] == nil {
					openDays[d.Month()] = map[time.Time]bool{}
				}
				openDays[d.Month()][d] = true
			}
		}
		perMonth := map[time.Month]int{}
		isResp := map[string]bool{"J06.9": true, "J20.9": true, "J45.909": true, "J02.9": true, "R06.02": true}
		for {
			m, ok := g.Next(false)
			if !ok {
				break
			}
			full.patients += len(m.Patients)
			for _, p := range m.Patients {
				_ = p
			}
			full.visits += len(m.Visits)
			for _, v := range m.Visits {
				if mo := v.CheckIn.Month(); mo == time.December || mo == time.January || mo == time.February {
					full.dxWinter++
					if isResp[v.Diagnosis] {
						full.respWinter++
					}
				} else if mo >= time.June && mo <= time.August {
					full.dxSummer++
					if isResp[v.Diagnosis] {
						full.respSummer++
					}
				}
			}
			for _, a := range m.Appointments {
				full.appointments++
				dt := midnight(a.ScheduledAt)
				full.byWeekday[a.ScheduledAt.Weekday()]++
				h := a.ScheduledAt.Hour()
				full.byHour[h]++
				switch a.ScheduledAt.Weekday() {
				case time.Friday:
					full.friByHour[h]++
				case time.Monday:
					full.monByHour[h]++
				}
				perMonth[a.ScheduledAt.Month()]++
				full.perYear[a.ScheduledAt.Year()*0+int(dt.Sub(g.First()).Hours()/24/365)]++
				if wd := a.ScheduledAt.Weekday(); wd == time.Saturday || wd == time.Sunday {
					full.weekend++
				}
				if cal.holiday(dt) {
					full.holiday++
				}
				full.dayAppts[dt]++
				isNew := a.Type == sim.TypeNewPatient
				full.apptByHour[h]++
				if isNew {
					full.apptNew++
				}
				if a.Status == sim.StatusCancelled {
					full.cancelByHour[h]++
					if isNew {
						full.cancelNew++
					}
				} else {
					full.nonCancelled++
					pc := full.byPracticeConf[a.PracticeID]
					pc[1]++
					if a.Confirmation == sim.ConfirmationConfirmed {
						full.confirmed++
						pc[0]++
					}
					full.byPracticeConf[a.PracticeID] = pc
					if a.Confirmation == sim.ConfirmationConfirmed {
						full.nConf++
					} else {
						full.nPend++
					}
					if a.Status == sim.StatusNoShow {
						full.noShowByHour[h]++
						if isNew {
							full.noShowNew++
						}
						if a.Confirmation == sim.ConfirmationConfirmed {
							full.noShowConf++
						} else {
							full.noShowPend++
						}
					}
				}
				st := full.storm[dt]
				st[0]++
				if a.Status == sim.StatusCancelled {
					st[1]++
				}
				if a.Confirmation == sim.ConfirmationConfirmed {
					st[2]++
				}
				full.storm[dt] = st
				if a.PracticeID == DemoPracticeID && a.ScheduledAt.Weekday() == time.Tuesday && h == 9 && a.Status != sim.StatusCancelled {
					k := fmt.Sprintf("%s/%d", dt.Format(time.DateOnly), a.ScheduledAt.Minute()/30)
					b := full.practiceBlocks[k]
					b[0]++
					if a.Confirmation == sim.ConfirmationConfirmed {
						b[1]++
					}
					full.practiceBlocks[k] = b
					as := full.blockAsOf[k]
					as[0]++
					for i, at := range []time.Duration{7*time.Hour + 30*time.Minute, 8 * time.Hour, 8*time.Hour + 10*time.Minute, 8*time.Hour + 20*time.Minute} {
						if a.Confirmation == sim.ConfirmationConfirmed && !a.ConfirmedAt.After(dt.Add(at)) {
							as[i+1]++
						}
					}
					full.blockAsOf[k] = as
				}
				if h >= 10 && a.Confirmation == sim.ConfirmationConfirmed {
					e := full.earlyShare[a.PracticeID]
					e[1]++
					if a.ConfirmedAt.Before(dt) {
						e[0]++
					}
					full.earlyShare[a.PracticeID] = e
				}
			}
		}
		for mo, n := range perMonth {
			full.perMonthDay[mo] = float64(n) / float64(len(openDays[mo]))
		}
		full.regsPerYear = map[int]int{}
	})
	return &full
}

func TestScaleAndShape(t *testing.T) {
	f := fullHistory(t)
	if f.patients != TotalPatients {
		t.Errorf("patients = %d, want %d", f.patients, TotalPatients)
	}
	if f.appointments < 600_000 || f.appointments > 700_000 {
		t.Errorf("appointments = %d, want 600 000 to 700 000", f.appointments)
	}
	if f.visits < f.appointments/2 {
		t.Errorf("visits = %d for %d appointments", f.visits, f.appointments)
	}
	if f.months != 61 {
		t.Errorf("months = %d, want 61", f.months)
	}
	if f.weekend != 0 || f.holiday != 0 {
		t.Errorf("%d appointments on weekends and %d on holidays", f.weekend, f.holiday)
	}
	if f.byWeekday[time.Monday] <= f.byWeekday[time.Wednesday] || f.byWeekday[time.Friday] >= f.byWeekday[time.Thursday] {
		t.Errorf("weekday volumes %v: Monday should be above Wednesday and Friday below Thursday", f.byWeekday)
	}
	// Lunch dip, the morning peak, and a thin Friday afternoon.
	if !(f.byHour[12] < f.byHour[11]*3/4 && f.byHour[12] < f.byHour[13]*3/4) {
		t.Errorf("no lunch dip: %v", f.byHour[8:17])
	}
	if !(f.byHour[9] > f.byHour[14] && f.byHour[10] > f.byHour[16]) {
		t.Errorf("no morning peak: %v", f.byHour[8:17])
	}
	for _, h := range []int{13, 14, 15, 16} {
		if f.friByHour[h]*2 > f.monByHour[h] {
			t.Errorf("Friday %d:00 has %d appointments, Monday %d: not thin", h, f.friByHour[h], f.monByHour[h])
		}
	}
}

func TestSeasonsAndGrowth(t *testing.T) {
	f := fullHistory(t)
	summer := (f.perMonthDay[time.July] + f.perMonthDay[time.August]) / 2
	winter := (f.perMonthDay[time.January] + f.perMonthDay[time.February]) / 2
	if summer >= winter*0.9 {
		t.Errorf("summer %.0f a day, winter %.0f: no lull", summer, winter)
	}
	if f.perYear[4] <= f.perYear[0]*11/10 {
		t.Errorf("appointments by year %v: no upward trend", f.perYear)
	}
	respW, respS := float64(f.respWinter)/float64(f.dxWinter), float64(f.respSummer)/float64(f.dxSummer)
	if respW < respS*1.3 {
		t.Errorf("respiratory share %.2f in winter, %.2f in summer: no surge", respW, respS)
	}
}

func TestOutcomesDependOnTimeNewnessAndConfirmation(t *testing.T) {
	f := fullHistory(t)
	rate := func(a, b int) float64 { return float64(a) / float64(b) }
	if early, late := rate(f.noShowByHour[8]+f.noShowByHour[9], f.apptByHour[8]+f.apptByHour[9]), rate(f.noShowByHour[15]+f.noShowByHour[16], f.apptByHour[15]+f.apptByHour[16]); late <= early*1.3 {
		t.Errorf("no-shows %.3f early, %.3f late", early, late)
	}
	if early, late := rate(f.cancelByHour[8]+f.cancelByHour[9], f.apptByHour[8]+f.apptByHour[9]), rate(f.cancelByHour[15]+f.cancelByHour[16], f.apptByHour[15]+f.apptByHour[16]); late <= early*1.3 {
		t.Errorf("cancellations %.3f early, %.3f late", early, late)
	}
	oldN := f.appointments - f.apptNew
	if rate(f.cancelNew, f.apptNew) <= rate(f.cancelByHour[8]+f.cancelByHour[9]+f.cancelByHour[10]+f.cancelByHour[11]+f.cancelByHour[12]+f.cancelByHour[13]+f.cancelByHour[14]+f.cancelByHour[15]+f.cancelByHour[16]-f.cancelNew, oldN) {
		t.Error("new patients cancel no more than others")
	}
	if rate(f.noShowConf, f.nConf)*3 > rate(f.noShowPend, f.nPend) {
		t.Errorf("no-shows: %.3f confirmed, %.3f not", rate(f.noShowConf, f.nConf), rate(f.noShowPend, f.nPend))
	}
	if all := rate(f.noShowConf+f.noShowPend, f.nonCancelled); all < 0.03 || all > 0.1 {
		t.Errorf("no-show rate %.3f", all)
	}
}

func TestConfirmationRatesAndPracticeSpread(t *testing.T) {
	f := fullHistory(t)
	overall := float64(f.confirmed) / float64(f.nonCancelled)
	if overall < 0.75 || overall > 0.80 {
		t.Errorf("overall confirmation rate %.3f, want 75-80%%", overall)
	}
	lo, hi := 1.0, 0.0
	for id, c := range f.byPracticeConf {
		r := float64(c[0]) / float64(c[1])
		lo, hi = min(lo, r), max(hi, r)
		if r < 0.70 || r > 0.84 {
			t.Errorf("practice %d confirms %.3f", id, r)
		}
	}
	if len(f.byPracticeConf) != 8 || hi-lo < 0.015 || hi-lo > 0.12 {
		t.Errorf("%d practices, spread %.3f: want 8 with a small spread", len(f.byPracticeConf), hi-lo)
	}
}

func TestBadDaysAreOutliers(t *testing.T) {
	f := fullHistory(t)
	if len(f.badDays) != 5 {
		t.Fatalf("%d bad days, want a handful (5)", len(f.badDays))
	}
	var storms, outages, demoTuesdays int
	for _, b := range f.badDays {
		switch b.Kind {
		case kindStorm:
			storms++
			day := f.storm[b.Date]
			if cancel := float64(day[1]) / float64(day[0]); cancel < 0.12 {
				t.Errorf("storm %s: %.2f cancelled", b.Date.Format(time.DateOnly), cancel)
			}
			var sum, n int
			for d, c := range f.dayAppts {
				if d.Weekday() == b.Date.Weekday() && !d.Equal(b.Date) && math.Abs(d.Sub(b.Date).Hours()) < 24*60 {
					sum, n = sum+c, n+1
				}
			}
			if n == 0 || float64(f.dayAppts[b.Date]) > 0.75*float64(sum)/float64(n) {
				t.Errorf("storm %s: %d appointments, the same weekday around it averages %d", b.Date.Format(time.DateOnly), f.dayAppts[b.Date], sum/max(n, 1))
			}
		case kindOutage:
			outages++
			if b.PracticeID == DemoPracticeID {
				demoTuesdays++
				if b.Date.Weekday() != time.Tuesday {
					t.Errorf("the demo practice's outage is on a %s", b.Date.Weekday())
				}
			}
		}
	}
	if storms != 2 || outages != 3 || demoTuesdays != 1 {
		t.Errorf("%d storms, %d outages, %d on a demo Tuesday", storms, outages, demoTuesdays)
	}
}

// The demo practice's Tuesday mornings are what the page that looks for an abnormal day measures
// against. Week after week, bar the days that went wrong, 09:00 and 09:30 sit on 78%.
func TestDemoPracticeTuesdayMorningsAreStable(t *testing.T) {
	f := fullHistory(t)
	bad := map[string]bool{}
	for _, b := range f.badDays {
		bad[b.Date.Format(time.DateOnly)] = true
	}
	var rates []float64
	var weeksSeen = map[string]bool{}
	var lowN, outliers int
	for k, b := range f.practiceBlocks {
		date := k[:10]
		weeksSeen[date] = true
		r := float64(b[1]) / float64(b[0])
		if bad[date] {
			if r > 0.5 && b[0] >= 6 {
				t.Errorf("the demo practice's bad Tuesday %s confirmed %.2f", date, r)
			}
			continue
		}
		rates = append(rates, r)
		if b[0] < 8 {
			lowN++
		}
		if math.Abs(r-DemoConfirmRate) > 0.08 {
			outliers++
		}
	}
	if len(rates) < 2*240 {
		t.Fatalf("%d blocks over the history, want a Tuesday's two blocks for about 250 weeks", len(rates))
	}
	sort.Float64s(rates)
	median := rates[len(rates)/2]
	var mean, variance float64
	for _, r := range rates {
		mean += r
	}
	mean /= float64(len(rates))
	for _, r := range rates {
		variance += (r - mean) * (r - mean)
	}
	sd := math.Sqrt(variance / float64(len(rates)))
	if math.Abs(median-DemoConfirmRate) > 0.02 || math.Abs(mean-DemoConfirmRate) > 0.015 {
		t.Errorf("median %.3f and mean %.3f, want 0.78", median, mean)
	}
	if sd > 0.035 {
		t.Errorf("standard deviation %.3f over the weeks, want under 0.035", sd)
	}
	if outliers != 0 {
		t.Errorf("%d of %d blocks are more than 8 points from 78%% on an ordinary day", outliers, len(rates))
	}
	if lowN > len(rates)/50 {
		t.Errorf("%d blocks have fewer than 8 appointments: too thin to measure", lowN)
	}
	// A robust baseline ignores the outage that is in the data.
	var withOutlier []float64
	for _, b := range f.practiceBlocks {
		withOutlier = append(withOutlier, float64(b[1])/float64(b[0]))
	}
	sort.Float64s(withOutlier)
	if m := withOutlier[len(withOutlier)/2]; math.Abs(m-median) > 0.01 {
		t.Errorf("the median moves from %.3f to %.3f with the bad days in", median, m)
	}
	if mn := withOutlier[0]; mn > 0.5 {
		t.Errorf("the worst block confirmed %.2f: the history has no genuine outlier", mn)
	}
}

// The reminder two days before is answered by about 31% of the demo practice's morning blocks
// before the day starts, and the batch at 08:00 brings the rest to 78% by about 08:10: so a page
// that asks, at a time of the morning, whether today is as it usually is at that time has a real
// curve to compare with. On the day the batch never goes the block stays at about 31%.
func TestDemoPracticeBlocksFollowTheReminderBatch(t *testing.T) {
	f := fullHistory(t)
	bad := map[string]bool{}
	for _, b := range f.badDays {
		bad[b.Date.Format(time.DateOnly)] = true
	}
	var at [4][]float64
	var badRates []float64
	for k, b := range f.blockAsOf {
		if b[0] < 6 {
			continue
		}
		for i := range at {
			r := float64(b[i+1]) / float64(b[0])
			if bad[k[:10]] {
				if i == 3 {
					badRates = append(badRates, r)
				}
				continue
			}
			at[i] = append(at[i], r)
		}
	}
	median := func(xs []float64) float64 { sort.Float64s(xs); return xs[len(xs)/2] }
	want := []struct {
		name     string
		got, exp float64
		tol      float64
	}{
		{"07:30", median(at[0]), 0.31, 0.03},
		{"08:00", median(at[1]), 0.31, 0.03},
		{"08:10", median(at[2]), 0.78, 0.04},
		{"08:20", median(at[3]), 0.78, 0.02},
	}
	for _, w := range want {
		if math.Abs(w.got-w.exp) > w.tol {
			t.Errorf("at %s the demo practice's morning blocks have a median of %.3f confirmed, want %.2f", w.name, w.got, w.exp)
		}
	}
	if len(badRates) == 0 {
		t.Fatal("no measurable block on the bad Tuesday")
	}
	for _, r := range badRates {
		if r > 0.45 || r < 0.15 {
			t.Errorf("on the day of the outage a block is at %.2f at 08:20, want about 0.31", r)
		}
	}
}

// Other practices answer in much the same shape, a little differently each, so the baseline by
// weekday and half hour is a real one and not the demo practice's alone.
func TestPracticesAnswerTheBatchEachInTheirWay(t *testing.T) {
	f := fullHistory(t)
	lo, hi := 1.0, 0.0
	for id, e := range f.earlyShare {
		r := float64(e[0]) / float64(e[1])
		if r < 0.3 || r > 0.55 {
			t.Errorf("practice %d: %.3f of its confirmations come before the day", id, r)
		}
		if id == DemoPracticeID {
			if math.Abs(r-sim.DemoPreDayRate/sim.DemoConfirmedRate) > 0.03 {
				t.Errorf("the demo practice: %.3f come before the day, want 0.40", r)
			}
			continue
		}
		lo, hi = min(lo, r), max(hi, r)
	}
	if hi-lo < 0.03 {
		t.Errorf("the other practices differ by %.3f in how many confirm before the day: want some spread", hi-lo)
	}
	batches := map[time.Duration]bool{}
	for _, pr := range sim.Practices() {
		batches[sim.SameDayBatch(pr.ID)] = true
	}
	if len(batches) < 3 || sim.SameDayBatch(DemoPracticeID) != 8*time.Hour {
		t.Errorf("batch times %v: want the demo practice at 08:00 and three different times in all", batches)
	}
}

// memorySink records the ids written, as an INSERT IGNORE would keep them.
type memorySink struct {
	mu       sync.Mutex
	patients map[int64]Patient
	appts    map[int64]Appointment
	visits   map[int64]Visit
	earliest time.Time
	// failAfter, when positive, fails the write after that many have been made.
	failAfter int
	writes    int
	practices int
	reserved  [3]int64
	cancel    func()
	cancelAt  int
	// dropPatient is the id of a patient the sink skips.
	dropPatient int64
}

func newMemorySink() *memorySink {
	return &memorySink{patients: map[int64]Patient{}, appts: map[int64]Appointment{}, visits: map[int64]Visit{}}
}

var errSink = errors.New("sink failed")

func (s *memorySink) tick() error {
	s.writes++
	if s.cancel != nil && s.writes == s.cancelAt {
		s.cancel()
	}
	if s.failAfter > 0 && s.writes > s.failAfter {
		return errSink
	}
	return nil
}

func (s *memorySink) EnsurePractices(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.practices++
	return nil
}

func (s *memorySink) WritePatients(_ context.Context, rows []Patient) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range rows {
		if r.ID == s.dropPatient {
			continue // as INSERT IGNORE skips a row that clashes, without a word
		}
		if _, ok := s.patients[r.ID]; !ok {
			s.patients[r.ID] = r
		}
	}
	return s.tick()
}

func (s *memorySink) WriteAppointments(_ context.Context, rows []Appointment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range rows {
		if _, ok := s.appts[r.ID]; !ok {
			s.appts[r.ID] = r
		}
	}
	return s.tick()
}

func (s *memorySink) WriteVisits(_ context.Context, rows []Visit) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range rows {
		if _, ok := s.visits[r.ID]; !ok {
			s.visits[r.ID] = r
		}
	}
	return s.tick()
}

func (s *memorySink) ReserveIDs(_ context.Context, p, a, v int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserved = [3]int64{p, a, v}
	return nil
}

func (s *memorySink) CountRows(_ context.Context, p, a, v int64) (RowCounts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var c RowCounts
	for id := range s.patients {
		if id > PatientIDBase && id <= PatientIDBase+p {
			c.Patients++
		}
	}
	for id := range s.appts {
		if id > AppointmentIDBase && id <= AppointmentIDBase+a {
			c.Appointments++
		}
	}
	for id := range s.visits {
		if id > VisitIDBase && id <= VisitIDBase+v {
			c.Visits++
		}
	}
	return c, nil
}

func (s *memorySink) Earliest(context.Context) (time.Time, error) { return s.earliest, nil }

func (s *memorySink) equal(o *memorySink) bool {
	if len(s.patients) != len(o.patients) || len(s.appts) != len(o.appts) || len(s.visits) != len(o.visits) {
		return false
	}
	for id, p := range s.patients {
		if o.patients[id] != p {
			return false
		}
	}
	for id, a := range s.appts {
		if o.appts[id] != a {
			return false
		}
	}
	for id, v := range s.visits {
		if o.visits[id] != v {
			return false
		}
	}
	return true
}

func TestRunWritesEverythingTheCountSaid(t *testing.T) {
	cfg := small(3)
	sink := newMemorySink()
	var last Progress
	var phases []string
	pl, err := Run(context.Background(), Options{Config: cfg, Sink: sink, OnProgress: func(p Progress) {
		if p.Rows < last.Rows && p.Phase == PhaseLoading && last.Phase == PhaseLoading {
			t.Errorf("rows went back from %d to %d", last.Rows, p.Rows)
		}
		if len(phases) == 0 || phases[len(phases)-1] != p.Phase {
			phases = append(phases, p.Phase)
		}
		last = p
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got := int64(len(sink.patients) + len(sink.appts) + len(sink.visits)); got != pl.Total || last.Rows != pl.Total || last.Total != pl.Total {
		t.Errorf("wrote %d rows, counted %d, last progress %d of %d", got, pl.Total, last.Rows, last.Total)
	}
	if want := [3]int64{PatientIDBase + 5000 + 1, AppointmentIDBase + pl.Appointments + 1, VisitIDBase + pl.Visits + 1}; sink.reserved != want {
		t.Errorf("ids reserved %v, want %v: the next id after the history's", sink.reserved, want)
	}
	if !slices.Equal(phases, []string{PhasePlanning, PhaseLoading}) || last.Month != last.Months || sink.practices != 1 {
		t.Errorf("phases %v, month %d of %d, practices ensured %d", phases, last.Month, last.Months, sink.practices)
	}
	var sum int64
	for _, n := range pl.MonthRows {
		sum += n
	}
	if sum != pl.Total || pl.Patients != 5000 {
		t.Errorf("months sum to %d of %d, %d patients", sum, pl.Total, pl.Patients)
	}
}

// A load that stopped half way is finished by running it again from the month it reached, and
// what is written is what one uninterrupted load writes, with the same ids.
func TestAStoppedLoadResumesToTheSameRows(t *testing.T) {
	cfg := small(9)
	whole := newMemorySink()
	if _, err := Run(context.Background(), Options{Config: cfg, Sink: whole}); err != nil {
		t.Fatal(err)
	}

	part := newMemorySink()
	ctx, cancel := context.WithCancel(context.Background())
	part.cancel, part.cancelAt = cancel, 40
	var months int
	var rows int64
	_, err := Run(ctx, Options{Config: cfg, Sink: part, OnMonth: func(_ context.Context, m int, r int64) error { months, rows = m, r; return nil }})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a stopped load ended with %v", err)
	}
	if months == 0 || months >= 25 {
		t.Fatalf("the load stopped after %d months: want part way", months)
	}
	if got := len(part.patients) + len(part.appts) + len(part.visits); int64(got) < rows {
		t.Fatalf("%d rows written, %d checkpointed", got, rows)
	}
	part.cancel = nil
	var first Progress
	if _, err := Run(context.Background(), Options{Config: cfg, Sink: part, DoneMonths: months, OnProgress: func(p Progress) {
		if p.Phase == PhaseLoading && first.Phase == "" {
			first = p
		}
	}}); err != nil {
		t.Fatal(err)
	}
	if first.Rows != rows || first.Month != months {
		t.Errorf("a resumed load reports %d rows at month %d, want %d at %d", first.Rows, first.Month, rows, months)
	}
	if !whole.equal(part) {
		t.Fatal("the resumed load wrote other rows than one uninterrupted load")
	}
	// Writing everything again, as a crash in the middle of a month would, changes nothing.
	if _, err := Run(context.Background(), Options{Config: cfg, Sink: part}); err != nil {
		t.Fatal(err)
	}
	if !whole.equal(part) {
		t.Fatal("a month written twice changed the rows")
	}
}

func TestRunStopsAtTheFirstFailureAndReportsIt(t *testing.T) {
	sink := newMemorySink()
	sink.failAfter = 5
	var months int
	_, err := Run(context.Background(), Options{Config: small(2), Sink: sink, OnMonth: func(_ context.Context, m int, _ int64) error { months = m; return nil }})
	if !errors.Is(err, errSink) {
		t.Fatalf("err = %v", err)
	}
	if sink.writes != 6 {
		t.Errorf("%d writes after the failure, want it to stop", sink.writes)
	}
	_ = months
}

func TestRunRefusesAnImpossibleCheckpoint(t *testing.T) {
	_, err := Run(context.Background(), Options{Config: small(2), Sink: newMemorySink(), DoneMonths: 500})
	if err == nil {
		t.Fatal("want an error for more months than there are")
	}
}

func TestACheckpointFailureEndsTheLoad(t *testing.T) {
	boom := errors.New("claim lost")
	_, err := Run(context.Background(), Options{Config: small(2), Sink: newMemorySink(), OnMonth: func(context.Context, int, int64) error { return boom }})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestCountMatchesTheGenerator(t *testing.T) {
	cfg := small(4)
	pl, err := Count(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var p, a, v int64
	for _, m := range all(t, cfg, false) {
		p, a, v = p+int64(len(m.Patients)), a+int64(len(m.Appointments)), v+int64(len(m.Visits))
	}
	if pl.Patients != p || pl.Appointments != a || pl.Visits != v || pl.Total != p+a+v || len(pl.BadDays) != 5 {
		t.Errorf("count %+v, generated %d %d %d", pl, p, a, v)
	}
}

func TestRunFailsWhenARowWasSkippedWithoutAnError(t *testing.T) {
	cfg := small(3)
	sink := newMemorySink()
	sink.dropPatient = PatientIDBase + 7 // a collision INSERT IGNORE would not report
	pl, err := Run(context.Background(), Options{Config: cfg, Sink: sink})
	if !errors.Is(err, ErrShortfall) {
		t.Fatalf("err = %v, want ErrShortfall", err)
	}
	if want := fmt.Sprintf("patients %d of %d", pl.Patients-1, pl.Patients); !strings.Contains(err.Error(), want) {
		t.Errorf("err = %q, want it to say %q", err, want)
	}
	// With the clash gone, a second run over the same sink fills the gap and succeeds.
	sink.dropPatient = 0
	if _, err := Run(context.Background(), Options{Config: cfg, Sink: sink}); err != nil {
		t.Fatalf("second run: %v", err)
	}
}
