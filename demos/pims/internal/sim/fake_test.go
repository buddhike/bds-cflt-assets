package sim

import (
	"sync"
	"testing"
	"time"
)

func TestProvidersAreCopiesWithDepartments(t *testing.T) {
	got := Providers()
	if len(got) != len(providers) {
		t.Fatalf("got %d providers, want %d", len(got), len(providers))
	}
	for _, p := range got {
		dept, ok := DepartmentOf(p.Name)
		if !ok || dept != p.Department || dept == "" {
			t.Errorf("DepartmentOf(%q) = %q, %v; want %q", p.Name, dept, ok, p.Department)
		}
	}
	got[0].Name = "changed"
	if Providers()[0].Name == "changed" {
		t.Error("Providers returned the roster itself, not a copy")
	}
	if _, ok := DepartmentOf(emergencyProvider.Name); ok {
		t.Error("the emergency provider must not take appointments")
	}
	if _, ok := DepartmentOf("Dr Nobody"); ok {
		t.Error("an unknown provider has no department")
	}
}

func TestWithinClinicHours(t *testing.T) {
	monday := time.Date(2030, 1, 7, 0, 0, 0, 0, time.UTC)
	if monday.Weekday() != time.Monday {
		t.Fatalf("test date is a %v, not a Monday", monday.Weekday())
	}
	at := func(day time.Time, h, m int) time.Time {
		return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute)
	}
	tests := []struct {
		name  string
		start time.Time
		d     time.Duration
		want  bool
	}{
		{"opening slot", at(monday, 8, 0), 15 * time.Minute, true},
		{"last slot of the day", at(monday, 16, 45), 15 * time.Minute, true},
		{"a long slot that ends at closing", at(monday, 16, 30), 30 * time.Minute, true},
		{"before opening", at(monday, 7, 45), 15 * time.Minute, false},
		{"at closing", at(monday, 17, 0), 15 * time.Minute, false},
		{"runs past closing", at(monday, 16, 45), 30 * time.Minute, false},
		{"off the slot grid", at(monday, 9, 10), 15 * time.Minute, false},
		{"seconds past the slot", at(monday, 9, 0).Add(time.Second), 15 * time.Minute, false},
		{"saturday", at(monday.AddDate(0, 0, 5), 9, 0), 15 * time.Minute, false},
		{"sunday", at(monday.AddDate(0, 0, 6), 9, 0), 15 * time.Minute, false},
		{"another zone is read as UTC", at(monday, 9, 0).In(time.FixedZone("x", 3600)), 15 * time.Minute, true},
	}
	for _, tt := range tests {
		if got := WithinClinicHours(tt.start, tt.d); got != tt.want {
			t.Errorf("%s: WithinClinicHours(%v, %v) = %v, want %v", tt.name, tt.start, tt.d, got, tt.want)
		}
	}
}

func TestFakerSlotIsBookable(t *testing.T) {
	f := NewFaker(1)
	// A Friday evening: the next business day is the following Monday.
	now := time.Date(2030, 1, 4, 18, 0, 0, 0, time.UTC)
	today := time.Date(2030, 1, 4, 0, 0, 0, 0, time.UTC)
	for range 500 {
		p := f.Provider()
		d := f.Duration(p.Department)
		s := f.Slot(now, d)
		if !WithinClinicHours(s, d) {
			t.Fatalf("slot %v for %v is outside clinic hours", s, d)
		}
		if s.Before(today.AddDate(0, 0, 1)) {
			t.Fatalf("slot %v is not after today", s)
		}
		// Fourteen days, plus up to two to get off a weekend, and the day itself.
		if s.Sub(today) >= 17*24*time.Hour {
			t.Fatalf("slot %v is more than a fortnight and a weekend away", s)
		}
	}
}

func TestFakerSlotSurvivesAnImpossibleLength(t *testing.T) {
	s := NewFaker(2).Slot(time.Date(2030, 1, 4, 9, 0, 0, 0, time.UTC), 10*time.Hour)
	if s.Hour() != openHour || s.Minute() != 0 {
		t.Errorf("slot = %v, want the opening time of a day", s)
	}
}

func TestFakerPatientHasNoMRNAndSensibleFields(t *testing.T) {
	f := NewFaker(7)
	now := time.Date(2030, 1, 4, 12, 0, 0, 0, time.UTC)
	for range 100 {
		p := f.Patient(now)
		if p.MRN != "" {
			t.Fatalf("MRN = %q, want it left for the store to allocate", p.MRN)
		}
		if p.FirstName == "" || p.LastName == "" || p.Sex == "" || p.DateOfBirth.IsZero() || !p.DateOfBirth.Before(now) {
			t.Fatalf("incomplete patient: %+v", p)
		}
	}
}

func TestFakerPhonesAreInTheFictionalRange(t *testing.T) {
	f := NewFaker(9)
	now := time.Date(2030, 1, 4, 12, 0, 0, 0, time.UTC)
	for range 300 {
		p := f.Patient(now).Phone
		// 555-0100 to 555-0199 are reserved for fiction, behind any area code.
		if len(p) != 10 || p[0] < '2' || p[3:7] != "5550" || p[7] != '1' {
			t.Fatalf("phone %q is outside 555-0100 to 555-0199", p)
		}
	}
}

func TestFakerReasonMatchesDepartment(t *testing.T) {
	f := NewFaker(3)
	for _, p := range Providers() {
		r := f.Reason(p.Department)
		found := false
		for _, want := range appointmentReasons[p.Department] {
			found = found || r == want
		}
		if !found {
			t.Errorf("reason %q is not one of %s's", r, p.Department)
		}
	}
	if r := f.Reason("Nowhere"); r != "" {
		t.Errorf("reason for an unknown department = %q, want none", r)
	}
}

func TestFakerIsSafeForConcurrentUse(t *testing.T) {
	f := NewFaker(5)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				p := f.Provider()
				_ = f.Slot(time.Now(), f.Duration(p.Department))
				_ = f.Patient(time.Now())
				_ = f.Reason(p.Department)
			}
		}()
	}
	wg.Wait()
}
