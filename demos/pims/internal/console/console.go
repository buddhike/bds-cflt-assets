// Package console is the backend of the UI's console. It registers patients,
// finds them by medical record number (MRN), edits them, and books and edits
// appointments by hand, in the tables the simulator writes to. It also makes up
// fake data for the console's forms, from the same sources as the simulator.
package console

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Errors a caller can tell apart with errors.Is. Each carries a message meant
// for the person using the console.
var (
	// ErrInvalid means the request breaks a rule on its own: a missing name, a
	// time outside clinic hours.
	ErrInvalid = errors.New("invalid request")
	// ErrNotFound means no patient or appointment has the given MRN or id.
	ErrNotFound = errors.New("not found")
	// ErrConflict means the request is fine but the clinic's records stop it: a
	// double booking, an appointment that is no longer scheduled.
	ErrConflict = errors.New("conflicting records")
)

// problem is an error whose text is the message and which matches one of the
// sentinel errors above.
type problem struct {
	kind error
	msg  string
}

func (p *problem) Error() string        { return p.msg }
func (p *problem) Is(target error) bool { return target == p.kind }

func invalid(format string, a ...any) error { return &problem{ErrInvalid, fmt.Sprintf(format, a...)} }
func notFound(format string, a ...any) error {
	return &problem{ErrNotFound, fmt.Sprintf(format, a...)}
}
func conflict(format string, a ...any) error { return &problem{ErrConflict, fmt.Sprintf(format, a...)} }

// problems collects what is wrong with a request, so the person fixes it in
// one go.
type problems []string

func (p *problems) add(format string, a ...any) { *p = append(*p, fmt.Sprintf(format, a...)) }

func (p problems) err() error {
	if len(p) == 0 {
		return nil
	}
	return invalid("%s", strings.Join(p, "; "))
}

// text checks a free-text field, which is limited to max characters, as the
// column is.
func (p *problems) text(name, value string, max int, required bool) {
	switch {
	case value == "" && required:
		p.add("%s is required", name)
	case !utf8.ValidString(value):
		// MySQL would refuse it, and its message repeats part of the value.
		p.add("%s is not valid text", name)
	case utf8.RuneCountInString(value) > max:
		p.add("%s is longer than %d characters", name, max)
	case strings.ContainsFunc(value, unicode.IsControl):
		p.add("%s has a control character in it", name)
	}
}

// afterWrite returns the context to read back what was just written with. The
// write has happened, so the caller giving up meanwhile must not turn it into an
// error: the person would try again and be told the record exists.
func afterWrite(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

// gate is a lock that a waiting caller can give up on: a mutex would hold a
// request past its deadline while the holder waits on a stalled database.
type gate chan struct{}

func newGate() gate { return make(gate, 1) }

// acquire takes the gate, or returns ctx's error if ctx ends first.
func (g gate) acquire(ctx context.Context) error {
	select {
	case g <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g gate) release() { <-g }

var mrnPattern = regexp.MustCompile(`^[A-Z0-9]{1,16}$`)

// NormalizeMRN returns mrn as the database holds it: trimmed and in capitals.
func NormalizeMRN(mrn string) (string, error) {
	mrn = strings.ToUpper(strings.TrimSpace(mrn))
	if !mrnPattern.MatchString(mrn) {
		return "", invalid("an MRN is up to 16 letters and digits")
	}
	return mrn, nil
}

// Service is what the console does with the clinic's records. MySQL is the real
// one. Every method that takes an MRN accepts it as typed and normalises it.
type Service interface {
	// FakePatient makes up the details of a new patient.
	FakePatient() PatientInput
	// CreatePatient registers a patient and gives them the next MRN.
	CreatePatient(ctx context.Context, in PatientInput) (Patient, error)
	// FindPatient returns the patient with the MRN, or ErrNotFound.
	FindPatient(ctx context.Context, mrn string) (Patient, error)
	// UpdatePatient replaces the patient's details; the MRN stays.
	UpdatePatient(ctx context.Context, mrn string, in PatientInput) (Patient, error)

	// FakeAppointment makes up a booking the clinic's rules allow for the patient.
	FakeAppointment(ctx context.Context, mrn string) (AppointmentInput, error)
	// Appointments lists the patient's appointments, the latest first.
	Appointments(ctx context.Context, mrn string) ([]Appointment, error)
	// CreateAppointment books an appointment for the patient.
	CreateAppointment(ctx context.Context, mrn string, in AppointmentInput) (Appointment, error)
	// UpdateAppointment changes a scheduled appointment, or cancels it.
	UpdateAppointment(ctx context.Context, id int64, in AppointmentInput) (Appointment, error)
}

var _ Service = (*MySQL)(nil)
