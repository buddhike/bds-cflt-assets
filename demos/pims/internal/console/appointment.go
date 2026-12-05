package console

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"pims/internal/sim"
)

// timeLayout is how appointment times travel: a clinic time with no zone, which
// is what an HTML datetime-local field holds. The clinic's clock is UTC.
const timeLayout = "2006-01-02T15:04"

const (
	// maxAppointments bounds the list of one patient's appointments.
	maxAppointments = 50
	// maxDuration is the longest appointment the console books. The provider check
	// relies on it to look only at appointments that could reach the new one.
	maxDuration = time.Hour
	// maxAheadYears is how far ahead an appointment can be booked.
	maxAheadYears = 2
)

// AppointmentInput is what a person fills in to book or edit an appointment.
type AppointmentInput struct {
	// Provider is a name from sim.Providers; the department follows from it.
	Provider string `json:"provider"`
	// ScheduledAt is a clinic time like 2030-01-31T09:15, on a 15-minute slot.
	ScheduledAt     string `json:"scheduledAt"`
	DurationMinutes int    `json:"durationMinutes"`
	Reason          string `json:"reason"`
	// Status is read by an update only. CANCELLED cancels the appointment and nothing
	// else in the input is looked at; empty or SCHEDULED changes it to what the rest says.
	Status string `json:"status,omitempty"`
}

