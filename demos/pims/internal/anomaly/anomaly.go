// Package anomaly is the "Normal day?" page's check: one fixed DuckDB query over the Iceberg tables
// that Tableflow keeps, and the reading of its rows.
//
// The query compares today's confirmation rate, for each half hour block of each practice that is
// about to start, with the median of the same block's rate on the same weekday over the prior 26 weeks,
// both *as of* the same time of day. Comparing as of one time is what makes a morning that is still
// waiting for the day's reminders look normal, and a morning whose reminders never went look wrong.
// A block is flagged when its rate is below Threshold of that baseline and it holds at least MinBlock
// appointments. The patients of the flagged blocks who have not confirmed are listed.
//
// Business times are the simulator's clock, which runs ahead of the wall clock: the as-of time is
// a literal the caller passes (the scenario's clock), and the SQL never uses now() or current_date.
// Tableflow picks the Iceberg column types, so a timestamp is cast to TIMESTAMP, which takes both.
package anomaly

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"pims/internal/query"
)

// The rules of the check. They are constants, not settings: the page shows them as they are.
const (
	// Weeks is how many prior weeks, the same weekday, make the baseline.
	Weeks = 26
	// Threshold is the share of the baseline a block's rate must fall below to be flagged.
	Threshold = 0.6
	// MinBlock is the fewest appointments a block of today needs to be flagged.
	MinBlock = 6
	// A past day's block counts in the baseline only if it too holds MinBlock appointments (the
	// median of rates from two or three appointments is mostly 100%), and MinBaselineDays is the fewest
	// such days a baseline needs to be trusted.
	MinBaselineDays = 5
	// Horizon is how far ahead of the as-of time a block starts to be watched: later blocks are
	// not yet a worry, and earlier ones cannot be saved.
	Horizon = 90 * time.Minute
	// MaxPatients is how many unconfirmed patients a report lists.
	MaxPatients = 200
)

// Params is what one check is about.
type Params struct {
	// Day is the day checked, at midnight UTC, and AsOf the time the data is read as of: both on the
	// scenario's clock.
	Day, AsOf time.Time
}

// tableName is the placeholder the page's renderSql fills in (frontend/src/sampleQueries.ts).
var tableName = regexp.MustCompile(`\{(practices|patients|appointments|visits)\}`)

// Render puts each table's full name, as name gives it, where the SQL has a placeholder.
func Render(sql string, name func(table string) string) string {
	return tableName.ReplaceAllStringFunc(sql, func(m string) string { return name(m[1 : len(m)-1]) })
}

// SQL returns the query with `{appointments}`, `{patients}` and `{practices}` where the tables'
// names go, and every other value a literal: nothing in it varies but the day and the time.
func SQL(p Params) string {
	day := p.Day.UTC().Format(time.DateOnly)
	from := p.Day.UTC().AddDate(0, 0, -7*Weeks).Format(time.DateOnly)
	to := p.Day.UTC().AddDate(0, 0, 1).Format(time.DateOnly)
	asOf := int(p.AsOf.UTC().Sub(p.Day.UTC()).Seconds())
	r := strings.NewReplacer(
		"@DAY", day, "@FROM", from, "@TO", to, "@ASOF", strconv.Itoa(asOf), "@HORIZON", strconv.Itoa(int(Horizon.Seconds())),
		"@THRESHOLD", strconv.FormatFloat(Threshold, 'f', -1, 64), "@MINBLOCK", strconv.Itoa(MinBlock),
		"@MINDAYS", strconv.Itoa(MinBaselineDays),
	)
	return r.Replace(sqlText)
}

