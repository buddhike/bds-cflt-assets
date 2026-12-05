package sim

import (
	"fmt"
	"slices"
	"sync"
	"time"
)

// Provider is a clinician who takes appointments.
type Provider struct {
	Name       string `json:"name"`
	Department string `json:"department"`
	PracticeID int64  `json:"practiceId"`
}

// Practices returns the clinic group, in id order.
func Practices() []Practice { return slices.Clone(practices) }

func practiceByID(id int64) (Practice, bool) {
	for _, p := range practices {
		if p.ID == id {
			return p, true
		}
	}
	return Practice{}, false
}

// LookupProvider returns the bookable provider with that name.
func LookupProvider(name string) (Provider, bool) {
	for _, p := range providers {
		if p.Name == name {
			return Provider{Name: p.Name, Department: p.Department, PracticeID: p.PracticeID}, true
		}
	}
	return Provider{}, false
}

// Providers returns the clinic's bookable providers. The Emergency desk is not
// among them: it sees walk-ins only.
func Providers() []Provider {
	out := make([]Provider, len(providers))
	for i, p := range providers {
		out[i] = Provider{Name: p.Name, Department: p.Department, PracticeID: p.PracticeID}
	}
	return out
}

// DepartmentOf returns the department a bookable provider works in.
func DepartmentOf(name string) (string, bool) {
	for _, p := range providers {
		if p.Name == name {
			return p.Department, true
		}
	}
	return "", false
}

// SlotLength is the granularity appointments are booked at.
const SlotLength = slot

// WithinClinicHours reports whether an appointment of length d that starts at
// start begins on a slot boundary of a business day and ends by closing time.
func WithinClinicHours(start time.Time, d time.Duration) bool {
	start = start.UTC()
	if !isBusinessDay(start) || !start.Equal(start.Truncate(slot)) {
		return false
	}
	day := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	return !start.Before(day.Add(openHour*time.Hour)) && !start.Add(d).After(day.Add(closeHour*time.Hour))
}

// Faker produces fake clinic data on demand, for the console. The simulator's
// own generator belongs to its run goroutine; a Faker may be used from any.
type Faker struct {
	mu sync.Mutex
	g  *generator
}

// NewFaker returns a Faker; the same seed gives the same data.
func NewFaker(seed uint64) *Faker { return &Faker{g: newGenerator(seed)} }

// Patient returns a new patient as registered at now. The MRN is left empty:
// whoever stores the patient allocates it.
func (f *Faker) Patient(now time.Time) Patient {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.g.patient(now, 0)
	p.MRN = ""
	// A random number could be a real person's. Numbers 555-0100 to 555-0199 are reserved
	// for fiction.
	p.Phone = fmt.Sprintf("%d555%04d", 200+f.g.rng.IntN(800), 100+f.g.rng.IntN(100))
	return p
}

// Provider picks a bookable provider.
func (f *Faker) Provider() Provider {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := providers[f.g.rng.IntN(len(providers))]
	return Provider{Name: p.Name, Department: p.Department, PracticeID: p.PracticeID}
}

// Reason picks a reason for an appointment in department.
func (f *Faker) Reason(department string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	reasons := appointmentReasons[department]
	if len(reasons) == 0 {
		return ""
	}
	return f.g.pick(reasons)
}

// Duration picks how long an appointment in department takes.
func (f *Faker) Duration(department string) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.g.appointmentDuration(department)
}

// Slot picks the start of an appointment of length d: a slot within clinic
// hours of a business day, one to fourteen days after the day of now.
func (f *Faker) Slot(now time.Time, d time.Duration) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	now = now.UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1+f.g.rng.IntN(14))
	for !isBusinessDay(day) {
		day = day.AddDate(0, 0, 1)
	}
	// An appointment longer than the clinic day fits nowhere: start it at opening.
	slots := max(int(((closeHour-openHour)*time.Hour-d)/slot), 0)
	return day.Add(openHour*time.Hour + time.Duration(f.g.rng.IntN(slots+1))*slot)
}

// ReasonsFor returns the reasons patients give for an appointment in department, or nil.
// The history that init loads draws from the same lists as the simulator.
func ReasonsFor(department string) []string { return slices.Clone(appointmentReasons[department]) }

// WalkInReasons returns what walk-in patients come for.
func WalkInReasons() []string { return slices.Clone(walkInReasons) }

// EmergencyReasons returns what emergency patients come for.
func EmergencyReasons() []string { return slices.Clone(emergencyReasons) }

// EmergencyDesk is the provider who sees emergency walk-ins, at every practice.
func EmergencyDesk() Provider {
	return Provider{Name: emergencyProvider.Name, Department: emergencyProvider.Department}
}
