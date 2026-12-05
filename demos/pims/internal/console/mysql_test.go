package console

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"pims/internal/schema"
	"pims/internal/sim"
)

// fixture is a console over a real MySQL. The tests that use it run only when
// PIMS_TEST_MYSQL_ROOT_PASSWORD is set, as the other integration tests do (see
// docs/CONTRIBUTING.md), and delete what they create.
type fixture struct {
	t        *testing.T
	m        *MySQL
	db       *sql.DB
	patients []int64
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pw := os.Getenv("PIMS_TEST_MYSQL_ROOT_PASSWORD")
	if pw == "" {
		t.Skip("set PIMS_TEST_MYSQL_ROOT_PASSWORD to run")
	}
	port := 33306
	if p := os.Getenv("PIMS_TEST_MYSQL_PORT"); p != "" {
		var err error
		if port, err = strconv.Atoi(p); err != nil {
			t.Fatalf("PIMS_TEST_MYSQL_PORT=%q is not a port", p)
		}
	}
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)
	db, err := schema.Open(ctx, schema.Conn{Host: "127.0.0.1", Port: port, User: "root", Password: pw}, log)
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Install(ctx, db, "dbz-test-password", log); err != nil {
		t.Fatal(err)
	}
	for _, p := range sim.Practices() {
		if _, err := sim.EnsurePractice(ctx, db, p); err != nil {
			t.Fatal(err)
		}
	}
	f := &fixture{t: t, m: NewMySQL(db, sim.NewFaker(1)), db: db}
	t.Cleanup(func() {
		for _, id := range f.patients {
			_, _ = db.ExecContext(ctx, `DELETE FROM appointments WHERE patient_id = ?`, id)
			_, _ = db.ExecContext(ctx, `DELETE FROM patients WHERE id = ?`, id)
		}
		_ = db.Close()
	})
	return f
}

func (f *fixture) createPatient(in PatientInput) Patient {
	f.t.Helper()
	p, err := f.m.CreatePatient(context.Background(), in)
	if err != nil {
		f.t.Fatalf("CreatePatient: %v", err)
	}
	f.patients = append(f.patients, p.ID)
	return p
}

func TestCreatePatientAllocatesSequentialMRNs(t *testing.T) {
	f := newFixture(t)
	a := f.createPatient(validPatient())
	b := f.createPatient(validPatient())

	if a.ID == 0 || a.MRN == "" || a.CreatedAt.IsZero() {
		t.Fatalf("incomplete patient: %+v", a)
	}
	if len(a.MRN) != len("MC")+9 || a.MRN[:2] != "MC" {
		t.Errorf("MRN = %q, want MC and nine digits", a.MRN)
	}
	n := func(mrn string) int { v, _ := strconv.Atoi(mrn[2:]); return v }
	if n(b.MRN) != n(a.MRN)+1 {
		t.Errorf("second MRN = %s, want the one after %s", b.MRN, a.MRN)
	}
	if a.FirstName != "Ada" || a.DateOfBirth != "1985-12-10" || a.Sex != "F" || a.Email != "ada@example.com" || a.Postcode != "N1 9GU" {
		t.Errorf("the saved patient differs from the input: %+v", a)
	}
}

func TestCreatePatientStoresBlankOptionsAsNull(t *testing.T) {
	f := newFixture(t)
	in := validPatient()
	in.Phone, in.Email, in.Address, in.City, in.State, in.Postcode = "", " ", "", "", "", ""
	p := f.createPatient(in)

	var nulls int
	if err := f.db.QueryRow(`SELECT (phone IS NULL) + (email IS NULL) + (address_line IS NULL) + (city IS NULL) + (state IS NULL) + (postcode IS NULL)
		FROM patients WHERE id = ?`, p.ID).Scan(&nulls); err != nil {
		t.Fatal(err)
	}
	if nulls != 6 {
		t.Errorf("%d of 6 blank options are NULL, want all: the simulator stores a missing value as NULL", nulls)
	}
	if p.Phone != "" || p.Email != "" || p.Address != "" || p.City != "" || p.State != "" || p.Postcode != "" {
		t.Errorf("the patient reads back blank options as %+v, want none", p.PatientInput)
	}
}