// sqlText is the query. @NAMES are filled in by SQL.
const sqlText = `-- Is today a normal day? For each practice's half hours still to come: today's confirmation
-- rate so far, against the median of the same half hour on the same weekday over the prior weeks,
-- both as of the same time of day. Then the patients who have not confirmed in the blocks that fall short.
WITH appt AS (
  SELECT a.patient_id, a.practice_id, a.provider,
         CAST(a.scheduled_at AS TIMESTAMP) AS sched,
         CAST(a.confirmed_at AS TIMESTAMP) AS conf,
         a.confirmation_status AS cs
  FROM {appointments} a
  WHERE a.confirmation_status IS DISTINCT FROM 'CANCELLED_BY_PATIENT'
    AND CAST(a.scheduled_at AS TIMESTAMP) >= TIMESTAMP '@FROM 00:00:00'
    AND CAST(a.scheduled_at AS TIMESTAMP) <  TIMESTAMP '@TO 00:00:00'
),
seen AS (
  SELECT *, CAST(sched AS DATE) AS d,
         hour(sched) * 60 + (minute(sched) // 30) * 30 AS tod,
         coalesce(cs = 'CONFIRMED' AND conf <= CAST(CAST(sched AS DATE) AS TIMESTAMP) + to_seconds(@ASOF), false) AS ok
  FROM appt
  WHERE dayofweek(CAST(sched AS DATE)) = dayofweek(DATE '@DAY')
),
per AS (
  SELECT practice_id, d, tod, count(*) AS n, count(*) FILTER (WHERE ok) AS c
  FROM seen GROUP BY ALL
),
base AS (
  SELECT practice_id, tod, median(c::DOUBLE / n) AS baseline, count(*) AS days
  FROM per WHERE d < DATE '@DAY' AND n >= @MINBLOCK GROUP BY ALL
),
blocks AS (
  SELECT p.practice_id, p.tod, p.n, p.c, b.baseline, coalesce(b.days, 0) AS days,
         p.tod * 60 > @ASOF AS upcoming,
         p.tod * 60 > @ASOF AND p.tod * 60 < @ASOF + @HORIZON AS watched
  FROM per p LEFT JOIN base b USING (practice_id, tod)
  WHERE p.d = DATE '@DAY'
),
judged AS (
  SELECT *, (watched AND n >= @MINBLOCK AND days >= @MINDAYS AND c::DOUBLE / n < @THRESHOLD * baseline) AS flagged
  FROM blocks
)
SELECT 'block' AS kind, j.practice_id, pr.name AS practice, j.tod, j.n, j.c AS confirmed, j.baseline, j.days AS baseline_days,
       j.upcoming, j.watched, j.flagged, NULL AS patient, NULL AS phone, NULL AS sched_min, NULL AS provider
FROM judged j JOIN {practices} pr ON pr.id = j.practice_id
UNION ALL
SELECT 'patient', s.practice_id, pr.name, s.tod, NULL, NULL, NULL, NULL, NULL, NULL, NULL,
       pt.first_name || ' ' || pt.last_name, pt.phone, hour(s.sched) * 60 + minute(s.sched), s.provider
FROM seen s
JOIN judged j ON j.practice_id = s.practice_id AND j.tod = s.tod AND j.flagged
JOIN {patients} pt ON pt.id = s.patient_id
JOIN {practices} pr ON pr.id = s.practice_id
WHERE s.d = DATE '@DAY' AND NOT s.ok
ORDER BY 1, 2, 4, 14, 12;`

// Block is one half hour of a practice.
type Block struct {
	Start        time.Time `json:"start"`
	Appointments int       `json:"appointments"`
	Confirmed    int       `json:"confirmed"`
	Rate         float64   `json:"rate"`
	// Baseline is the median rate of the same half hour over the prior weeks, as of the same time of
	// day, and null when there are too few of them to trust.
	Baseline     *float64 `json:"baseline"`
	BaselineDays int      `json:"baselineDays"`
	// Upcoming blocks start after the as-of time, Watched ones also within Horizon of it.
	Upcoming bool `json:"upcoming"`
	Watched  bool `json:"watched"`
	Flagged  bool `json:"flagged"`
}

