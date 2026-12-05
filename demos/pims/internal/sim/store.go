package sim

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"
)

// mysqlDuplicateEntry is ER_DUP_ENTRY.
const mysqlDuplicateEntry = 1062

// MySQLStore persists simulated events to the PIMS schema.
type MySQLStore struct {
	db *sql.DB
}

// NewMySQLStore returns a Store backed by db.
func NewMySQLStore(db *sql.DB) *MySQLStore { return &MySQLStore{db: db} }

func classify(err error) error {
	var me *mysql.MySQLError
	if errors.As(err, &me) && me.Number == mysqlDuplicateEntry {
		return fmt.Errorf("%w: %w", ErrConflict, err)
	}
	return err
}

// Execer is what EnsurePractice writes through: a *sql.DB or a *sql.Tx.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// EnsurePractice inserts the practice unless a row with its id is there, and says whether it
// wrote one. Anything that writes a row naming a practice, the console included, calls it
// first, so a row never names a practice that is missing. It never changes a row that exists.
func EnsurePractice(ctx context.Context, db Execer, p Practice) (bool, error) {
	res, err := db.ExecContext(ctx, `
		INSERT INTO practices (id, name, city, timezone, opened_at) VALUES (?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE id = id`,
		p.ID, p.Name, p.City, p.Timezone, p.OpenedAt)
	if err != nil {
		return false, classify(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("rows affected: %w", err)
	}
	return n > 0, nil
}

// EnsurePractice implements Store.
func (s *MySQLStore) EnsurePractice(ctx context.Context, p Practice) (bool, error) {
	return EnsurePractice(ctx, s.db, p)
}

func nullString(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }

// InsertPatient implements Store.
func (s *MySQLStore) InsertPatient(ctx context.Context, p Patient) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO patients (practice_id, mrn, first_name, last_name, date_of_birth, sex, phone, email, address_line, city, state, postcode)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		cmp.Or(p.PracticeID, DefaultPracticeID), p.MRN, p.FirstName, p.LastName, p.DateOfBirth, p.Sex,
		nullString(p.Phone), nullString(p.Email), nullString(p.Address), nullString(p.City), nullString(p.State), nullString(p.Postcode))
	if err != nil {
		return 0, classify(err)
	}
	return res.LastInsertId()
}

// UpdatePatientContact implements Store.
func (s *MySQLStore) UpdatePatientContact(ctx context.Context, id int64, c ContactChange) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE patients SET phone = ?, address_line = ?, city = ?, state = ?, postcode = ? WHERE id = ?`,
		nullString(c.Phone), nullString(c.Address), nullString(c.City), nullString(c.State), nullString(c.Postcode), id)
	return classify(err)
}

// InsertAppointment implements Store.
func (s *MySQLStore) InsertAppointment(ctx context.Context, a Appointment) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO appointments (patient_id, practice_id, provider, department, scheduled_at, appointment_date, duration_minutes, reason, appointment_type, status, confirmation_status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.PatientID, cmp.Or(a.PracticeID, DefaultPracticeID), a.Provider, a.Department, a.ScheduledAt, dateKey(a.ScheduledAt), int(a.Duration/time.Minute), nullString(a.Reason),
		cmp.Or(a.Type, TypeFollowUp), StatusScheduled, ConfirmationPending)
	if err != nil {
		return 0, classify(err)
	}
	return res.LastInsertId()
}

// SetAppointmentStatus implements Store. Only SCHEDULED appointments can
// be cancelled or marked as no-shows; anything else means the model is
// stale and is reported as a conflict.
func (s *MySQLStore) SetAppointmentStatus(ctx context.Context, id int64, status string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE appointments SET status = ? WHERE id = ? AND status = ?`, status, id, StatusScheduled)
	if err != nil {
		return classify(err)
	}
	return requireRow(res, "appointment", id)
}

