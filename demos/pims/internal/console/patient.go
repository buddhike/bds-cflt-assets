package console

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"pims/internal/sim"
)

// mrnPrefix starts every MRN the console allocates. The simulator's are "M"
// and nine digits, so the two never collide, whichever runs first.
const mrnPrefix = "MC"

// mysqlDuplicateEntry is ER_DUP_ENTRY.
const mysqlDuplicateEntry = 1062

// PatientInput is what a person fills in to register or edit a patient.
type PatientInput struct {
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
	// DateOfBirth is a date like 1980-01-31.
	DateOfBirth string `json:"dateOfBirth"`
	// Sex is F, M or X.
	Sex      string `json:"sex"`
	Phone    string `json:"phone"`
	Email    string `json:"email"`
	Address  string `json:"address"`
	City     string `json:"city"`
	State    string `json:"state"`
	Postcode string `json:"postcode"`
}

// Patient is a registered patient.
type Patient struct {
	ID  int64  `json:"id"`
	MRN string `json:"mrn"`
	PatientInput
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// minBirthYear stops a date of birth typed with the wrong century.
const minBirthYear = 1900

// clean trims the input and checks every field against the schema's limits and
// the clinic's rules.
func (in PatientInput) clean(now time.Time) (PatientInput, error) {
	var p problems
	for _, f := range []*string{&in.FirstName, &in.LastName, &in.DateOfBirth, &in.Sex, &in.Phone, &in.Email, &in.Address, &in.City, &in.State, &in.Postcode} {
		*f = strings.TrimSpace(*f)
	}
	p.text("first name", in.FirstName, 100, true)
	p.text("last name", in.LastName, 100, true)
	p.text("phone", in.Phone, 32, false)
	p.text("email", in.Email, 255, false)
	p.text("address", in.Address, 255, false)
	p.text("city", in.City, 100, false)
	p.text("state", in.State, 64, false)
	p.text("postcode", in.Postcode, 16, false)

	if dob, err := time.Parse(time.DateOnly, in.DateOfBirth); err != nil {
		p.add("date of birth must be a date like 1980-01-31")
	} else if dob.After(now.UTC()) {
		p.add("date of birth is in the future")
	} else if dob.Year() < minBirthYear {
		p.add("date of birth is before %d", minBirthYear)
	}

	in.Sex = strings.ToUpper(in.Sex)
	if in.Sex != "F" && in.Sex != "M" && in.Sex != "X" {
		p.add("sex must be F, M or X")
	}
	if a, err := mail.ParseAddress(in.Email); in.Email != "" && (err != nil || a.Address != in.Email) {
		p.add("email is not an address like name@example.com")
	}
	return in, p.err()
}

// MySQL keeps the clinic's records in the PIMS schema.
type MySQL struct {
	db    *sql.DB
	faker *sim.Faker
	now   func() time.Time

	// mrnGate serialises the allocation of MRNs, so two registrations do not draw
	// the same number. Only this process allocates the console's MRNs.
	mrnGate gate
	// bookGate serialises booking: the checks of the clinic's rules and the write that
	// follows them, so two bookings cannot each pass the check and overlap.
	bookGate gate
	// nextMRN returns the MRN a new patient is offered; readNextMRN, except in tests.
	nextMRN func(ctx context.Context) (string, error)
}

// NewMySQL returns a MySQL over db. faker makes up the data for the forms.
func NewMySQL(db *sql.DB, faker *sim.Faker) *MySQL {
	m := &MySQL{db: db, faker: faker, now: func() time.Time { return time.Now().UTC() }, mrnGate: newGate(), bookGate: newGate()}
	m.nextMRN = m.readNextMRN
	return m
}

func nullString(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }

func isDuplicate(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == mysqlDuplicateEntry
}

// FakePatient makes up the details of a new patient.
func (m *MySQL) FakePatient() PatientInput {
	p := m.faker.Patient(m.now())
	return PatientInput{
		FirstName:   p.FirstName,
		LastName:    p.LastName,
		DateOfBirth: p.DateOfBirth.Format(time.DateOnly),
		Sex:         p.Sex,
		Phone:       p.Phone,
		Email:       p.Email,
		Address:     p.Address,
		City:        p.City,
		State:       p.State,
		Postcode:    p.Postcode,
	}
}

// CreatePatient registers a patient and gives them the next MRN.
func (m *MySQL) CreatePatient(ctx context.Context, in PatientInput) (Patient, error) {
	in, err := in.clean(m.now())
	if err != nil {
		return Patient{}, err
	}
	if err := m.mrnGate.acquire(ctx); err != nil {
		return Patient{}, err
	}
	defer m.mrnGate.release()
	// A patient registered by hand belongs to the first practice.
	if err := ensurePractice(ctx, m.db, sim.DefaultPracticeID); err != nil {
		return Patient{}, err
	}
	// A duplicate means another writer took the number first; draw the next.
	for range 3 {
		mrn, err := m.nextMRN(ctx)
		if err != nil {
			return Patient{}, err
		}
		res, err := m.db.ExecContext(ctx, `
			INSERT INTO patients (practice_id, mrn, first_name, last_name, date_of_birth, sex, phone, email, address_line, city, state, postcode)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			sim.DefaultPracticeID, mrn, in.FirstName, in.LastName, in.DateOfBirth, in.Sex,
			nullString(in.Phone), nullString(in.Email), nullString(in.Address), nullString(in.City), nullString(in.State), nullString(in.Postcode))
		if isDuplicate(err) {
			continue
		}
		if err != nil {
			return Patient{}, fmt.Errorf("insert patient: %w", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return Patient{}, fmt.Errorf("read the new patient's id: %w", err)
		}
		ctx, cancel := afterWrite(ctx)
		defer cancel()
		return m.patientByID(ctx, id)
	}
	return Patient{}, errors.New("could not allocate a medical record number")
}

// readNextMRN returns the MRN after the highest one the console has allocated.
// The numbers are all nine digits, so the highest sorts last, and the unique key
// on mrn serves the prefix without reading the simulator's rows.
func (m *MySQL) readNextMRN(ctx context.Context) (string, error) {
	var last string
	err := m.db.QueryRowContext(ctx,
		`SELECT mrn FROM patients WHERE mrn LIKE ? AND mrn REGEXP ? ORDER BY mrn DESC LIMIT 1`,
		mrnPrefix+"%", "^"+mrnPrefix+"[0-9]{9}$").Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Sprintf("%s%09d", mrnPrefix, 1), nil
	}
	if err != nil {
		return "", fmt.Errorf("read the last MRN: %w", err)
	}
	n, err := strconv.ParseInt(last[len(mrnPrefix):], 10, 64)
	if err != nil {
		return "", fmt.Errorf("read the last MRN: %w", err)
	}
	return fmt.Sprintf("%s%09d", mrnPrefix, n+1), nil
}

// FindPatient returns the patient with the given MRN.
func (m *MySQL) FindPatient(ctx context.Context, mrn string) (Patient, error) {
	mrn, err := NormalizeMRN(mrn)
	if err != nil {
		return Patient{}, err
	}
	return m.patientByMRN(ctx, mrn)
}

// UpdatePatient replaces the details of the patient with the given MRN. The MRN
// itself never changes.
func (m *MySQL) UpdatePatient(ctx context.Context, mrn string, in PatientInput) (Patient, error) {
	in, err := in.clean(m.now())
	if err != nil {
		return Patient{}, err
	}
	cur, err := m.FindPatient(ctx, mrn)
	if err != nil {
		return Patient{}, err
	}
	// MySQL counts only the rows a statement changed, so an update that changes
	// nothing is not told from a missing row here: the patient was found above
	// and nothing deletes patients.
	_, err = m.db.ExecContext(ctx, `
		UPDATE patients SET first_name = ?, last_name = ?, date_of_birth = ?, sex = ?, phone = ?, email = ?,
			address_line = ?, city = ?, state = ?, postcode = ?
		WHERE id = ?`,
		in.FirstName, in.LastName, in.DateOfBirth, in.Sex,
		nullString(in.Phone), nullString(in.Email), nullString(in.Address), nullString(in.City), nullString(in.State), nullString(in.Postcode),
		cur.ID)
	if err != nil {
		return Patient{}, fmt.Errorf("update patient: %w", err)
	}
	ctx, cancel := afterWrite(ctx)
	defer cancel()
	return m.patientByID(ctx, cur.ID)
}

const patientSelect = `
	SELECT id, mrn, first_name, last_name, date_of_birth, sex, COALESCE(phone, ''), COALESCE(email, ''),
		COALESCE(address_line, ''), COALESCE(city, ''), COALESCE(state, ''), COALESCE(postcode, ''), created_at, updated_at
	FROM patients `

func (m *MySQL) patientByMRN(ctx context.Context, mrn string) (Patient, error) {
	p, err := scanPatient(m.db.QueryRowContext(ctx, patientSelect+`WHERE mrn = ?`, mrn))
	if errors.Is(err, sql.ErrNoRows) {
		return Patient{}, notFound("no patient has MRN %s", mrn)
	}
	return p, err
}

func (m *MySQL) patientByID(ctx context.Context, id int64) (Patient, error) {
	p, err := scanPatient(m.db.QueryRowContext(ctx, patientSelect+`WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Patient{}, notFound("no patient has id %d", id)
	}
	return p, err
}

// scanPatient reads one row of patientSelect. It returns sql.ErrNoRows as it
// is, for the caller to say which patient was missing.
func scanPatient(row *sql.Row) (Patient, error) {
	var (
		p   Patient
		dob time.Time
	)
	err := row.Scan(&p.ID, &p.MRN, &p.FirstName, &p.LastName, &dob, &p.Sex, &p.Phone, &p.Email,
		&p.Address, &p.City, &p.State, &p.Postcode, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Patient{}, err
	}
	if err != nil {
		return Patient{}, fmt.Errorf("read patient: %w", err)
	}
	p.DateOfBirth = dob.Format(time.DateOnly)
	return p, nil
}