// Patient is somebody who has not confirmed an appointment in a flagged block.
type Patient struct {
	Name        string    `json:"name"`
	Phone       string    `json:"phone"`
	ScheduledAt time.Time `json:"scheduledAt"`
	Provider    string    `json:"provider"`
}

// Alert is what a practice's flagged blocks say.
type Alert struct {
	// Rate and Baseline are over the flagged blocks: confirmed over appointments, and the
	// appointment-weighted baseline.
	Rate     float64 `json:"rate"`
	Baseline float64 `json:"baseline"`
	// Blocks are the flagged blocks' starts, in order.
	Blocks       []time.Time `json:"blocks"`
	Appointments int         `json:"appointments"`
	Confirmed    int         `json:"confirmed"`
	// Unconfirmed is how many have not confirmed, and Excess how many more than a normal day would
	// have: appointments times the baseline less the confirmed, rounded.
	Unconfirmed int `json:"unconfirmed"`
	Excess      int `json:"excess"`
	// Message is the alert as the page words it.
	Message  string    `json:"message"`
	Patients []Patient `json:"patients"`
	// PatientsShown is false when the list was cut at MaxPatients.
	Truncated bool `json:"truncated,omitempty"`
}

// Practice is one practice's day so far.
type Practice struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	// Appointments, Confirmed, Rate and Baseline are over the watched blocks (null when it has none),
	// the baseline weighted by each block's appointments.
	Appointments int      `json:"appointments"`
	Confirmed    int      `json:"confirmed"`
	Rate         *float64 `json:"rate"`
	Baseline     *float64 `json:"baseline"`
	Flagged      bool     `json:"flagged"`
	Blocks       []Block  `json:"blocks"`
	Alert        *Alert   `json:"alert"`
}

// Report is what one check found. The pipeline adds what the scenario knows to it.
type Report struct {
	// Status is "ok", "waiting" (today's appointments are not in the tables yet) or "error".
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
	// CheckedAt is the wall time the check ran, Clock the scenario's clock then, and AsOf the clock
	// the data is read as of: Clock less the time Tableflow takes.
	CheckedAt  time.Time `json:"checkedAt"`
	Clock      time.Time `json:"clock"`
	AsOf       time.Time `json:"asOf"`
	LagMinutes int       `json:"lagMinutes"`
	Freshness  string    `json:"freshness"`
	Day        string    `json:"day"`

	Threshold      float64 `json:"threshold"`
	MinBlock       int     `json:"minBlock"`
	BaselineWeeks  int     `json:"baselineWeeks"`
	HorizonMinutes int     `json:"horizonMinutes"`
	// Practices is every practice with appointments today, in id order.
	Practices []Practice `json:"practices"`
	// Flagged is how many practices have a flagged block.
	Flagged int `json:"flagged"`
	// FailureBeganAt and SinceFailureMinutes say when the scenario's failure began and how long ago it
	// was on the scenario's clock; the check itself does not know of it. Absent without a failure.
	FailureBeganAt      *time.Time `json:"failureBeganAt,omitempty"`
	SinceFailureMinutes *int       `json:"sinceFailureMinutes,omitempty"`
	Contrast            Contrast   `json:"contrast"`
	// SQL is the query as run, with {appointments}, {patients} and {practices} for the tables, for the
	// page to show in the DuckDB window.
	SQL       string `json:"sql"`
	ElapsedMs int64  `json:"elapsedMs"`
}

// Contrast sets the live check against a refresh once an hour, on the scenario's clock.
type Contrast struct {
	// LiveFlaggedAt is the scenario clock when a check first flagged something, and LiveAsOf the time
	// its data was as of. Null until then.
	LiveFlaggedAt *time.Time `json:"liveFlaggedAt"`
	LiveAsOf      *time.Time `json:"liveAsOf"`
	// HourlyNextAt is the next whole hour, when a refresh once an hour would run next. HourlyFlaggedAt is
	// the first whole hour at or after the live check's as-of time: the refresh that would first have
	// seen the same thing. Null until the live check has flagged something.
	HourlyNextAt    time.Time  `json:"hourlyNextAt"`
	HourlyFlaggedAt *time.Time `json:"hourlyFlaggedAt"`
	// GapMinutes is how much sooner the live check flagged it than the hourly one would have.
	GapMinutes *int `json:"gapMinutes"`
}

