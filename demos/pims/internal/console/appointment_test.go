package console

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"pims/internal/sim"
)

// testDay is a Monday about a year ahead: inside what can be booked, and clear of
// anything the simulator books.
var testDay = func() string {
	d := time.Now().UTC().AddDate(1, 0, 0)
	for d.Weekday() != time.Monday {
		d = d.AddDate(0, 0, 1)
	}
	return d.Format(time.DateOnly)
}()

// dayAt is the day n days after testDay: 1 is a Tuesday, 5 a Saturday.
func dayAt(n int) string {
	d, _ := time.Parse(time.DateOnly, testDay)
	return d.AddDate(0, 0, n).Format(time.DateOnly)
}

// weekdayAt is the nth business day from testDay.
func weekdayAt(n int) string { return dayAt(n + 2*(n/5)) }

func validAppointment() AppointmentInput {
	return AppointmentInput{
		Provider:        sim.Providers()[0].Name,
		ScheduledAt:     testDay + "T09:00",
		DurationMinutes: 15,
		Reason:          "Annual check-up",
	}
}

func TestAppointmentCleanAccepts(t *testing.T) {
	in := validAppointment()
	in.Provider = " " + in.Provider + " "
	in.Reason = "  "
	b, err := in.clean()
	if err != nil {
		t.Fatalf("clean: %v", err)
	}
	if b.provider != sim.Providers()[0].Name || b.department != sim.Providers()[0].Department {
		t.Errorf("provider and department = %q, %q", b.provider, b.department)
	}
	start, _ := time.Parse(timeLayout, testDay+"T09:00")
	if !b.start.Equal(start) || !b.end().Equal(start.Add(15*time.Minute)) {
		t.Errorf("start = %v, end = %v", b.start, b.end())
	}
	if b.reason != "" {
		t.Errorf("reason = %q, want it trimmed to nothing", b.reason)
	}
}

func TestAppointmentCleanRejects(t *testing.T) {
	tests := []struct {
		name   string
		change func(*AppointmentInput)
		want   string
	}{
		{"unknown provider", func(a *AppointmentInput) { a.Provider = "Dr Nobody" }, "provider must be one of"},
		{"the emergency desk takes no appointments", func(a *AppointmentInput) { a.Provider = "Dr Elena Petrova" }, "provider must be one of"},
		{"no time", func(a *AppointmentInput) { a.ScheduledAt = "" }, "time must be a date and time"},
		{"time with a zone", func(a *AppointmentInput) { a.ScheduledAt = testDay + "T09:00:00Z" }, "time must be a date and time"},
		{"off the slot grid", func(a *AppointmentInput) { a.ScheduledAt = testDay + "T09:10" }, "clinic is open"},
		{"before opening", func(a *AppointmentInput) { a.ScheduledAt = testDay + "T07:45" }, "clinic is open"},
		{"runs past closing", func(a *AppointmentInput) { a.ScheduledAt = testDay + "T16:45"; a.DurationMinutes = 30 }, "clinic is open"},
		{"weekend", func(a *AppointmentInput) { a.ScheduledAt = dayAt(5) + "T09:00" }, "clinic is open"},
		{"hours are checked beside other problems", func(a *AppointmentInput) { a.Provider = "x"; a.ScheduledAt = dayAt(5) + "T09:00" }, "clinic is open"},
		{"zero minutes", func(a *AppointmentInput) { a.DurationMinutes = 0 }, "duration must be"},
		{"off the slot length", func(a *AppointmentInput) { a.DurationMinutes = 20 }, "duration must be"},
		{"too long", func(a *AppointmentInput) { a.DurationMinutes = 75 }, "duration must be"},
		// 2^53 + 15 minutes, in nanoseconds, wraps an int64 to exactly 15 minutes.
		{"so many minutes that the length overflows", func(a *AppointmentInput) { a.DurationMinutes = 1<<53 + 15 }, "duration must be"},
		{"negative", func(a *AppointmentInput) { a.DurationMinutes = -15 }, "duration must be"},
		{"long reason", func(a *AppointmentInput) { a.Reason = strings.Repeat("r", 256) }, "reason is longer than 255"},
		{"booked as cancelled", func(a *AppointmentInput) { a.Status = "CANCELLED" }, "booked as scheduled"},
		{"status the console cannot set", func(a *AppointmentInput) { a.Status = "COMPLETED" }, "status can only be set"},
		{"unknown status", func(a *AppointmentInput) { a.Status = "later" }, "status can only be set"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := validAppointment()
			tt.change(&in)
			_, err := in.clean()
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %q, want it to say %q", err, tt.want)
			}
		})
	}
}

func TestAppointmentCleanAcceptsScheduledInAnyCase(t *testing.T) {
	for _, status := range []string{"", "SCHEDULED", "scheduled"} {
		in := validAppointment()
		in.Status = status
		if _, err := in.clean(); err != nil {
			t.Errorf("status %q: %v", status, err)
		}
	}
}

func TestBookingConflictNamesTheRuleBroken(t *testing.T) {
	dup := func(msg string) error {
		return fmt.Errorf("insert: %w", &mysql.MySQLError{Number: mysqlDuplicateEntry, Message: msg})
	}
	for _, tt := range []struct{ msg, want string }{
		// MariaDB and MySQL before 8.0.19 name the key alone; later MySQL puts the table before it.
		{"Duplicate entry '7-2030-01-07' for key 'uq_appointments_patient_day'", "already has an appointment that day"},
		{"Duplicate entry '7-2030-01-07' for key 'appointments.uq_appointments_patient_day'", "already has an appointment that day"},
		{"Duplicate entry 'Dr X-2030-01-07 09:00:00' for key 'uq_appointments_provider_slot'", "provider is already booked at that time"},
		{"Duplicate entry 'Dr X-2030-01-07 09:00:00' for key 'appointments.uq_appointments_provider_slot'", "provider is already booked at that time"},
	} {
		err := bookingConflict(dup(tt.msg))
		if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%q: err = %v, want a conflict saying %q", tt.msg, err, tt.want)
		}
		if strings.Contains(err.Error(), "Dr X") || strings.Contains(err.Error(), "2030") {
			t.Errorf("%q: the answer repeats what the database said: %v", tt.msg, err)
		}
	}
	// Anything else is not the booking's doing, and is left to be reported as a failure.
	for _, err := range []error{
		dup("Duplicate entry 'M1' for key 'uq_patients_mrn'"),
		&mysql.MySQLError{Number: 1452, Message: "foreign key"},
		errors.New("connection reset"),
		nil,
	} {
		if got := bookingConflict(err); got != nil {
			t.Errorf("bookingConflict(%v) = %v, want nil", err, got)
		}
	}
}
