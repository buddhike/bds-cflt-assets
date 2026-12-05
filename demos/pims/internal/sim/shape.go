package sim

import (
	"math"
	"time"
)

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

// How the patients of a same-day batch answer. A batch's reminders go out within BatchJitter of its time. Most
// patients who answer do so AnswerMin to AnswerMin+AnswerSpan after their reminder, and a few
// (AnswerTailShare) take AnswerTailMin to AnswerTailMin+AnswerTailSpan. The history draws each patient's
// answer at random from this; the scenario takes the same distribution at evenly spread quantiles
// (AnswerDelay), so one day's block follows the baseline's shape instead of straying from it by chance,
// which a single day, unlike the median of many, would do now and then.
const (
	BatchJitter     = 2 * time.Minute
	AnswerMin       = time.Minute
	AnswerSpan      = 7 * time.Minute
	AnswerTailShare = 0.04
	AnswerTailMin   = 10 * time.Minute
	AnswerTailSpan  = 35 * time.Minute
)

// AnswerDelay is how long after the reminder the patient at quantile q (0 up to but not including 1) of
// the answers answers.
func AnswerDelay(q float64) time.Duration {
	q = min(max(q, 0), math.Nextafter(1, 0))
	if split := 1 - AnswerTailShare; q >= split {
		return AnswerTailMin + time.Duration((q-split)/AnswerTailShare*float64(AnswerTailSpan))
	} else {
		return AnswerMin + time.Duration(q/split*float64(AnswerSpan))
	}
}

// ConfirmedRate is the share of a practice's appointments that end confirmed once the batch is answered: the
// demo practice's DemoConfirmedRate, and for the others a little either side of it, fixed by the practice. The
// history's ordinary practices land there too (history.ConfirmRate over the reminders sent).
func ConfirmedRate(practiceID int64) float64 {
	if practiceID == DefaultPracticeID {
		return DemoConfirmedRate
	}
	return DemoConfirmedRate + float64(practiceID*5%7-3)*0.01
}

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