// ErrUnexpected is returned for rows that are not what the query returns.
var ErrUnexpected = errors.New("the check's result was not what the query returns")

// Parse reads the query's rows. The meta fields of the report are the caller's to fill in. A result
// with no rows is "waiting": the day's appointments are not in the tables yet.
func Parse(res query.Result, p Params) (Report, error) {
	rep := Report{
		Status: "ok", Day: p.Day.UTC().Format(time.DateOnly), AsOf: p.AsOf,
		Threshold: Threshold, MinBlock: MinBlock, BaselineWeeks: Weeks, HorizonMinutes: int(Horizon.Minutes()),
		Practices: []Practice{}, SQL: SQL(p), ElapsedMs: res.ElapsedMs,
	}
	if res.TotalRows == 0 {
		rep.Status = "waiting"
		rep.Message = "Today's appointments have not reached the tables yet."
		return rep, nil
	}
	if res.TotalRows > len(res.Rows) {
		return Report{}, fmt.Errorf("%w: %d rows, %d read", ErrUnexpected, res.TotalRows, len(res.Rows))
	}
	col := map[string]int{}
	for i, c := range res.Columns {
		col[c] = i
	}
	for _, need := range []string{"kind", "practice_id", "practice", "tod", "n", "confirmed", "baseline", "baseline_days", "upcoming", "watched", "flagged", "patient", "phone", "sched_min", "provider"} {
		if _, ok := col[need]; !ok {
			return Report{}, fmt.Errorf("%w: no column %s", ErrUnexpected, need)
		}
	}
	text := func(row []*string, name string) string {
		if c := col[name]; c < len(row) && row[c] != nil {
			return *row[c]
		}
		return ""
	}
	whole := func(row []*string, name string) (int, error) {
		v, err := strconv.Atoi(text(row, name))
		if err != nil {
			return 0, fmt.Errorf("%w: %s %q", ErrUnexpected, name, text(row, name))
		}
		return v, nil
	}
	at := func(minutes int) time.Time { return p.Day.UTC().Add(time.Duration(minutes) * time.Minute) }
	byID := map[int64]*Practice{}
	patients := map[int64]map[int][]Patient{} // practice, block
	for _, row := range res.Rows {
		id, err := strconv.ParseInt(text(row, "practice_id"), 10, 64)
		if err != nil {
			return Report{}, fmt.Errorf("%w: practice_id %q", ErrUnexpected, text(row, "practice_id"))
		}
		tod, err := whole(row, "tod")
		if err != nil {
			return Report{}, err
		}
		pr := byID[id]
		if pr == nil {
			pr = &Practice{ID: id, Name: text(row, "practice"), Blocks: []Block{}}
			byID[id] = pr
		}
		switch text(row, "kind") {
		case "block":
			n, err1 := whole(row, "n")
			c, err2 := whole(row, "confirmed")
			days, err3 := whole(row, "baseline_days")
			if err := errors.Join(err1, err2, err3); err != nil || n == 0 {
				return Report{}, fmt.Errorf("%w: a block with %d appointments: %v", ErrUnexpected, n, err)
			}
			b := Block{Start: at(tod), Appointments: n, Confirmed: c, Rate: float64(c) / float64(n), BaselineDays: days,
				Upcoming: text(row, "upcoming") == "true", Watched: text(row, "watched") == "true", Flagged: text(row, "flagged") == "true"}
			if v := text(row, "baseline"); v != "" && days >= MinBaselineDays {
				f, err := strconv.ParseFloat(v, 64)
				if err != nil || math.IsNaN(f) {
					return Report{}, fmt.Errorf("%w: baseline %q", ErrUnexpected, v)
				}
				b.Baseline = &f
			}
			pr.Blocks = append(pr.Blocks, b)
		case "patient":
			mins, err := whole(row, "sched_min")
			if err != nil {
				return Report{}, err
			}
			if patients[id] == nil {
				patients[id] = map[int][]Patient{}
			}
			patients[id][tod] = append(patients[id][tod], Patient{Name: text(row, "patient"), Phone: text(row, "phone"), ScheduledAt: at(mins), Provider: text(row, "provider")})
		default:
			return Report{}, fmt.Errorf("%w: a row of kind %q", ErrUnexpected, text(row, "kind"))
		}
	}
	for id, pr := range byID {
		summarise(pr, patients[id], p.Day)
		rep.Practices = append(rep.Practices, *pr)
	}
	sortPractices(rep.Practices)
	for _, pr := range rep.Practices {
		if pr.Flagged {
			rep.Flagged++
		}
	}
	return rep, nil
}