func TestCreatePatientRejectsInvalidInputWithoutWriting(t *testing.T) {
	f := newFixture(t)
	var before int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM patients`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	in := validPatient()
	in.Sex = "Q"
	if _, err := f.m.CreatePatient(context.Background(), in); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
	var after int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM patients`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Errorf("%d patients before, %d after: an invalid patient was written", before, after)
	}
}

func TestCreatePatientConcurrentlyGivesEveryoneTheirOwnMRN(t *testing.T) {
	f := newFixture(t)
	const n = 12
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		mrns = map[string]bool{}
	)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := f.m.CreatePatient(context.Background(), validPatient())
			if err != nil {
				t.Errorf("CreatePatient: %v", err)
				return
			}
			mu.Lock()
			mrns[p.MRN] = true
			f.patients = append(f.patients, p.ID)
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(mrns) != n {
		t.Errorf("%d distinct MRNs from %d registrations", len(mrns), n)
	}
}

func TestCreatePatientLeavesTheSimulatorsMRNsAlone(t *testing.T) {
	f := newFixture(t)
	number := func(mrn string) int { v, _ := strconv.Atoi(mrn[2:]); return v }
	before := f.createPatient(validPatient())

	// A simulated patient with a number far above any the console will reach.
	res, err := f.db.Exec(`INSERT INTO patients (practice_id, mrn, first_name, last_name, date_of_birth, sex) VALUES (1, 'M999999999', 'Sim', 'Patient', '1980-01-01', 'F')`)
	if err != nil {
		t.Fatalf("add a simulated patient (is one left over from a failed run?): %v", err)
	}
	id, _ := res.LastInsertId()
	f.patients = append(f.patients, id)

	after := f.createPatient(validPatient())
	if number(after.MRN) != number(before.MRN)+1 {
		t.Errorf("MRN after a simulated patient = %s, want the one after %s", after.MRN, before.MRN)
	}
}

// Two writers can draw the same number; the unique key stops the second, which
// draws the next.
func TestCreatePatientDrawsAgainWhenTheNumberIsTaken(t *testing.T) {
	f := newFixture(t)
	taken := f.createPatient(validPatient())
	real := f.m.nextMRN
	offered := 0
	f.m.nextMRN = func(ctx context.Context) (string, error) {
		offered++
		if offered == 1 {
			return taken.MRN, nil // as if another writer took it a moment ago
		}
		return real(ctx)
	}
	p := f.createPatient(validPatient())
	if offered != 2 || p.MRN == taken.MRN {
		t.Errorf("offered %d numbers and registered %s, want a second draw and a new MRN", offered, p.MRN)
	}
}

func TestCreatePatientGivesUpWhenEveryNumberIsTaken(t *testing.T) {
	f := newFixture(t)
	taken := f.createPatient(validPatient())
	f.m.nextMRN = func(context.Context) (string, error) { return taken.MRN, nil }

	var before int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM patients`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	_, err := f.m.CreatePatient(context.Background(), validPatient())
	if err == nil || errors.Is(err, ErrInvalid) || errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want a plain failure: the person did nothing wrong", err)
	}
	var after int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM patients`).Scan(&after); err != nil || after != before {
		t.Errorf("%d patients before, %d after (%v)", before, after, err)
	}
}

func TestFindPatient(t *testing.T) {
	f := newFixture(t)
	want := f.createPatient(validPatient())
	ctx := context.Background()

	got, err := f.m.FindPatient(ctx, " "+strings.ToLower(want.MRN)+" ")
	if err != nil {
		t.Fatalf("FindPatient: %v", err)
	}
	if got.ID != want.ID || got.LastName != "Lovelace" {
		t.Errorf("got %+v, want patient %d", got, want.ID)
	}

	if _, err := f.m.FindPatient(ctx, "MC000000000"); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unused MRN: err = %v, want ErrNotFound", err)
	}
	if _, err := f.m.FindPatient(ctx, "no way"); !errors.Is(err, ErrInvalid) {
		t.Errorf("a malformed MRN: err = %v, want ErrInvalid", err)
	}
}

