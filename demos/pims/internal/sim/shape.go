package sim

import "time"

// The shape of a day's confirmations. A reminder goes out two days before an appointment and about
// a third of the patients answer it before the day. A batch of same-day reminders then goes out at
// the practice's batch time, and the rest of those who confirm answer it within minutes. The Initialise
// step's history (internal/history) and the "Normal day?" scenario (scenario.go) both draw from
// these, so the baseline the page measures against is the shape the scenario plays.
//
// Everything is on the simulator's clock (UTC); a practice's time zone says only where it is.

const (
	// SameDayLead is how far ahead of the same-day batch an appointment must start to be in it: one
	// hour, so the patient has time to answer and to come.
	SameDayLead = time.Hour
	// DemoPreDayRate is the share of the demo practice's non-cancelled appointments on a Tuesday
	// morning that are confirmed before the day starts, from the reminder of two days before.
	DemoPreDayRate = 0.31
	// DemoConfirmedRate is the share confirmed in all once the same-day batch has been answered.
	DemoConfirmedRate = 0.78
)

// SameDayBatch is the time of day (from midnight) the practice's same-day reminders go out. The
// demo practice's is 08:00, which is what the scenario's failure suppresses. The others are between
// 07:30 and 08:30, so the baseline by half hour differs a little from practice to practice.
func SameDayBatch(practiceID int64) time.Duration {
	if practiceID == DefaultPracticeID {
		return 8 * time.Hour
	}
	return 7*time.Hour + 30*time.Minute + time.Duration(practiceID*7%3)*30*time.Minute
}

// PreDayShare is the share of those who will confirm an appointment at the hour who do so before
// the day, at the practice. The demo practice's is the same all day, DemoPreDayRate over
// DemoConfirmedRate; the others vary around it by practice and, slightly, by hour.
func PreDayShare(practiceID int64, hour int) float64 {
	if practiceID == DefaultPracticeID {
		return DemoPreDayRate / DemoConfirmedRate
	}
	wobble := float64(practiceID*13%9)/8 - 0.5 // -0.5 to 0.5, fixed by the practice
	return DemoPreDayRate/DemoConfirmedRate + 0.10*wobble + 0.012*float64(hour-12)
}

// InSameDayBatch reports whether an appointment at start is reminded again on the day, by the
// batch of its practice: it begins at least SameDayLead after the batch goes out.
func InSameDayBatch(practiceID int64, start time.Time) bool {
	day := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	return !start.Before(day.Add(SameDayBatch(practiceID) + SameDayLead))
}