func sortPractices(ps []Practice) {
	for i := 1; i < len(ps); i++ {
		for j := i; j > 0 && ps[j].ID < ps[j-1].ID; j-- {
			ps[j], ps[j-1] = ps[j-1], ps[j]
		}
	}
}

// summarise fills a practice's totals over its watched blocks and, if any block is flagged, its alert.
func summarise(pr *Practice, byBlock map[int][]Patient, day time.Time) {
	var n, c, bn int
	var expected float64
	var fn, fc, fbn int
	var fexpected float64
	var flagged []time.Time
	for _, b := range pr.Blocks {
		if !b.Watched {
			continue
		}
		n, c = n+b.Appointments, c+b.Confirmed
		if b.Baseline != nil {
			bn, expected = bn+b.Appointments, expected+float64(b.Appointments)**b.Baseline
		}
		if b.Flagged {
			fn, fc = fn+b.Appointments, fc+b.Confirmed
			if b.Baseline != nil {
				fbn, fexpected = fbn+b.Appointments, fexpected+float64(b.Appointments)**b.Baseline
			}
			flagged = append(flagged, b.Start)
		}
	}
	if n > 0 {
		r := float64(c) / float64(n)
		pr.Appointments, pr.Confirmed, pr.Rate = n, c, &r
	}
	if bn > 0 {
		v := expected / float64(bn)
		pr.Baseline = &v
	}
	if len(flagged) == 0 {
		return
	}
	pr.Flagged = true
	a := &Alert{Rate: float64(fc) / float64(fn), Blocks: flagged, Appointments: fn, Confirmed: fc, Unconfirmed: fn - fc, Patients: []Patient{}}
	if fbn > 0 {
		a.Baseline = fexpected / float64(fbn)
	}
	a.Excess = max(int(math.Round(float64(fn)*a.Baseline))-fc, 0)
	for _, b := range pr.Blocks {
		if b.Flagged {
			for _, pt := range byBlock[int(b.Start.Sub(day).Minutes())] {
				if len(a.Patients) == MaxPatients {
					a.Truncated = true
					break
				}
				a.Patients = append(a.Patients, pt)
			}
		}
	}
	a.Message = fmt.Sprintf("Confirmation rate %d%% vs %d%% normal; %d patients at risk for the %s %s",
		pct(a.Rate), pct(a.Baseline), a.Unconfirmed, joinBlocks(flagged), plural(len(flagged), "block"))
	pr.Alert = a
}

func pct(f float64) int { return int(math.Round(f * 100)) }

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

// joinBlocks words block starts as "9:00 and 9:30" or "9:00, 9:30 and 10:00".
func joinBlocks(starts []time.Time) string {
	names := make([]string, len(starts))
	for i, s := range starts {
		names[i] = fmt.Sprintf("%d:%02d", s.Hour(), s.Minute())
	}
	if len(names) == 1 {
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
