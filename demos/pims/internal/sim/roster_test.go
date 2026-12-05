package sim

import (
	"strings"
	"testing"
	"time"
)

func TestRosterHasEightPracticesAndSixtyProviders(t *testing.T) {
	if len(practices) != 8 {
		t.Fatalf("%d practices, want 8", len(practices))
	}
	if len(providers) != 60 {
		t.Fatalf("%d providers, want 60", len(providers))
	}
	names := map[string]bool{emergencyProvider.Name: true}
	ids := map[int64]bool{}
	for i, pr := range practices {
		if pr.ID != int64(i+1) || ids[pr.ID] {
			t.Errorf("practice %q has id %d at position %d: ids are 1, 2, 3 ... in order", pr.Name, pr.ID, i)
		}
		ids[pr.ID] = true
		if pr.Name == "" || pr.City == "" || pr.Timezone == "" || pr.OpenedAt.IsZero() || !pr.OpenedAt.Equal(pr.OpenedAt.Truncate(24*time.Hour)) {
			t.Errorf("practice %+v is incomplete", pr)
		}
		if n := len(providersAt[pr.ID]); n < 7 || n > 9 {
			t.Errorf("practice %q has %d providers, want 7 to 9", pr.Name, n)
		}
	}
	for _, p := range providers {
		if names[p.Name] {
			t.Errorf("provider name %q is used twice: the schema's provider and time key needs it to be unique", p.Name)
		}
		names[p.Name] = true
		if !ids[p.PracticeID] {
			t.Errorf("%s is at practice %d, which does not exist", p.Name, p.PracticeID)
		}
		if len(appointmentReasons[p.Department]) == 0 {
			t.Errorf("%s works in %q, which has no appointment reasons", p.Name, p.Department)
		}
		if strings.HasPrefix(p.Name, "Nurse ") != (p.Department == "Immunisation") {
			t.Errorf("%s: only immunisation is given by a nurse", p.Name)
		}
	}
}

func TestEveryPracticeHasGeneralPractitionersAndTheRosterIsStable(t *testing.T) {
	for _, pr := range practices {
		var gps int
		for _, p := range providersAt[pr.ID] {
			if p.Department == "General Practice" {
				gps++
			}
		}
		if gps < 3 {
			t.Errorf("practice %q has %d general practitioners, walk-ins need them", pr.Name, gps)
		}
	}
	// The first nine are the clinic the demo always had, in the same order: the console and its
	// tests refer to providers by position.
	first := Providers()[:9]
	want := []string{"Dr Amelia Hart", "Dr Rajesh Iyer", "Dr Sofia Moreno", "Dr Liam O'Connor", "Dr Mei Chen", "Dr Kwame Mensah", "Dr Hannah Schultz", "Dr Yusuf Rahman", "Nurse Grace Kim"}
	for i, p := range first {
		if p.Name != want[i] || p.PracticeID != DefaultPracticeID {
			t.Errorf("provider %d = %+v, want %s at practice 1", i, p, want[i])
		}
	}
	// Built twice, the roster is the same: ids and names are deterministic.
	again := buildProviders()
	for i := range again {
		if again[i] != providers[i] {
			t.Fatalf("provider %d differs between builds: %+v and %+v", i, again[i], providers[i])
		}
	}
}

func TestLookupProviderAndPractices(t *testing.T) {
	p, ok := LookupProvider(providers[30].Name)
	if !ok || p.PracticeID != providers[30].PracticeID || p.Department != providers[30].Department {
		t.Errorf("LookupProvider = %+v, %v", p, ok)
	}
	if _, ok := LookupProvider(emergencyProvider.Name); ok {
		t.Error("the emergency desk takes no appointments")
	}
	got := Practices()
	got[0].Name = "changed"
	if practices[0].Name == "changed" {
		t.Error("Practices returned the roster itself")
	}
}

func TestNewPatientsSpreadOverPracticesByTheirSize(t *testing.T) {
	g := newGenerator(1)
	counts := map[int64]int{}
	const n = 60000
	for range n {
		counts[g.practice()]++
	}
	for _, pr := range practices {
		want := float64(len(providersAt[pr.ID])) / float64(len(providers))
		if got := float64(counts[pr.ID]) / n; got < want*0.9 || got > want*1.1 {
			t.Errorf("practice %d gets %.3f of the patients, want about %.3f", pr.ID, got, want)
		}
	}
}

func TestFateIsDeterministicAndConfirmsAboutEightyPercent(t *testing.T) {
	a, b := newGenerator(5), newGenerator(5)
	other := newGenerator(6)
	var yes, differs int
	const n = 50000
	for id := int64(1); id <= n; id++ {
		c1, f1 := a.fate(id)
		c2, f2 := b.fate(id)
		if c1 != c2 || f1 != f2 {
			t.Fatalf("fate(%d) differs between two generators of one seed", id)
		}
		if f1 < 0.05 || f1 > 0.9 {
			t.Fatalf("fate(%d) answers at %.3f of the wait", id, f1)
		}
		if c1 {
			yes++
		}
		if c3, _ := other.fate(id); c3 != c1 {
			differs++
		}
	}
	if rate := float64(yes) / n; rate < 0.79 || rate > 0.81 {
		t.Errorf("%.3f confirm, want %.2f", rate, confirmRate)
	}
	if differs == 0 {
		t.Error("another seed decides the same for every appointment")
	}
}

func TestAppointmentTypesFollowTheDepartment(t *testing.T) {
	g := newGenerator(3)
	seen := map[string]map[string]int{}
	for range 20000 {
		for _, d := range []string{"General Practice", "Immunisation", "Orthopaedics"} {
			if seen[d] == nil {
				seen[d] = map[string]int{}
			}
			seen[d][g.appointmentType(d)]++
		}
	}
	if seen["Immunisation"][TypeUrgent] != 0 || seen["Immunisation"][TypeTelehealth] != 0 {
		t.Errorf("immunisation is not urgent or by video: %v", seen["Immunisation"])
	}
	if seen["Orthopaedics"][TypeTelehealth] != 0 {
		t.Errorf("orthopaedics is seen in person: %v", seen["Orthopaedics"])
	}
	gp := seen["General Practice"]
	for _, typ := range []string{TypeNewPatient, TypeFollowUp, TypeAnnual, TypeUrgent, TypeTelehealth} {
		if gp[typ] == 0 {
			t.Errorf("general practice never has a %s appointment", typ)
		}
	}
	if gp[TypeFollowUp] < gp[TypeNewPatient] {
		t.Errorf("follow-ups (%d) should be the commonest, not new patients (%d)", gp[TypeFollowUp], gp[TypeNewPatient])
	}
}
