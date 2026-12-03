package console

import (
	"errors"
	"strings"
	"testing"
	"time"

	"pims/internal/sim"
)

var testNow = time.Date(2030, 6, 15, 12, 0, 0, 0, time.UTC)

func validPatient() PatientInput {
	return PatientInput{
		FirstName: "Ada", LastName: "Lovelace", DateOfBirth: "1985-12-10", Sex: "F",
		Phone: "5551234567", Email: "ada@example.com", Address: "1 Analytical Way", City: "London", State: "England", Postcode: "N1 9GU",
	}
}

func TestPatientCleanAcceptsAndTidies(t *testing.T) {
	in := validPatient()
	in.FirstName = "  Ada "
	in.Sex = "f"
	in.Phone, in.Email, in.Address, in.City, in.State, in.Postcode = "", "", "", "", "", ""
	got, err := in.clean(testNow)
	if err != nil {
		t.Fatalf("clean: %v", err)
	}
	if got.FirstName != "Ada" || got.Sex != "F" {
		t.Errorf("got %q and %q, want the name trimmed and the sex in capitals", got.FirstName, got.Sex)
	}
}

func TestPatientCleanRejects(t *testing.T) {
	tests := []struct {
		name   string
		change func(*PatientInput)
		want   string
	}{
		{"missing first name", func(p *PatientInput) { p.FirstName = "  " }, "first name is required"},
		{"missing last name", func(p *PatientInput) { p.LastName = "" }, "last name is required"},
		{"long name", func(p *PatientInput) { p.LastName = strings.Repeat("é", 101) }, "last name is longer than 100"},
		{"name counted in characters, not bytes", func(p *PatientInput) { p.LastName = strings.Repeat("é", 100) }, ""},
		{"long phone", func(p *PatientInput) { p.Phone = strings.Repeat("1", 33) }, "phone is longer than 32"},
		{"long postcode", func(p *PatientInput) { p.Postcode = strings.Repeat("1", 17) }, "postcode is longer than 16"},
		{"invalid UTF-8", func(p *PatientInput) { p.FirstName = "Ad\xffa" }, "first name is not valid text"},
		{"control character", func(p *PatientInput) { p.City = "Lon\ndon" }, "city has a control character"},
		{"no date of birth", func(p *PatientInput) { p.DateOfBirth = "" }, "date of birth must be a date"},
		{"date of birth in another format", func(p *PatientInput) { p.DateOfBirth = "10/12/1985" }, "date of birth must be a date"},
		{"date of birth in the future", func(p *PatientInput) { p.DateOfBirth = "2030-06-16" }, "date of birth is in the future"},
		{"born today", func(p *PatientInput) { p.DateOfBirth = "2030-06-15" }, ""},
		{"date of birth too long ago", func(p *PatientInput) { p.DateOfBirth = "1899-12-31" }, "date of birth is before 1900"},
		{"unknown sex", func(p *PatientInput) { p.Sex = "Q" }, "sex must be F, M or X"},
		{"no sex", func(p *PatientInput) { p.Sex = "" }, "sex must be F, M or X"},
		{"email without a host", func(p *PatientInput) { p.Email = "ada@" }, "email is not an address"},
		{"email with a display name", func(p *PatientInput) { p.Email = "Ada <ada@example.com>" }, "email is not an address"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := validPatient()
			tt.change(&in)
			_, err := in.clean(testNow)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("clean: %v, want it accepted", err)
				}
				return
			}
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %q, want it to say %q", err, tt.want)
			}
		})
	}
}

func TestPatientCleanReportsEveryProblem(t *testing.T) {
	_, err := PatientInput{}.clean(testNow)
	for _, want := range []string{"first name is required", "last name is required", "date of birth must be", "sex must be"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to say %q", err, want)
		}
	}
}

func TestNormalizeMRN(t *testing.T) {
	for in, want := range map[string]string{"mc000000007": "MC000000007", "  M000000042\n": "M000000042", "T1": "T1"} {
		if got, err := NormalizeMRN(in); err != nil || got != want {
			t.Errorf("NormalizeMRN(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "  ", "MC 7", "MC-7", "M000000000000000000", "M'; DROP TABLE patients;--"} {
		if _, err := NormalizeMRN(in); !errors.Is(err, ErrInvalid) {
			t.Errorf("NormalizeMRN(%q): err = %v, want ErrInvalid", in, err)
		}
	}
}

// Whatever the console makes up to fill the form must be accepted when it is
// submitted as it is.
func TestFakePatientPassesValidation(t *testing.T) {
	m := NewMySQL(nil, sim.NewFaker(11))
	for range 500 {
		in := m.FakePatient()
		if _, err := in.clean(time.Now().UTC()); err != nil {
			t.Fatalf("fake patient %+v is not valid: %v", in, err)
		}
	}
}

func TestProblemMatchesOnlyItsOwnKind(t *testing.T) {
	err := notFound("no patient has MRN %s", "X")
	if !errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalid) || errors.Is(err, ErrConflict) {
		t.Errorf("notFound matches the wrong kinds: %v", err)
	}
	if err.Error() != "no patient has MRN X" {
		t.Errorf("message = %q", err)
	}
}
