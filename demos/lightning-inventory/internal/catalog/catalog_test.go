package catalog

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

func TestIdsAndKey(t *testing.T) {
	if SKU(42) != "SKU-0000042" || Location(7) != "LOC-0007" || Key(SKU(42), Location(7)) != "SKU-0000042|LOC-0007" {
		t.Fatal("ids changed: queries and the data would no longer match")
	}
}

// The catalogue is a function of its constants. If this fails, a change moved every key
// that was already loaded into a running demo's table.
func TestCatalogueIsPinned(t *testing.T) {
	c, _ := New(10)
	got := []int{c.Count(0), c.Count(1), c.Count(999_999), c.LocationAt(0, 0), c.LocationAt(1, 0)}
	want := []int{17, 10, 16, 1126, 1815}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("pinned value %d: got %v, want %v", i, got, want)
		}
	}
}

func TestLocationsOfASkuAreDistinctAndInRange(t *testing.T) {
	c, _ := New(10)
	for _, i := range []int{0, 1, 17, 12345, 999_999} {
		seen := map[int]bool{}
		for j := 0; j < c.Count(i); j++ {
			l := c.LocationAt(i, j)
			if l < 0 || l >= Locations || seen[l] {
				t.Fatalf("sku %d: location %d repeated or out of range", i, l)
			}
			seen[l] = true
		}
	}
	// A SKU stocked at the maximum number of locations still has distinct ones.
	for j := 0; j < Locations; j++ {
		_ = c.LocationAt(5, j)
	}
}

func TestMeanDensity(t *testing.T) {
	c, _ := New(10)
	var n int64
	for i := 0; i < 100_000; i++ {
		n += int64(c.Count(i))
	}
	if mean := float64(n) / 100_000; mean < 9.5 || mean > 10.5 {
		t.Fatalf("mean locations per sku %v, want about 10", mean)
	}
}

func TestBounds(t *testing.T) {
	if _, err := New(0); err == nil {
		t.Error("0 accepted")
	}
	if _, err := New(MaxLocationsPerSKU + 1); err == nil {
		t.Error("too many accepted")
	}
}

func TestSampler(t *testing.T) {
	c, _ := New(10)
	s := NewSampler(c, 0.2, 1)
	miss := 0
	for i := 0; i < 10_000; i++ {
		if _, ok := s.QuerySKU(); !ok {
			miss++
		}
	}
	if miss < 1500 || miss > 2500 {
		t.Fatalf("miss ratio produced %d misses of 10000, want about 2000", miss)
	}
	for _, n := range []int{1, 500, Locations, 99999, -3} {
		set := s.LocationSet(n)
		seen := map[string]bool{}
		for _, l := range set {
			if seen[l] {
				t.Fatalf("duplicate location in a set of %d", n)
			}
			seen[l] = true
		}
		if want := max(1, min(n, Locations)); len(set) != want {
			t.Fatalf("set of %d has %d", n, len(set))
		}
	}
	for i := 0; i < 1000; i++ {
		if n := s.SetSize(2000); n < 1 || n > 2000 {
			t.Fatal("set size out of range")
		}
	}
	sku, loc, q := s.Event()
	if sku == "" || loc == "" || q < 0 || q > MaxQuantity {
		t.Fatal("bad event")
	}
}

