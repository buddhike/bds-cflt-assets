package history

import "time"

// Clinic hours, as the simulator's: 08:00 to 17:00 UTC in 15-minute slots.
const (
	openHour     = 8
	closeHour    = 17
	slotMinutes  = 15
	slotsPerHour = 60 / slotMinutes
	slotsPerDay  = (closeHour - openHour) * slotsPerHour
)

func midnight(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// nthWeekday is the n-th (1-based) given weekday of a month; n of -1 is the last.
func nthWeekday(year int, month time.Month, wd time.Weekday, n int) time.Time {
	if n > 0 {
		d := time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)
		for d.Weekday() != wd {
			d = d.AddDate(0, 0, 1)
		}
		return d.AddDate(0, 0, 7*(n-1))
	}
	d := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC)
	for d.Weekday() != wd {
		d = d.AddDate(0, 0, -1)
	}
	return d
}

// observed moves a fixed-date holiday that falls on a weekend to the nearest weekday, as US
// federal holidays are.
func observed(d time.Time) time.Time {
	switch d.Weekday() {
	case time.Saturday:
		return d.AddDate(0, 0, -1)
	case time.Sunday:
		return d.AddDate(0, 0, 1)
	}
	return d
}

// holidays returns the days the practices are closed for a public holiday in a year: the
// US federal holidays, and the day after Thanksgiving.
func holidays(year int) map[time.Time]bool {
	utc := func(m time.Month, d int) time.Time { return time.Date(year, m, d, 0, 0, 0, 0, time.UTC) }
	out := map[time.Time]bool{}
	add := func(d time.Time) { out[d] = true }
	add(observed(utc(time.January, 1)))
	add(nthWeekday(year, time.January, time.Monday, 3))  // Martin Luther King Jr. Day
	add(nthWeekday(year, time.February, time.Monday, 3)) // Presidents' Day
	add(nthWeekday(year, time.May, time.Monday, -1))     // Memorial Day
	if year >= 2021 {
		add(observed(utc(time.June, 19))) // Juneteenth
	}
	add(observed(utc(time.July, 4)))
	add(nthWeekday(year, time.September, time.Monday, 1)) // Labor Day
	add(observed(utc(time.November, 11)))                 // Veterans Day
	thanks := nthWeekday(year, time.November, time.Thursday, 4)
	add(thanks)
	add(thanks.AddDate(0, 0, 1))
	add(observed(utc(time.December, 25)))
	return out
}

// calendar answers whether a practice is open on a day.
type calendar struct{ byYear map[int]map[time.Time]bool }

func newCalendar() *calendar { return &calendar{byYear: map[int]map[time.Time]bool{}} }

func (c *calendar) holiday(d time.Time) bool {
	y := d.Year()
	h, ok := c.byYear[y]
	if !ok {
		h = holidays(y)
		c.byYear[y] = h
	}
	// A holiday observed on 1 January may fall in the year before.
	if d.Month() == time.December && d.Day() == 31 {
		if next := holidays(y + 1); next[d] {
			return true
		}
	}
	return h[d]
}

// open reports whether the practices are open on day d: a weekday that is not a holiday.
func (c *calendar) open(d time.Time) bool {
	return d.Weekday() != time.Saturday && d.Weekday() != time.Sunday && !c.holiday(d)
}

// hourCurve is how busy each hour of the day is, from 08:00: busy mornings, a dip at lunch,
// a lighter late afternoon.
var hourCurve = [closeHour - openHour]float64{0.88, 1.0, 1.0, 0.92, 0.5, 0.78, 0.9, 0.84, 0.58}

// weekdayCurve is how busy each weekday is: Monday is the busiest, Friday the quietest.
var weekdayCurve = map[time.Weekday]float64{
	time.Monday: 1.3, time.Tuesday: 1.04, time.Wednesday: 0.86, time.Thursday: 0.9, time.Friday: 0.74,
}

// slotDemand is the relative demand for the slot of an hour on a weekday: the product of the
// two curves, with the morning peak of Monday and Tuesday and the thin Friday afternoon on top.
func slotDemand(wd time.Weekday, hour int) float64 {
	d := weekdayCurve[wd] * hourCurve[hour-openHour]
	switch {
	case (wd == time.Monday || wd == time.Tuesday) && hour >= 9 && hour <= 11:
		d *= 1.22
	case wd == time.Friday && hour >= 13:
		d *= 0.55
	}
	return d
}

// seasonFactor is demand by month: a lull in July and August, and a busy winter. Between
// Christmas and the new year it is thin.
func seasonFactor(d time.Time) float64 {
	f := [...]float64{0, 1.08, 1.08, 1.0, 1.0, 1.0, 0.95, 0.86, 0.86, 1.02, 1.03, 1.0, 0.94}[d.Month()]
	if (d.Month() == time.December && d.Day() >= 24) || (d.Month() == time.January && d.Day() <= 2) {
		f *= 0.62
	}
	return f
}

// winter is the strength of the respiratory season, from 0 to 1: it shows in walk-ins, in
// urgent appointments and in the diagnoses.
func winter(m time.Month) float64 {
	switch m {
	case time.December, time.January:
		return 1
	case time.February:
		return 0.8
	case time.November, time.March:
		return 0.3
	}
	return 0
}

// hourSum is the total of hourCurve, for drawing an hour by its weight.
var hourSum = func() (s float64) {
	for _, w := range hourCurve {
		s += w
	}
	return s
}()