// Appointment is a booked appointment.
type Appointment struct {
	ID              int64     `json:"id"`
	PatientID       int64     `json:"patientId"`
	Provider        string    `json:"provider"`
	Department      string    `json:"department"`
	ScheduledAt     string    `json:"scheduledAt"`
	DurationMinutes int       `json:"durationMinutes"`
	Reason          string    `json:"reason"`
	Status          string    `json:"status"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

// booking is an AppointmentInput that passed its own checks.
type booking struct {
	provider   string
	department string
	practice   int64
	start      time.Time
	duration   time.Duration
	reason     string
}

func (b booking) end() time.Time { return b.start.Add(b.duration) }

// clean checks what can be checked without the database: the provider, the
// length, the time against clinic hours, and the status.
func (in AppointmentInput) clean() (booking, error) {
	var (
		p problems
		b booking
	)
	in.Provider = strings.TrimSpace(in.Provider)
	in.ScheduledAt = strings.TrimSpace(in.ScheduledAt)
	in.Reason = strings.TrimSpace(in.Reason)

	prov, ok := sim.LookupProvider(in.Provider)
	if !ok {
		p.add("provider must be one of the clinic's providers")
	}
	b.provider, b.department, b.practice, b.reason = in.Provider, prov.Department, prov.PracticeID, in.Reason
	p.text("reason", in.Reason, 255, false)

	// The minutes are range-checked before they become a Duration, which a huge
	// number would overflow into a valid length.
	durationOK := in.DurationMinutes >= int(sim.SlotLength/time.Minute) && in.DurationMinutes <= int(maxDuration/time.Minute) &&
		in.DurationMinutes%int(sim.SlotLength/time.Minute) == 0
	if durationOK {
		b.duration = time.Duration(in.DurationMinutes) * time.Minute
	} else {
		p.add("duration must be 15, 30, 45 or 60 minutes")
	}

	if at, err := time.ParseInLocation(timeLayout, in.ScheduledAt, time.UTC); err != nil {
		p.add("time must be a date and time like 2030-01-31T09:15")
	} else {
		b.start = at
		if durationOK && !sim.WithinClinicHours(at, b.duration) {
			p.add("the clinic is open on weekdays from 08:00 to 17:00, and books in %d-minute slots that end by closing time", int(sim.SlotLength/time.Minute))
		}
	}

	switch strings.ToUpper(strings.TrimSpace(in.Status)) {
	case "", sim.StatusScheduled:
	case sim.StatusCancelled:
		// An update that cancels never gets here.
		p.add("an appointment is booked as scheduled; cancel it by updating it")
	default:
		p.add("status can only be set to SCHEDULED or CANCELLED")
	}
	return b, p.err()
}

// checkWindow refuses a time that has passed, or is too far ahead to be a real
// booking (and, at the far end, outside what the database stores).
func (m *MySQL) checkWindow(start time.Time) error {
	now := m.now()
	if start.Before(now) {
		return invalid("that time has already passed")
	}
	if start.After(now.AddDate(maxAheadYears, 0, 0)) {
		return invalid("appointments can be booked up to %d years ahead", maxAheadYears)
	}
	return nil
}

// querier is the part of *sql.DB and *sql.Tx the checks need.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// existing describes the appointment being changed, for checkSlot. Its own row is
// left out of the checks, and the provider's time is not checked when the change
// leaves it alone, so an edit of the reason is not refused for a clash that was
// there before. The zero value is a new booking.
type existing struct {
	id int64
	// sameSlot is set when the provider, start and length are the appointment's own.
	sameSlot bool
}

// statusText is a status as a sentence has it: "no show", "checked in".
func statusText(status string) string { return strings.ToLower(strings.ReplaceAll(status, "_", " ")) }

// checkSlot applies the clinic's rules to a booking for a patient: one
// appointment per patient per day, and no provider booked over another
// appointment. It returns an ErrConflict error when a rule stops the booking.
//
// A cancelled or no-show appointment frees the provider's time, but its exact
// start stays held by the schema's unique key on provider and start, so the
// check refuses that start too.
//
// Writers that go through bookGate cannot race each other past this check. The
// simulator does not take it, and it books from its own copy of the day, so a
// console booking and a simulated one with different starts could still overlap.
// Equal starts and the patient's day are stopped by the schema's unique keys.
func checkSlot(ctx context.Context, q querier, patientID int64, b booking, ex existing) error {
	var n int
	err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM appointments WHERE patient_id = ? AND appointment_date = ? AND id <> ?`,
		patientID, b.start.Format(time.DateOnly), ex.id).Scan(&n)
	if err != nil {
		return fmt.Errorf("check the patient's day: %w", err)
	}
	if n > 0 {
		return conflict("this patient already has an appointment on %s", b.start.Format(time.DateOnly))
	}
	if ex.sameSlot {
		return nil
	}
	// An appointment that overlaps the new one starts after this, whatever its length.
	err = q.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM appointments
		WHERE provider = ? AND id <> ? AND status IN ('SCHEDULED', 'CHECKED_IN', 'COMPLETED')
		  AND scheduled_at > ? AND scheduled_at < ? AND scheduled_at + INTERVAL duration_minutes MINUTE > ?`,
		b.provider, ex.id, b.start.Add(-maxDuration), b.end(), b.start).Scan(&n)
	if err != nil {
		return fmt.Errorf("check the provider's time: %w", err)
	}
	if n > 0 {
		return conflict("%s is already booked between %s and %s", b.provider, b.start.Format("15:04"), b.end().Format("15:04"))
	}
	var status string
	err = q.QueryRowContext(ctx,
		`SELECT status FROM appointments WHERE provider = ? AND scheduled_at = ? AND id <> ? LIMIT 1`,
		b.provider, b.start, ex.id).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check the provider's start time: %w", err)
	}
	return conflict("%s has a %s appointment at %s that still holds that start time; choose another time", b.provider, statusText(status), b.start.Format("15:04"))
}

// bookingConflict turns a duplicate-key error from the appointments table into an
// ErrConflict error that says which rule it broke. Any other error is nil.
func bookingConflict(err error) error {
	var me *mysql.MySQLError
	if !errors.As(err, &me) || me.Number != mysqlDuplicateEntry {
		return nil
	}
	switch {
	case strings.Contains(me.Message, "uq_appointments_patient_day"):
		return conflict("this patient already has an appointment that day")
	case strings.Contains(me.Message, "uq_appointments_provider_slot"):
		return conflict("the provider is already booked at that time")
	}
	return nil
}

// FakeAppointment makes up a booking for the patient: a provider, a reason and
// a slot the clinic's rules allow, so that it can be saved as it is.
func (m *MySQL) FakeAppointment(ctx context.Context, mrn string) (AppointmentInput, error) {
	patient, err := m.FindPatient(ctx, mrn)
	if err != nil {
		return AppointmentInput{}, err
	}
	for range 25 {
		prov := m.faker.Provider()
		d := m.faker.Duration(prov.Department)
		b := booking{provider: prov.Name, department: prov.Department, start: m.faker.Slot(m.now(), d), duration: d}
		switch err := checkSlot(ctx, m.db, patient.ID, b, existing{}); {
		case errors.Is(err, ErrConflict):
			continue
		case err != nil:
			return AppointmentInput{}, err
		}
		return AppointmentInput{
			Provider:        b.provider,
			ScheduledAt:     b.start.Format(timeLayout),
			DurationMinutes: int(d / time.Minute),
			Reason:          m.faker.Reason(prov.Department),
		}, nil
	}
	return AppointmentInput{}, conflict("no free slot turned up for this patient; try again")
}

// Appointments lists the patient's appointments, the latest first, up to
// maxAppointments of them.
func (m *MySQL) Appointments(ctx context.Context, mrn string) ([]Appointment, error) {
	patient, err := m.FindPatient(ctx, mrn)
	if err != nil {
		return nil, err
	}
	rows, err := m.db.QueryContext(ctx, appointmentSelect+`WHERE patient_id = ? ORDER BY scheduled_at DESC LIMIT ?`, patient.ID, maxAppointments)
	if err != nil {
		return nil, fmt.Errorf("list appointments: %w", err)
	}
	defer rows.Close()
	out := []Appointment{}
	for rows.Next() {
		a, err := scanAppointment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list appointments: %w", err)
	}
	return out, nil
}

// CreateAppointment books an appointment for the patient with the given MRN.
func (m *MySQL) CreateAppointment(ctx context.Context, mrn string, in AppointmentInput) (Appointment, error) {
	b, err := in.clean()
	if err != nil {
		return Appointment{}, err
	}
	if err := m.checkWindow(b.start); err != nil {
		return Appointment{}, err
	}
	patient, err := m.FindPatient(ctx, mrn)
	if err != nil {
		return Appointment{}, err
	}
	id, err := m.insertAppointment(ctx, patient.ID, b)
	if err != nil {
		return Appointment{}, err
	}
	ctx, cancel := afterWrite(ctx)
	defer cancel()
	return m.appointment(ctx, id)
}

// insertAppointment checks the rules and writes, with no other booking
// in between.
func (m *MySQL) insertAppointment(ctx context.Context, patientID int64, b booking) (int64, error) {
	if err := m.bookGate.acquire(ctx); err != nil {
		return 0, err
	}
	defer m.bookGate.release()
	if err := checkSlot(ctx, m.db, patientID, b, existing{}); err != nil {
		return 0, err
	}
	if err := ensurePractice(ctx, m.db, b.practice); err != nil {
		return 0, err
	}
	res, err := m.db.ExecContext(ctx, `
		INSERT INTO appointments (patient_id, practice_id, provider, department, scheduled_at, appointment_date, duration_minutes, reason, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		patientID, b.practice, b.provider, b.department, b.start, b.start.Format(time.DateOnly), int(b.duration/time.Minute), nullString(b.reason), sim.StatusScheduled)
	if err != nil {
		if c := bookingConflict(err); c != nil {
			return 0, c
		}
		return 0, fmt.Errorf("insert appointment: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("read the new appointment's id: %w", err)
	}
	return id, nil
}

