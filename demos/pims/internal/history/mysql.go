package history

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"pims/internal/sim"
)

// MySQL is a Sink that writes multi-row INSERT IGNORE statements. A row whose id (or any
// unique key) is already there is skipped, which is what makes a load that is written twice
// harmless: every row the generator makes has its own fixed id, and none shares a unique key
// with another (tests check).
type MySQL struct{ db *sql.DB }

// NewMySQL returns a Sink writing to db.
func NewMySQL(db *sql.DB) *MySQL { return &MySQL{db: db} }

// EnsurePractices implements Sink, through the one function that writes practices.
func (s *MySQL) EnsurePractices(ctx context.Context) error {
	for _, p := range sim.Practices() {
		if _, err := sim.EnsurePractice(ctx, s.db, p); err != nil {
			return fmt.Errorf("write practice %d: %w", p.ID, err)
		}
	}
	return nil
}

func nullable(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }

func nullTime(t time.Time) sql.NullTime { return sql.NullTime{Time: t, Valid: !t.IsZero()} }

// insert writes n rows in one statement. fill appends the n-th row's values.
func (s *MySQL) insert(ctx context.Context, table string, columns []string, n int, fill func(i int, args []any) []any) error {
	if n == 0 {
		return nil
	}
	one := "(" + strings.TrimSuffix(strings.Repeat("?,", len(columns)), ",") + ")"
	var b strings.Builder
	b.WriteString("INSERT IGNORE INTO " + table + " (" + strings.Join(columns, ", ") + ") VALUES ")
	args := make([]any, 0, n*len(columns))
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(one)
		args = fill(i, args)
	}
	if _, err := s.db.ExecContext(ctx, b.String(), args...); err != nil {
		return fmt.Errorf("write %s: %w", table, err)
	}
	return nil
}

// ReserveIDs implements Sink with ALTER TABLE ... AUTO_INCREMENT, which MySQL ignores when the
// counter is already higher. It writes no row. The statements are DDL, so Debezium records them in the
// schema history topic and no row topic sees them.
func (s *MySQL) ReserveIDs(ctx context.Context, patients, appointments, visits int64) error {
	for _, t := range []struct {
		table string
		next  int64
	}{{"patients", patients}, {"appointments", appointments}, {"visits", visits}} {
		// The number is a count the generator made, not input, and DDL takes no placeholders.
		if _, err := s.db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s AUTO_INCREMENT = %d", t.table, t.next)); err != nil {
			return fmt.Errorf("reserve the ids of %s: %w", t.table, err)
		}
	}
	return nil
}

// WritePatients implements Sink.
func (s *MySQL) WritePatients(ctx context.Context, rows []Patient) error {
	cols := []string{"id", "practice_id", "mrn", "first_name", "last_name", "date_of_birth", "sex", "phone", "email", "address_line", "city", "state", "postcode"}
	return s.insert(ctx, "patients", cols, len(rows), func(i int, a []any) []any {
		p := rows[i]
		return append(a, p.ID, p.PracticeID, p.MRN, p.FirstName, p.LastName, p.DateOfBirth, p.Sex,
			nullable(p.Phone), nullable(p.Email), nullable(p.Address), nullable(p.City), nullable(p.State), nullable(p.Postcode))
	})
}

// WriteAppointments implements Sink.
func (s *MySQL) WriteAppointments(ctx context.Context, rows []Appointment) error {
	cols := []string{"id", "patient_id", "practice_id", "provider", "department", "scheduled_at", "appointment_date", "duration_minutes",
		"reason", "appointment_type", "status", "reminder_sent_at", "confirmation_status", "confirmed_at"}
	return s.insert(ctx, "appointments", cols, len(rows), func(i int, a []any) []any {
		p := rows[i]
		return append(a, p.ID, p.PatientID, p.PracticeID, p.Provider, p.Department, p.ScheduledAt, p.ScheduledAt.Format(time.DateOnly), p.DurationMinutes,
			nullable(p.Reason), p.Type, p.Status, nullTime(p.ReminderSentAt), p.Confirmation, nullTime(p.ConfirmedAt))
	})
}

// WriteVisits implements Sink.
func (s *MySQL) WriteVisits(ctx context.Context, rows []Visit) error {
	cols := []string{"id", "patient_id", "practice_id", "appointment_id", "visit_type", "provider", "department", "reason", "status",
		"check_in_at", "check_out_at", "diagnosis_code"}
	return s.insert(ctx, "visits", cols, len(rows), func(i int, a []any) []any {
		v := rows[i]
		var appt sql.NullInt64
		if v.AppointmentID != 0 {
			appt = sql.NullInt64{Int64: v.AppointmentID, Valid: true}
		}
		return append(a, v.ID, v.PatientID, v.PracticeID, appt, v.Type, v.Provider, v.Department, nullable(v.Reason), "COMPLETED",
			v.CheckIn, nullTime(v.CheckOut), nullable(v.Diagnosis))
	})
}

// CountRows implements Sink.
func (s *MySQL) CountRows(ctx context.Context, patients, appointments, visits int64) (RowCounts, error) {
	var c RowCounts
	for _, t := range []struct {
		table string
		base  int64
		n     int64
		into  *int64
	}{{"patients", PatientIDBase, patients, &c.Patients}, {"appointments", AppointmentIDBase, appointments, &c.Appointments}, {"visits", VisitIDBase, visits, &c.Visits}} {
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+t.table+" WHERE id > ? AND id <= ?", t.base, t.base+t.n).Scan(t.into); err != nil {
			return c, fmt.Errorf("count the rows of %s: %w", t.table, err)
		}
	}
	return c, nil
}

// Earliest implements Sink.
func (s *MySQL) Earliest(ctx context.Context) (time.Time, error) {
	var a, v sql.NullTime
	if err := s.db.QueryRowContext(ctx, `SELECT MIN(scheduled_at) FROM appointments`).Scan(&a); err != nil {
		return time.Time{}, fmt.Errorf("read the earliest appointment: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT MIN(check_in_at) FROM visits`).Scan(&v); err != nil {
		return time.Time{}, fmt.Errorf("read the earliest visit: %w", err)
	}
	switch {
	case a.Valid && v.Valid:
		if v.Time.Before(a.Time) {
			return v.Time, nil
		}
		return a.Time, nil
	case a.Valid:
		return a.Time, nil
	case v.Valid:
		return v.Time, nil
	}
	return time.Time{}, nil
}