func TestQueryKey(t *testing.T) {
	c, _ := New(10)
	s := NewSampler(c, 0.2, 1)
	miss := 0
	for n := 0; n < 5000; n++ {
		sku, loc, ok := s.QueryKey()
		if !ok {
			miss++
			continue
		}
		var i int
		fmt.Sscanf(sku, "SKU-%d", &i)
		found := false
		for j := 0; j < c.Count(i); j++ {
			if Location(c.LocationAt(i, j)) == loc {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s at %s is not in the catalogue", sku, loc)
		}
	}
	if miss < 800 || miss > 1200 {
		t.Fatalf("%d misses of 5000", miss)
	}
}

// Whatever Pick returns, Stocks accepts, and the pair is written the way the producer writes it.
func TestPickReturnsStockedPairs(t *testing.T) {
	c, _ := New(10)
	rnd := rand.New(rand.NewPCG(7, 8))
	skus, locs := map[string]bool{}, map[string]bool{}
	for n := 0; n < 20_000; n++ {
		sku, loc := c.Pick(rnd.IntN)
		if !c.Stocks(sku, loc) {
			t.Fatalf("%s at %s is picked but not stocked", sku, loc)
		}
		skus[sku], locs[loc] = true, true
	}
	if len(skus) < 19_000 || len(locs) < 1500 {
		t.Fatalf("the pick is not spread: %d SKUs and %d locations in 20000", len(skus), len(locs))
	}
	// the live pick works too, and is not tied to a seed
	sku, loc := c.Pick(rand.IntN)
	if !c.Stocks(sku, loc) {
		t.Fatalf("%s at %s", sku, loc)
	}
}

// Pick draws the SKU first and then one of its locations, whatever intn says.
func TestPickUsesTheCatalogue(t *testing.T) {
	c, _ := New(10)
	for _, i := range []int{0, 1, 999_999} {
		for j := 0; j < c.Count(i); j++ {
			calls := 0
			sku, loc := c.Pick(func(n int) int {
				calls++
				if calls == 1 {
					return i
				}
				return j
			})
			if sku != SKU(i) || loc != Location(c.LocationAt(i, j)) {
				t.Fatalf("sku %d slot %d: %s at %s", i, j, sku, loc)
			}
		}
	}
}

// For a SKU, Stocks accepts exactly the locations LocationAt gives, among all 2000.
func TestStocksIsExactForASKU(t *testing.T) {
	for _, avg := range []int{1, 10, 100} {
		c, _ := New(avg)
		for _, i := range []int{0, 1, 2, 17, 12345, 999_999} {
			want := map[int]bool{}
			for k := 0; k < c.Count(i); k++ {
				want[c.LocationAt(i, k)] = true
			}
			for j := 0; j < Locations; j++ {
				if got := c.Stocks(SKU(i), Location(j)); got != want[j] {
					t.Fatalf("avg %d, sku %d, location %d: Stocks %v, want %v", avg, i, j, got, want[j])
				}
			}
		}
	}
}

func TestStocksRefusesWhatTheCatalogueDoesNotWrite(t *testing.T) {
	c, _ := New(10)
	n := SKU(0)
	l := Location(c.LocationAt(0, 0))
	if !c.Stocks(n, l) {
		t.Fatal("setup")
	}
	// a well-formed location that SKU 0 does not have
	other := ""
	for j := 0; j < Locations && other == ""; j++ {
		if !c.Stocks(n, Location(j)) {
			other = Location(j)
		}
	}
	for name, p := range map[string][2]string{
		"empty":                 {"", ""},
		"no sku":                {"", l},
		"no location":           {n, ""},
		"swapped":               {l, n},
		"lower case sku":        {"sku-0000000", l},
		"lower case location":   {n, "loc-1126"},
		"short sku":             {"SKU-000000", l},
		"long sku":              {"SKU-00000000", l},
		"short location":        {n, "LOC-112"},
		"long location":         {n, "LOC-01126"},
		"sku past the last":     {"SKU-1000000", l},
		"far past the last":     {"SKU-9999999", l},
		"location past the end": {n, "LOC-2000"},
		"a sign":                {"SKU-+000000", l},
		"a minus":               {"SKU--000001", l},
		"a space":               {"SKU- 000000", l},
		"a trailing space":      {n + " ", l},
		"a leading space":       {" " + n, l},
		"a newline":             {n + "\n", l},
		"other digits":          {"SKU-٠٠٠٠٠٠٠", l}, // Arabic-Indic digits are not 0-9
		"a hex literal":         {"SKU-0x00000", l},
		"a key":                 {Key(n, l), l},
		"sql in the sku":        {"SKU-0000000' OR '1'='1", l},
		"sql in the location":   {n, "LOC-1126' OR '1'='1"},
		"a null byte":           {n + "\x00", l},
		"a location it lacks":   {n, other},
	} {
		if c.Stocks(p[0], p[1]) {
			t.Errorf("%s: %q at %q is accepted", name, p[0], p[1])
		}
	}
	if other == "" {
		t.Fatal("SKU 0 is stocked at every location: the case is not tested")
	}
}
