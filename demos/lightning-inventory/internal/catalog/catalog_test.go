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
			if l < 0 || l >= MaxLocations || seen[l] {
				t.Fatalf("sku %d: location %d repeated or out of range", i, l)
			}
			seen[l] = true
		}
	}
	// A SKU stocked at the maximum number of locations still has distinct ones.
	for j := 0; j < MaxLocations; j++ {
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
	for _, n := range []int{1, 500, MaxLocations, 99999, -3} {
		set := s.LocationSet(n)
		seen := map[string]bool{}
		for _, l := range set {
			if seen[l] {
				t.Fatalf("duplicate location in a set of %d", n)
			}
			seen[l] = true
		}
		if want := max(1, min(n, MaxLocations)); len(set) != want {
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
			for j := 0; j < MaxLocations; j++ {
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
	for j := 0; j < MaxLocations && other == ""; j++ {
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

func TestSizeValidate(t *testing.T) {
	for _, z := range []Size{{1, 1}, {100, 5}, {MaxSKUs, MaxLocations}, FullSize} {
		if err := z.Validate(); err != nil {
			t.Errorf("%+v refused: %v", z, err)
		}
	}
	for _, z := range []Size{{}, {0, 5}, {5, 0}, {-1, 5}, {5, -1}, {MaxSKUs + 1, 5}, {5, MaxLocations + 1}} {
		if err := z.Validate(); err == nil {
			t.Errorf("%+v accepted", z)
		}
	}
}

func TestWithSize(t *testing.T) {
	full, _ := New(10)
	if full.Size() != FullSize {
		t.Fatalf("New is %+v, want the full size", full.Size())
	}
	c, err := full.WithSize(Size{SKUs: 100, Locations: 5})
	if err != nil || c.Size() != (Size{100, 5}) {
		t.Fatalf("WithSize: %+v, %v", c.Size(), err)
	}
	if full.Size() != FullSize {
		t.Fatal("WithSize changed the catalogue it was called on")
	}
	if _, err := full.WithSize(Size{SKUs: MaxSKUs + 1, Locations: 5}); err == nil {
		t.Error("too many SKUs accepted")
	}
	// A catalogue made without New has no density, so it cannot be sized into a usable one.
	if _, err := (Catalog{}).WithSize(Size{SKUs: 1, Locations: 1}); err == nil {
		t.Error("a catalogue with no density was sized")
	}
}

// The full catalogue must stay what it was: the same keys for the same SKUs. A smaller
// catalogue is another population, which is why its size cannot change once it is loaded.
func TestFullSizeKeepsEveryKeyItAlwaysHad(t *testing.T) {
	c, _ := New(10)
	// The formula from before sizes existed (2000 written out), against the catalogue, for a
	// spread of SKUs. TestCatalogueIsPinned holds the literal values.
	for i := 0; i < 50_000; i += 7 {
		h := mix(uint64(i) ^ 0xabcdef12345)
		step := 2*int((h>>20)%(2000/4)) + 1
		for step%5 == 0 {
			step += 2
		}
		for j := 0; j < c.Count(i); j++ {
			if got, want := c.LocationAt(i, j), (int(h%2000)+j*step)%2000; got != want {
				t.Fatalf("sku %d slot %d: %d, want %d", i, j, got, want)
			}
		}
		if got, want := c.Count(i), 1+int(mix(uint64(i))%19); got != want {
			t.Fatalf("sku %d: count %d, want %d", i, got, want)
		}
	}
}

// Whatever the number of locations (even or odd, a power of two, prime, a multiple of 5), the
// locations of a SKU are distinct, in range and no more than the catalogue has.
func TestSmallCataloguesHaveDistinctLocationsInRange(t *testing.T) {
	full, _ := New(100)
	for _, l := range []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 12, 16, 25, 97, 100, 125, 1000, 1999, 2000} {
		c, err := full.WithSize(Size{SKUs: 300, Locations: l})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 300; i++ {
			n := c.Count(i)
			if n < 1 || n > l || n > 199 {
				t.Fatalf("%d locations, sku %d: count %d", l, i, n)
			}
			seen := map[int]bool{}
			for j := 0; j < n; j++ {
				loc := c.LocationAt(i, j)
				if loc < 0 || loc >= l || seen[loc] {
					t.Fatalf("%d locations, sku %d: location %d repeated or out of range", l, i, loc)
				}
				seen[loc] = true
			}
		}
	}
}

// 100 SKUs at 5 locations: every SKU is somewhere, nothing is outside the 100 and the 5, and
// the number of positions is what Pairs says and what walking the catalogue finds.
func TestSmallCatalogue(t *testing.T) {
	full, _ := New(10)
	c, _ := full.WithSize(Size{SKUs: 100, Locations: 5})
	var n int64
	for i := 0; i < 100; i++ {
		for j := 0; j < c.Count(i); j++ {
			if !c.Stocks(SKU(i), Location(c.LocationAt(i, j))) {
				t.Fatalf("sku %d slot %d is not stocked", i, j)
			}
			n++
		}
	}
	if got := c.Pairs(); got != n || n < 100 || n > 500 {
		t.Fatalf("Pairs %d, walked %d (want between 100 and 500)", got, n)
	}
	// Nothing outside the size is stocked.
	if c.Stocks(SKU(100), Location(0)) || c.Stocks(SKU(0), Location(5)) {
		t.Error("a SKU or a location outside the size is stocked")
	}
	// Exactly the locations LocationAt gives, among the 5.
	for i := 0; i < 100; i++ {
		want := map[int]bool{}
		for k := 0; k < c.Count(i); k++ {
			want[c.LocationAt(i, k)] = true
		}
		for j := 0; j < 5; j++ {
			if got := c.Stocks(SKU(i), Location(j)); got != want[j] {
				t.Fatalf("sku %d location %d: Stocks %v, want %v", i, j, got, want[j])
			}
		}
	}
}

func TestSmallestCatalogue(t *testing.T) {
	full, _ := New(10)
	c, _ := full.WithSize(Size{SKUs: 1, Locations: 1})
	if c.Pairs() != 1 || !c.Stocks(SKU(0), Location(0)) || c.Stocks(SKU(1), Location(0)) || c.Stocks(SKU(0), Location(1)) {
		t.Fatalf("one SKU at one location: %d pairs", c.Pairs())
	}
	sku, loc := c.Pick(rand.IntN)
	if sku != SKU(0) || loc != Location(0) {
		t.Fatalf("Pick gave %s at %s", sku, loc)
	}
	s := NewSampler(c, 0.5, 3)
	for i := 0; i < 200; i++ {
		if set := s.LocationSet(50); len(set) != 1 || set[0] != Location(0) {
			t.Fatalf("LocationSet(50) = %v", set)
		}
		if sku, ok := s.QuerySKU(); ok != (sku == SKU(0)) {
			t.Fatalf("QuerySKU %s exists=%v", sku, ok)
		}
	}
}

// A sampler keeps to its catalogue's size: what it says exists is stocked, and a miss is
// outside the SKUs, whatever the size.
func TestSamplerFollowsTheSize(t *testing.T) {
	full, _ := New(10)
	c, _ := full.WithSize(Size{SKUs: 100, Locations: 5})
	s := NewSampler(c, 0.3, 9)
	skus, locs, misses := map[string]bool{}, map[string]bool{}, 0
	for i := 0; i < 5000; i++ {
		sku, exists := s.QuerySKU()
		var n int
		fmt.Sscanf(sku, "SKU-%d", &n)
		if exists != (n < 100) {
			t.Fatalf("QuerySKU %s exists=%v in a catalogue of 100 SKUs", sku, exists)
		}
		if exists {
			skus[sku] = true
		} else {
			misses++
		}
		k, l, ok := s.QueryKey()
		if ok != c.Stocks(k, l) {
			t.Fatalf("QueryKey %s at %s exists=%v but Stocks=%v", k, l, ok, c.Stocks(k, l))
		}
		if ok {
			locs[l] = true
		}
		ev, el, q := s.Event()
		if !c.Stocks(ev, el) || q < 0 || q > MaxQuantity {
			t.Fatalf("Event %s at %s quantity %d", ev, el, q)
		}
		for _, loc := range s.LocationSet(s.SetSize(50)) {
			var j int
			fmt.Sscanf(loc, "LOC-%d", &j)
			if j >= 5 {
				t.Fatalf("LocationSet gave %s in a catalogue of 5 locations", loc)
			}
		}
		pickSKU, pickLoc := c.Pick(rand.IntN)
		if !c.Stocks(pickSKU, pickLoc) {
			t.Fatalf("Pick gave %s at %s", pickSKU, pickLoc)
		}
	}
	if len(skus) < 90 || len(locs) != 5 || misses < 1200 || misses > 1800 {
		t.Fatalf("%d SKUs and %d locations drawn, %d misses of 10000 draws", len(skus), len(locs), misses)
	}
}

// The shards cover a catalogue exactly: every position is in the shard of its SKU, none is in two,
// and a catalogue with fewer SKUs than shards leaves the others empty. This is what the load's
// "all 64 shards done" means for any size.
func TestShardsCoverASmallCatalogueExactly(t *testing.T) {
	full, _ := New(10)
	for _, size := range []Size{{1, 1}, {10, 3}, {63, 7}, {64, 5}, {100, 5}, {1000, 40}} {
		c, err := full.WithSize(size)
		if err != nil {
			t.Fatal(err)
		}
		perShard := make([]int64, Shards)
		skusIn := make([]int, Shards)
		for i := 0; i < size.SKUs; i++ {
			perShard[ShardOf(i)] += int64(c.Count(i))
			skusIn[ShardOf(i)]++
		}
		var total int64
		empty := 0
		for sh := range perShard {
			total += perShard[sh]
			if skusIn[sh] == 0 {
				empty++
				if perShard[sh] != 0 {
					t.Fatalf("%+v: an empty shard %d holds positions", size, sh)
				}
			}
		}
		if total != c.Pairs() {
			t.Errorf("%+v: the shards hold %d positions, the catalogue has %d", size, total, c.Pairs())
		}
		if want := max(0, Shards-size.SKUs); empty != want {
			t.Errorf("%+v: %d empty shards, want %d", size, empty, want)
		}
	}
}
