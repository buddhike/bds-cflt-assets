package sim

import (
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/brianvoe/gofakeit/v7"
)

// Practice is a clinic in the group. Its providers, patients, appointments and visits belong to it.
type Practice struct {
	ID       int64     `json:"id"`
	Name     string    `json:"name"`
	City     string    `json:"city"`
	Timezone string    `json:"timezone"`
	OpenedAt time.Time `json:"openedAt"`
}

// DefaultPracticeID is the practice a patient registered by hand (the console) belongs to,
// and the first practice of the roster.
const DefaultPracticeID int64 = 1

func opened(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// practices is the clinic group, in id order. The ids are fixed, so a restart, a second
// task and the history that is loaded later all agree on them. Business times are the clock
// of the simulator, not of each practice's time zone: the zone says where the practice is.
var practices = []Practice{
	{1, "Riverside Family Practice", "Portland", "America/Los_Angeles", opened(2009, time.March, 2)},
	{2, "Lakeshore Medical Group", "Chicago", "America/Chicago", opened(2012, time.September, 10)},
	{3, "Harbor Street Clinic", "Boston", "America/New_York", opened(2014, time.January, 13)},
	{4, "Summit Health Centre", "Denver", "America/Denver", opened(2016, time.June, 6)},
	{5, "Desert Bloom Clinic", "Phoenix", "America/Phoenix", opened(2017, time.October, 2)},
	{6, "Magnolia Family Care", "Atlanta", "America/New_York", opened(2019, time.February, 18)},
	{7, "Bayview Medical Centre", "San Francisco", "America/Los_Angeles", opened(2020, time.August, 24)},
	{8, "Prairie Wind Clinic", "Minneapolis", "America/Chicago", opened(2021, time.May, 3)},
}

// providerCounts is how many providers each practice has after the first, which keeps the
// nine the demo has always had. Together they are sixty.
var providerCounts = map[int64]int{2: 8, 3: 8, 4: 7, 5: 7, 6: 7, 7: 7, 8: 7}

// provider is a clinician who takes appointments in a department at one practice.
type provider struct {
	Name       string
	Department string
	PracticeID int64
}

// departmentMix is the order departments are given to a practice's providers.
var departmentMix = []string{
	"General Practice", "General Practice", "General Practice", "Paediatrics",
	"Cardiology", "Dermatology", "Orthopaedics", "Immunisation", "Paediatrics",
}

var (
	firstNames = []string{"Aisha", "Benjamin", "Carla", "Daniel", "Elise", "Farid", "Grace", "Hector", "Ingrid", "Jamal",
		"Keiko", "Lucas", "Maya", "Nikhil", "Olivia", "Pedro", "Quinn", "Rosa", "Samuel", "Tessa", "Umar", "Vera", "Wei", "Ximena", "Yara", "Zane"}
	lastNames = []string{"Abbott", "Banerjee", "Castillo", "Dubois", "Eriksen", "Fontaine", "Gallagher", "Haddad", "Ivanov", "Jensen",
		"Kowalski", "Lindqvist", "Marchetti", "Nakamura", "Okafor", "Petrov", "Quintero", "Rosen", "Sato", "Tanaka", "Ulrich", "Vargas",
		"Whitfield", "Xu", "Yilmaz", "Zielinski", "Brennan", "Calloway", "Delgado", "Ellison", "Faulkner", "Goldberg", "Hollis", "Ibarra"}
)

// providers staff the simulated clinics. Each holds one appointment per slot, which bounds
// daily capacity the way a real roster would. Names are unique across the group, since the
// schema stops a provider holding two appointments at one time whatever the practice.
var providers = buildProviders()

// providersAt are the providers of each practice, in roster order.
var providersAt = func() map[int64][]provider {
	out := make(map[int64][]provider)
	for _, p := range providers {
		out[p.PracticeID] = append(out[p.PracticeID], p)
	}
	return out
}()

func buildProviders() []provider {
	out := []provider{
		{"Dr Amelia Hart", "General Practice", 1},
		{"Dr Rajesh Iyer", "General Practice", 1},
		{"Dr Sofia Moreno", "General Practice", 1},
		{"Dr Liam O'Connor", "Paediatrics", 1},
		{"Dr Mei Chen", "Paediatrics", 1},
		{"Dr Kwame Mensah", "Cardiology", 1},
		{"Dr Hannah Schultz", "Dermatology", 1},
		{"Dr Yusuf Rahman", "Orthopaedics", 1},
		{"Nurse Grace Kim", "Immunisation", 1},
	}
	used := map[string]bool{emergencyProvider.Name: true}
	for _, p := range out {
		used[p.Name] = true
	}
	k := 0
	for _, pr := range practices[1:] {
		for i := range providerCounts[pr.ID] {
			dept := departmentMix[i%len(departmentMix)]
			title := "Dr"
			if dept == "Immunisation" {
				title = "Nurse"
			}
			var name string
			for {
				name = fmt.Sprintf("%s %s %s", title, firstNames[(k*7)%len(firstNames)], lastNames[(k*11+5)%len(lastNames)])
				k++
				if !used[name] {
					break
				}
			}
			used[name] = true
			out = append(out, provider{name, dept, pr.ID})
		}
	}
	return out
}

// emergencyProvider sees walk-in emergency patients.
var emergencyProvider = provider{"Dr Elena Petrova", "Emergency", 0}

var appointmentReasons = map[string][]string{
	"General Practice": {"Annual check-up", "Persistent cough", "Blood pressure review", "Medication review", "Fatigue", "Back pain", "Follow-up consultation"},
	"Paediatrics":      {"Child wellness check", "Ear infection", "Fever", "Growth assessment", "Asthma review"},
	"Cardiology":       {"Chest pain assessment", "ECG follow-up", "Palpitations", "Hypertension management"},
	"Dermatology":      {"Skin rash", "Mole check", "Eczema flare-up", "Acne treatment"},
	"Orthopaedics":     {"Knee pain", "Post-fracture review", "Shoulder injury", "Sports injury"},
	"Immunisation":     {"Influenza vaccination", "Travel vaccination", "Tetanus booster"},
}

var walkInReasons = []string{"Minor laceration", "Sprained ankle", "Sore throat", "Urinary tract infection", "Allergic reaction"}

var emergencyReasons = []string{"Severe abdominal pain", "Shortness of breath", "Head injury", "High fever", "Chest pain"}

// diagnoses are ICD-10 codes recorded when a visit completes.
var diagnoses = []string{"J06.9", "I10", "E11.9", "M54.5", "J45.909", "L30.9", "S93.401A", "R50.9", "Z00.00", "Z23", "N39.0", "K21.9"}

// generator produces realistic, reproducible patient data.
type generator struct {
	seed uint64
	rng  *rand.Rand
	fake *gofakeit.Faker
}

func newGenerator(seed uint64) *generator {
	return &generator{
		seed: seed,
		rng:  rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
		fake: gofakeit.New(seed),
	}
}

// practice picks the practice a new patient registers at, in proportion to how many
// providers each has.
func (g *generator) practice() int64 {
	r := g.rng.IntN(len(providers))
	for _, pr := range practices {
		if r < len(providersAt[pr.ID]) {
			return pr.ID
		}
		r -= len(providersAt[pr.ID])
	}
	return DefaultPracticeID
}

// providerAt picks a bookable provider of a practice.
func (g *generator) providerAt(practice int64) provider {
	ps := providersAt[practice]
	if len(ps) == 0 {
		ps = providers
	}
	return ps[g.rng.IntN(len(ps))]
}

// walkInProvider picks a general practitioner of a practice to see a walk-in.
func (g *generator) walkInProvider(practice int64) provider {
	var gps []provider
	for _, p := range providersAt[practice] {
		if p.Department == "General Practice" {
			gps = append(gps, p)
		}
	}
	if len(gps) == 0 {
		return providers[g.rng.IntN(3)]
	}
	return gps[g.rng.IntN(len(gps))]
}

// appointmentType draws why a patient is coming. Immunisation is mostly routine and
// orthopaedics is seen in person.
func (g *generator) appointmentType(department string) string {
	r := g.rng.Float64()
	switch department {
	case "Immunisation":
		switch {
		case r < 0.6:
			return TypeAnnual
		case r < 0.7:
			return TypeNewPatient
		}
		return TypeFollowUp
	case "Orthopaedics":
		switch {
		case r < 0.2:
			return TypeNewPatient
		case r < 0.3:
			return TypeUrgent
		case r < 0.45:
			return TypeAnnual
		}
		return TypeFollowUp
	}
	switch {
	case r < 0.15:
		return TypeNewPatient
	case r < 0.55:
		return TypeFollowUp
	case r < 0.72:
		return TypeAnnual
	case r < 0.82:
		return TypeUrgent
	}
	return TypeTelehealth
}

// confirmRate is the share of reminded patients who answer yes. An appointment booked for
// later the same day gives its patient little time, so 0.80 gives 77 to 78 in 100 confirmed
// overall (0.773 in TestConfirmationRateIsAboutSeventyEightPercent).
const confirmRate = 0.80

// maxAnswerTime is the longest a patient takes to answer a reminder, and the answer always
// comes before the appointment.
const maxAnswerTime = 6 * time.Hour

// fate says whether the patient of appointment id will confirm after the reminder, and how
// far into the time between the reminder and the answer's limit (maxAnswerTime, or the
// appointment if it is sooner) they answer, as a fraction. It is a hash of the seed and the
// id, not a draw, so it needs no state: a run that resumes on a database it left half way
// decides the same.
func (g *generator) fate(id int64) (confirms bool, fraction float64) {
	h := mix(g.seed ^ uint64(id)*0x9e3779b97f4a7c15)
	confirms = float64(h>>11)/(1<<53) < confirmRate
	fraction = 0.05 + 0.85*float64(mix(h)>>11)/(1<<53)
	return confirms, fraction
}

// mix is the SplitMix64 finaliser.
func mix(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

func (g *generator) pick(xs []string) string { return xs[g.rng.IntN(len(xs))] }

func (g *generator) chance(p float64) bool { return g.rng.Float64() < p }

// patient generates a new patient registered at time now. MRNs are
// allocated sequentially, as hospital systems do, so they never collide
// when a run resumes with the same seed.
func (g *generator) patient(now time.Time, seq int64) Patient {
	sex := "F"
	switch r := g.rng.Float64(); {
	case r < 0.49:
		sex = "M"
	case r < 0.51:
		sex = "X"
	}
	first := g.fake.FirstName()
	last := g.fake.LastName()
	addr := g.fake.Address()
	return Patient{
		MRN:         fmt.Sprintf("M%09d", seq),
		FirstName:   first,
		LastName:    last,
		DateOfBirth: g.dateOfBirth(now),
		Sex:         sex,
		Phone:       g.fake.Phone(),
		Email:       g.email(first, last),
		Address:     addr.Street,
		City:        addr.City,
		State:       addr.State,
		Postcode:    addr.Zip,
	}
}

// dateOfBirth draws ages from a rough population pyramid: more adults
// than children or the very old.
func (g *generator) dateOfBirth(now time.Time) time.Time {
	var age int
	switch r := g.rng.Float64(); {
	case r < 0.18:
		age = g.rng.IntN(18)
	case r < 0.83:
		age = 18 + g.rng.IntN(47)
	default:
		age = 65 + g.rng.IntN(31)
	}
	dob := now.AddDate(-age, 0, -g.rng.IntN(365))
	return time.Date(dob.Year(), dob.Month(), dob.Day(), 0, 0, 0, 0, time.UTC)
}

func (g *generator) email(first, last string) string {
	if g.chance(0.12) {
		return "" // not everyone gives an email address
	}
	return fmt.Sprintf("%s.%s%d@%s", lower(first), lower(last), g.rng.IntN(100), g.pick([]string{"example.com", "example.org", "example.net"}))
}

func (g *generator) contactChange() ContactChange {
	addr := g.fake.Address()
	return ContactChange{Phone: g.fake.Phone(), Address: addr.Street, City: addr.City, State: addr.State, Postcode: addr.Zip}
}

func (g *generator) appointmentDuration(department string) time.Duration {
	switch department {
	case "Immunisation":
		return 15 * time.Minute
	case "Cardiology", "Orthopaedics":
		return 30 * time.Minute
	}
	if g.chance(0.25) {
		return 30 * time.Minute
	}
	return 15 * time.Minute
}

func lower(s string) string {
	b := []byte(s)
	out := b[:0]
	for _, c := range b {
		switch {
		case c >= 'A' && c <= 'Z':
			out = append(out, c+'a'-'A')
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			out = append(out, c)
		}
	}
	return string(out)
}