// CancelAppointment implements Store. As for SetAppointmentStatus, only a SCHEDULED
// appointment can be cancelled.
func (s *MySQLStore) CancelAppointment(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE appointments SET status = ?, confirmation_status = ? WHERE id = ? AND status = ?`,
		StatusCancelled, ConfirmationCancelledByPatient, id, StatusScheduled)
	if err != nil {
		return classify(err)
	}
	return requireRow(res, "appointment", id)
}

// SendReminder implements Store. The reminder is recorded once: a second one, or one for an
// appointment that is no longer scheduled, is a conflict.
func (s *MySQLStore) SendReminder(ctx context.Context, id int64, scheduledAt, at time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE appointments SET reminder_sent_at = ? WHERE id = ? AND status = ? AND reminder_sent_at IS NULL AND scheduled_at = ?`,
		at, id, StatusScheduled, scheduledAt)
	if err != nil {
		return classify(err)
	}
	return requireRow(res, "appointment", id)
}

// ResendReminder implements ScenarioStore: the same-day reminder replaces the time of the one before it,
// on an appointment that is still scheduled, still unanswered and still where the scenario knows it.
func (s *MySQLStore) ResendReminder(ctx context.Context, id int64, scheduledAt, at time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE appointments SET reminder_sent_at = ? WHERE id = ? AND status = ? AND confirmation_status = ? AND scheduled_at = ?`,
		at, id, StatusScheduled, ConfirmationPending, scheduledAt)
	if err != nil {
		return classify(err)
	}
	return requireRow(res, "appointment", id)
}

// ConfirmAppointment implements Store.
func (s *MySQLStore) ConfirmAppointment(ctx context.Context, id int64, scheduledAt, at time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE appointments SET confirmation_status = ?, confirmed_at = ? WHERE id = ? AND status = ? AND confirmation_status = ? AND scheduled_at = ?`,
		ConfirmationConfirmed, at, id, StatusScheduled, ConfirmationPending, scheduledAt)
	if err != nil {
		return classify(err)
	}
	return requireRow(res, "appointment", id)
}

// requireRow turns "no rows changed" into ErrConflict.
func requireRow(res sql.Result, what string, id int64) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s %d was not in the expected state", ErrConflict, what, id)
	}
	return nil
}

// CheckIn implements Store.
func (s *MySQLStore) CheckIn(ctx context.Context, v Visit) (int64, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO visits (patient_id, practice_id, appointment_id, visit_type, provider, department, reason, status, check_in_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'IN_PROGRESS', ?)`,
			v.PatientID, cmp.Or(v.PracticeID, DefaultPracticeID), v.AppointmentID, v.Type, v.Provider, v.Department, nullString(v.Reason), v.CheckIn)
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		if v.AppointmentID != nil {
			// The visit is built from the simulator's copy of the appointment. If someone
			// else has since given it to another provider, the copy is stale: refuse, so
			// the visit and its appointment never name different providers. The
			// conflict makes the simulator drop its copy.
			res, err := tx.ExecContext(ctx, `
				UPDATE appointments SET status = ? WHERE id = ? AND status = ? AND provider = ? AND department = ?`,
				StatusCheckedIn, *v.AppointmentID, StatusScheduled, v.Provider, v.Department)
			if err != nil {
				return err
			}
			return requireRow(res, "appointment", *v.AppointmentID)
		}
		return nil
	})
	return id, err
}

// CompleteVisit implements Store.
func (s *MySQLStore) CompleteVisit(ctx context.Context, v Visit, checkOut time.Time, diagnosis string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE visits SET status = 'COMPLETED', check_out_at = ?, diagnosis_code = ? WHERE id = ? AND status = 'IN_PROGRESS'`,
			checkOut, diagnosis, v.ID)
		if err != nil {
			return err
		}
		if err := requireRow(res, "visit", v.ID); err != nil {
			return err
		}
		if v.AppointmentID != nil {
			_, err = tx.ExecContext(ctx, `UPDATE appointments SET status = ? WHERE id = ?`, StatusCompleted, *v.AppointmentID)
		}
		return err
	})
}

