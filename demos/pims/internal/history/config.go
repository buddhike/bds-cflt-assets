package history

import (
	"errors"
	"fmt"
	"time"

	"pims/internal/sim"
)

// The scale of the history. Everything that sets how much is written is a named constant here,
// so the volume can be tuned in one place (see docs/specs/design.md, "Initialise").
const (
	// Years is how far back the history reaches from its last day.
	Years = 5
	// TotalPatients is how many patients are registered in all, at the end.
	TotalPatients = 25000
	// InitialPatients are registered before the history begins: the clinic did not start with
	// the first day of the data.
	InitialPatients = 8000
	// BaseFill is the share of provider slots booked at the weekly average, before the curves
	// and the practice's own busyness. It sets the number of appointments, about 640 000 over
	// five years at the default scale.
	BaseFill = 0.40
	// MaxFill is the most a slot's chance of being booked can reach.
	MaxFill = 0.94
	// TrendPerYear is the slow upward trend of demand.
	TrendPerYear = 0.04
	// WalkInsPerDay is the average number of walk-in and emergency visits a practice sees on
	// an ordinary day. Winter adds to it.
	WalkInsPerDay = 2.0
	// EmergencyShare is the share of walk-in visits that are emergencies.
	EmergencyShare = 0.15
	// ConfirmRate is the share of reminded patients who confirm at an ordinary practice. With
	// the appointments that get no reminder it gives about 78% confirmed overall.
	ConfirmRate = 0.85
	// DemoConfirmRate is the confirmation rate of the demo practice's Tuesday-morning blocks.
	DemoConfirmRate = sim.DemoConfirmedRate
	// MonthlyChurn is the share of patients who leave the practice in a month.
	MonthlyChurn = 0.004
	// ReminderLead is how far ahead of an appointment its reminder goes out.
	ReminderLead = 48 * time.Hour
	// ReminderHour is the hour (UTC) the day's reminders go out at.
	ReminderHour = 9
)

// DemoPracticeID is the demo practice: Riverside Family Practice (Portland), the first of
// the roster and the practice a patient registered by hand belongs to. Its Tuesday mornings are
// built to be steady: from 09:00 to 10:00 UTC about 78% of its appointments (those not cancelled
// by the patient) are confirmed, week after week, bar the one outage in the history. Its
// providers are all there from the first day and all work Tuesdays, so it is never short of
// appointments to measure. The page that looks for an abnormal day measures against this practice.
const DemoPracticeID int64 = 1

// The first ids of the rows the history writes. They are far above what setup and the simulator's
// first rows use, which start at 1, and a row's id is its number in this history, so writing it
// twice is a no-op. The simulator's next id is the highest plus one.
const (
	PatientIDBase     int64 = 1_000_000 // the first id is the base plus one
	AppointmentIDBase int64 = 1_000_000
	VisitIDBase       int64 = 1_000_000
	// MRNBase is where the history's medical record numbers start, above the seed's and the
	// console's, so none collides. The simulator, which would otherwise carry on after the highest, jumps above
	// the whole range once it finds one of these (sim.HistoryMRNEnd), so a half-loaded history is safe.
	MRNBase int64 = sim.HistoryMRNBase
)

// Config says what to generate.
type Config struct {
	// Seed makes the history reproducible.
	Seed uint64
	// SimStart is the day the simulator starts. The history ends the day before.
	SimStart time.Time
	// Years, TotalPatients and InitialPatients default to the constants. Tests use less.
	Years           int
	TotalPatients   int
	InitialPatients int
}

// Defaults fills in what Config leaves zero.
func (c Config) withDefaults() Config {
	if c.Years == 0 {
		c.Years = Years
	}
	if c.TotalPatients == 0 {
		c.TotalPatients = TotalPatients
	}
	if c.InitialPatients == 0 {
		c.InitialPatients = InitialPatients
	}
	c.SimStart = time.Date(c.SimStart.Year(), c.SimStart.Month(), c.SimStart.Day(), 0, 0, 0, 0, time.UTC)
	return c
}

func (c Config) validate() error {
	switch {
	case c.SimStart.IsZero():
		return errors.New("the simulator's start date is required")
	case c.Years < 1:
		return fmt.Errorf("years must be at least 1, not %d", c.Years)
	case c.InitialPatients >= c.TotalPatients:
		return fmt.Errorf("the patients at the start (%d) must be fewer than the total (%d)", c.InitialPatients, c.TotalPatients)
	}
	return nil
}