func TestUpdatePatient(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	orig := f.createPatient(validPatient())

	edit := validPatient()
	edit.LastName = "King"
	edit.Phone = ""
	edit.City = "Ockham"
	got, err := f.m.UpdatePatient(ctx, orig.MRN, edit)
	if err != nil {
		t.Fatalf("UpdatePatient: %v", err)
	}
	if got.ID != orig.ID || got.MRN != orig.MRN || !got.CreatedAt.Equal(orig.CreatedAt) {
		t.Errorf("identity changed: %+v, was %+v", got, orig)
	}
	if got.LastName != "King" || got.City != "Ockham" || got.Phone != "" {
		t.Errorf("edits not saved: %+v", got)
	}
	if got.UpdatedAt.Before(orig.UpdatedAt) {
		t.Errorf("updatedAt went back from %v to %v", orig.UpdatedAt, got.UpdatedAt)
	}
	var phone sql.NullString
	if err := f.db.QueryRow(`SELECT phone FROM patients WHERE id = ?`, orig.ID).Scan(&phone); err != nil || phone.Valid {
		t.Errorf("phone = %+v, %v; want NULL after it was cleared", phone, err)
	}

	// Saving the same details again is not an error, though MySQL changes no row.
	if _, err := f.m.UpdatePatient(ctx, orig.MRN, edit); err != nil {
		t.Errorf("saving unchanged details: %v", err)
	}
}

func TestUpdatePatientRefusals(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	orig := f.createPatient(validPatient())

	bad := validPatient()
	bad.FirstName = ""
	if _, err := f.m.UpdatePatient(ctx, orig.MRN, bad); !errors.Is(err, ErrInvalid) {
		t.Errorf("invalid edit: err = %v, want ErrInvalid", err)
	}
	if _, err := f.m.UpdatePatient(ctx, "MC000000000", validPatient()); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown MRN: err = %v, want ErrNotFound", err)
	}
	got, err := f.m.FindPatient(ctx, orig.MRN)
	if err != nil || got.FirstName != "Ada" {
		t.Errorf("a refused edit changed the record: %+v, %v", got, err)
	}
}

// The next MRN comes from the highest console number, found through the key on
// mrn. Rows that only look like console MRNs do not count.
func TestNextMRNFollowsTheHighestConsoleNumber(t *testing.T) {
	f := newFixture(t)
	insert := func(mrn string) {
		t.Helper()
		res, err := f.db.Exec(`INSERT INTO patients (practice_id, mrn, first_name, last_name, date_of_birth, sex) VALUES (1, ?, 'Plant', 'Patient', '1980-01-01', 'F')`, mrn)
		if err != nil {
			t.Fatalf("plant %s: %v", mrn, err)
		}
		id, _ := res.LastInsertId()
		f.patients = append(f.patients, id)
	}
	insert("MC500000007")
	insert("MCABC")        // not digits
	insert("MC1")          // too short
	insert("MC9999999999") // too long: ten digits
	p := f.createPatient(validPatient())
	if p.MRN != "MC500000008" {
		t.Errorf("MRN = %s, want the one after MC500000007", p.MRN)
	}
}

// The booking gate also lets a waiter give up. It is held here the way a booking
// stalled on the database holds it.
func TestBookingWaitsOnlyAsLongAsItsContext(t *testing.T) {
	f := newFixture(t)
	p := f.createPatient(validPatient())
	a := f.book(p, at(0, "09:00"))
	if err := f.m.bookGate.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer f.m.bookGate.release()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := f.m.CreateAppointment(ctx, p.MRN, at(1, "10:00")); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("CreateAppointment: err = %v, want the deadline", err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel2()
	if _, err := f.m.UpdateAppointment(ctx2, a.ID, AppointmentInput{Status: "CANCELLED"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("UpdateAppointment: err = %v, want the deadline", err)
	}
}