func (s *MySQLStore) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return classify(err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// Load implements Store. It reads only what the model needs: patient ids,
// bookings from the given day onwards, appointments awaiting check-in and
// visits still in progress.
func (s *MySQLStore) Load(ctx context.Context, from time.Time) (Snapshot, error) {
	var snap Snapshot

	rows, err := s.db.QueryContext(ctx, `SELECT id FROM practices ORDER BY id`)
	if err != nil {
		return snap, fmt.Errorf("load practices: %w", err)
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return snap, fmt.Errorf("scan practice: %w", err)
		}
		snap.Practices = append(snap.Practices, id)
	}
	if err := closeRows(rows); err != nil {
		return snap, fmt.Errorf("load practices: %w", err)
	}

	rows, err = s.db.QueryContext(ctx, `SELECT id, practice_id FROM patients`)
	if err != nil {
		return snap, fmt.Errorf("load patients: %w", err)
	}
	snap.PatientPractices = make(map[int64]int64)
	for rows.Next() {
		var id, practice int64
		if err := rows.Scan(&id, &practice); err != nil {
			rows.Close()
			return snap, fmt.Errorf("scan patient: %w", err)
		}
		snap.Patients = append(snap.Patients, id)
		snap.PatientPractices[id] = practice
	}
	if err := closeRows(rows); err != nil {
		return snap, fmt.Errorf("load patients: %w", err)
	}

	rows, err = s.db.QueryContext(ctx, `
		SELECT id, patient_id, practice_id, provider, department, scheduled_at, duration_minutes, COALESCE(reason, ''), appointment_type, status,
			reminder_sent_at, confirmation_status, confirmed_at
		FROM appointments WHERE appointment_date >= ? OR status = ?
		ORDER BY scheduled_at`, dateKey(from), StatusScheduled)
	if err != nil {
		return snap, fmt.Errorf("load appointments: %w", err)
	}
	for rows.Next() {
		var a Appointment
		var minutes int
		var status string
		var reminded, confirmed sql.NullTime
		if err := rows.Scan(&a.ID, &a.PatientID, &a.PracticeID, &a.Provider, &a.Department, &a.ScheduledAt, &minutes, &a.Reason, &a.Type, &status,
			&reminded, &a.Confirmation, &confirmed); err != nil {
			rows.Close()
			return snap, fmt.Errorf("scan appointment: %w", err)
		}
		a.Duration = time.Duration(minutes) * time.Minute
		a.ReminderSentAt, a.ConfirmedAt = reminded.Time, confirmed.Time
		snap.Booked = append(snap.Booked, a)
		if status == StatusScheduled {
			snap.Scheduled = append(snap.Scheduled, a)
		}
	}
	if err := closeRows(rows); err != nil {
		return snap, fmt.Errorf("load appointments: %w", err)
	}

	rows, err = s.db.QueryContext(ctx, `
		SELECT id, patient_id, practice_id, appointment_id, visit_type, provider, department, COALESCE(reason, ''), check_in_at
		FROM visits WHERE status = 'IN_PROGRESS'`)
	if err != nil {
		return snap, fmt.Errorf("load visits: %w", err)
	}
	for rows.Next() {
		var v Visit
		var appt sql.NullInt64
		if err := rows.Scan(&v.ID, &v.PatientID, &v.PracticeID, &appt, &v.Type, &v.Provider, &v.Department, &v.Reason, &v.CheckIn); err != nil {
			rows.Close()
			return snap, fmt.Errorf("scan visit: %w", err)
		}
		if appt.Valid {
			id := appt.Int64
			v.AppointmentID = &id
		}
		snap.OpenVisits = append(snap.OpenVisits, v)
		if v.CheckIn.After(snap.Latest) {
			snap.Latest = v.CheckIn
		}
	}
	if err := closeRows(rows); err != nil {
		return snap, fmt.Errorf("load visits: %w", err)
	}

	var maxMRN sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(CAST(SUBSTRING(mrn, 2) AS UNSIGNED)) FROM patients WHERE mrn REGEXP '^M[0-9]+$'`).Scan(&maxMRN); err != nil {
		return snap, fmt.Errorf("load latest mrn: %w", err)
	}
	snap.MaxMRN = maxMRN.Int64

	var latest sql.NullTime
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(COALESCE(check_out_at, check_in_at)) FROM visits`).Scan(&latest); err != nil {
		return snap, fmt.Errorf("load latest visit time: %w", err)
	}
	if latest.Valid && latest.Time.After(snap.Latest) {
		snap.Latest = latest.Time
	}
	return snap, nil
}

func closeRows(rows *sql.Rows) error {
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	return rows.Close()
}
