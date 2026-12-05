package history

import (
	"context"
	"time"
)

// Row types. A zero time is NULL.

// Patient is a registered patient.
type Patient struct {
	ID          int64
	PracticeID  int64
	MRN         string
	FirstName   string
	LastName    string
	DateOfBirth time.Time
	Sex         string
	Phone       string
	Email       string
	Address     string
	City        string
	State       string
	Postcode    string
}

// Appointment is a booked appointment with its final outcome: the history holds no appointment
// that is still to come.
type Appointment struct {
	ID              int64
	PatientID       int64
	PracticeID      int64
	Provider        string
	Department      string
	ScheduledAt     time.Time
	DurationMinutes int
	Reason          string
	Type            string
	Status          string
	ReminderSentAt  time.Time
	Confirmation    string
	ConfirmedAt     time.Time
}

// Visit is a patient seen. AppointmentID is zero for a walk-in or an emergency.
type Visit struct {
	ID            int64
	PatientID     int64
	PracticeID    int64
	AppointmentID int64
	Type          string
	Provider      string
	Department    string
	Reason        string
	CheckIn       time.Time
	CheckOut      time.Time
	Diagnosis     string
}

// Month is the rows of one calendar month, patients first: an appointment names a patient
// registered by then, and a visit an appointment of the same month.
type Month struct {
	// Label is the month, like 2022-03.
	Label        string
	Patients     []Patient
	Appointments []Appointment
	Visits       []Visit
}

// Rows is how many rows the month holds.
func (m Month) Rows() int { return len(m.Patients) + len(m.Appointments) + len(m.Visits) }

// Sink is where the rows go. Every write is idempotent: a row whose id is there is left alone.
// RowCounts is a number of rows of each table.
type RowCounts struct{ Patients, Appointments, Visits int64 }

type Sink interface {
	// EnsurePractices writes the practices of the roster that are missing.
	EnsurePractices(ctx context.Context) error
	WritePatients(ctx context.Context, rows []Patient) error
	WriteAppointments(ctx context.Context, rows []Appointment) error
	WriteVisits(ctx context.Context, rows []Visit) error
	// ReserveIDs makes the next generated id of each table (the console's and the simulator's) come after the
	// last id the history uses, so a row someone writes while it loads never takes the id of a row it
	// has still to write: INSERT IGNORE would drop that row without a word. A counter ends at the larger of
	// the number asked for and the table's highest id plus one (MySQL 8.x compares with the rows).
	ReserveIDs(ctx context.Context, patients, appointments, visits int64) error
	// CountRows says how many rows each table holds in the history's id range: the first n ids after
	// the history's base, n being what the plan has for the table. INSERT IGNORE turns a clash or a
	// refused row into a warning, so this is how a load learns that it is short.
	CountRows(ctx context.Context, patients, appointments, visits int64) (RowCounts, error)
	// Earliest is the earliest business time already in the appointments and visits: zero when
	// they are empty. The history must end before it, so it never meets a row of the seed.
	Earliest(ctx context.Context) (time.Time, error)
}