// UpdateAppointment changes a scheduled appointment, or cancels it. Once the
// patient has checked in, the appointment follows their visit and is no longer
// the console's to change.
//
// A cancellation changes the status and nothing else, whatever the rest of the
// input says.
func (m *MySQL) UpdateAppointment(ctx context.Context, id int64, in AppointmentInput) (Appointment, error) {
	cancel := strings.EqualFold(strings.TrimSpace(in.Status), sim.StatusCancelled)
	var b booking
	if !cancel {
		var err error
		if b, err = in.clean(); err != nil {
			return Appointment{}, err
		}
	}
	if err := m.changeAppointment(ctx, id, b, cancel); err != nil {
		return Appointment{}, err
	}
	ctx, done := afterWrite(ctx)
	defer done()
	return m.appointment(ctx, id)
}

func (m *MySQL) changeAppointment(ctx context.Context, id int64, b booking, cancel bool) error {
	if err := m.bookGate.acquire(ctx); err != nil {
		return err
	}
	defer m.bookGate.release()
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed

	// The lock keeps the simulator from checking the patient in between the status
	// being read here and the row being written.
	var (
		cur       booking
		patientID int64
		status    string
		minutes   int
	)
	err = tx.QueryRowContext(ctx,
		`SELECT patient_id, provider, scheduled_at, duration_minutes, status FROM appointments WHERE id = ? FOR UPDATE`, id).
		Scan(&patientID, &cur.provider, &cur.start, &minutes, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound("no appointment has id %d", id)
	}
	if err != nil {
		return fmt.Errorf("read appointment: %w", err)
	}
	if status != sim.StatusScheduled {
		return conflict("appointment %d is %s, and only a scheduled appointment can be changed", id, statusText(status))
	}

	if cancel {
		// The same two columns as the simulator's CancelAppointment, so a query on the
		// confirmation rate counts a console cancellation like any other.
		_, err = tx.ExecContext(ctx, `UPDATE appointments SET status = ?, confirmation_status = ? WHERE id = ?`,
			sim.StatusCancelled, sim.ConfirmationCancelledByPatient, id)
	} else {
		cur.duration = time.Duration(minutes) * time.Minute
		sameStart := b.start.Equal(cur.start)
		if !sameStart {
			if err := m.checkWindow(b.start); err != nil {
				return err
			}
		}
		ex := existing{id: id, sameSlot: sameStart && b.provider == cur.provider && b.duration == cur.duration}
		if err := checkSlot(ctx, tx, patientID, b, ex); err != nil {
			return err
		}
		if err = ensurePractice(ctx, tx, b.practice); err != nil {
			return err
		}
		// The practice follows the provider.
		const update = `
			UPDATE appointments SET practice_id = ?, provider = ?, department = ?, scheduled_at = ?, appointment_date = ?, duration_minutes = ?, reason = ?`
		args := []any{b.practice, b.provider, b.department, b.start, b.start.Format(time.DateOnly), int(b.duration / time.Minute), nullString(b.reason)}
		query := update
		if !sameStart || b.provider != cur.provider {
			// A reminder and an answer belong to the time and the provider they were
			// sent for: a moved appointment starts again, as a new booking does.
			query += `, reminder_sent_at = NULL, confirmation_status = ?, confirmed_at = NULL`
			args = append(args, sim.ConfirmationPending)
		}
		_, err = tx.ExecContext(ctx, query+` WHERE id = ?`, append(args, id)...)
	}
	if err != nil {
		if c := bookingConflict(err); c != nil {
			return c
		}
		return fmt.Errorf("update appointment: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

const appointmentSelect = `
	SELECT id, patient_id, provider, department, scheduled_at, duration_minutes, COALESCE(reason, ''), status, updated_at
	FROM appointments `

func (m *MySQL) appointment(ctx context.Context, id int64) (Appointment, error) {
	a, err := scanAppointment(m.db.QueryRowContext(ctx, appointmentSelect+`WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Appointment{}, notFound("no appointment has id %d", id)
	}
	return a, err
}

// scanner is a *sql.Row or *sql.Rows.
type scanner interface{ Scan(dest ...any) error }

// scanAppointment reads one row of appointmentSelect. It returns sql.ErrNoRows as
// it is, for the caller to say which appointment was missing.
func scanAppointment(row scanner) (Appointment, error) {
	var (
		a  Appointment
		at time.Time
	)
	err := row.Scan(&a.ID, &a.PatientID, &a.Provider, &a.Department, &at, &a.DurationMinutes, &a.Reason, &a.Status, &a.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Appointment{}, err
	}
	if err != nil {
		return Appointment{}, fmt.Errorf("read appointment: %w", err)
	}
	a.ScheduledAt = at.Format(timeLayout)
	return a, nil
}

// ensurePractice writes the practice a row is about to name, if it is not there yet: the
// simulator adds a practice only when it needs one, and the console can be used first.
func ensurePractice(ctx context.Context, db sim.Execer, id int64) error {
	for _, p := range sim.Practices() {
		if p.ID == id {
			if _, err := sim.EnsurePractice(ctx, db, p); err != nil {
				return fmt.Errorf("add practice %d: %w", id, err)
			}
			return nil
		}
	}
	return fmt.Errorf("practice %d is not on the roster", id)
}
