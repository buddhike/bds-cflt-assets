// Package catalog defines the inventory population the demo produces and queries: which
// SKUs exist, which locations stock each one, and how a query picks its keys.
//
// The population is a pure function of its size (SKUs and locations) and its density
// (locations per SKU), so the simulator, the loader and the query generator, on any number of
// tasks, agree on it without sharing a file. The largest catalogue, MaxSKUs by MaxLocations at
// the default density, is the one the demo always had: a smaller one is the same function with
// fewer SKUs and locations, and the largest produces the very keys it produced before sizes
// existed.
package catalog

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
)

const (
	// MaxSKUs is the most SKUs a catalogue has: SKU-0000000 .. SKU-0999999.
	MaxSKUs = 1_000_000
	// MaxLocations is the most locations (stores) a catalogue has: LOC-0000 .. LOC-1999.
	MaxLocations = 2000
	// Shards is how many parts the one-off load of the catalogue is split in. Control
	// leases a shard to a producer task; SKU i belongs to shard i % Shards.
	Shards = 64
	// MaxQuantity is the largest quantity a simulated position holds.
	MaxQuantity = 500

	// DefaultLocationsPerSKU is the mean number of locations that stock a SKU.
	DefaultLocationsPerSKU = 10
	// MaxLocationsPerSKU bounds LOCATIONS_PER_SKU: the catalogue must stay loadable.
	MaxLocationsPerSKU = 100
)

// Size is how many SKUs and locations a catalogue has. SKU i exists for i < SKUs and location j
// for j < Locations.
type Size struct {
	SKUs      int `json:"skus"`
	Locations int `json:"locations"`
}

// FullSize is the largest catalogue, the one the demo was built for: about 10 million positions
// at the default density.
var FullSize = Size{SKUs: MaxSKUs, Locations: MaxLocations}

// Validate refuses a size outside 1..MaxSKUs SKUs and 1..MaxLocations locations.
func (z Size) Validate() error {
	if z.SKUs < 1 || z.SKUs > MaxSKUs {
		return fmt.Errorf("the catalogue has 1 to %d SKUs", MaxSKUs)
	}
	if z.Locations < 1 || z.Locations > MaxLocations {
		return fmt.Errorf("the catalogue has 1 to %d locations", MaxLocations)
	}
	return nil
}

// Catalog is the population for one size and one density.
type Catalog struct {
	avg       int
	skus      int
	locations int
}

// New returns the full-size catalogue where a SKU is stocked at 1..2*avg-1 locations (mean
// avg). WithSize makes a smaller one.
func New(avgLocationsPerSKU int) (Catalog, error) {
	if avgLocationsPerSKU < 1 || avgLocationsPerSKU > MaxLocationsPerSKU {
		return Catalog{}, fmt.Errorf("locations per SKU must be 1..%d", MaxLocationsPerSKU)
	}
	return Catalog{avg: avgLocationsPerSKU, skus: MaxSKUs, locations: MaxLocations}, nil
}

// WithSize returns the catalogue of the same density with z SKUs and locations. A SKU is
// stocked at 1..min(2*avg-1, z.Locations) locations, so a catalogue with few locations has
// fewer positions per SKU than its density says: five locations hold a SKU at one to five of
// them.
func (c Catalog) WithSize(z Size) (Catalog, error) {
	if c.avg == 0 {
		return Catalog{}, errors.New("the catalogue has no density")
	}
	if err := z.Validate(); err != nil {
		return Catalog{}, err
	}
	c.skus, c.locations = z.SKUs, z.Locations
	return c, nil
}

// Size is the catalogue's number of SKUs and locations.
func (c Catalog) Size() Size { return Size{SKUs: c.skus, Locations: c.locations} }

// SKU is the id of SKU number i.
func SKU(i int) string { return "SKU-" + pad(i, 7) }

// Location is the id of location number j.
func Location(j int) string { return "LOC-" + pad(j, 4) }

// Key is the Kafka record key of a position: one per sku and location pair.
func Key(sku, location string) string { return sku + "|" + location }

func pad(n, width int) string {
	s := strconv.Itoa(n)
	for len(s) < width {
		s = "0" + s
	}
	return s
}

// mix is splitmix64: a fixed, fast hash, so the catalogue never changes between builds.
func mix(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// Count is how many locations stock SKU number i: 1..2*avg-1, and never more than the
// catalogue has locations.
func (c Catalog) Count(i int) int {
	return 1 + int(mix(uint64(i))%uint64(min(2*c.avg-1, c.locations)))
}

// LocationAt is the j-th location (j < Count(i)) that stocks SKU number i. The locations
// of a SKU are distinct: they walk the ring of the catalogue's locations with a step coprime
// to it. At MaxLocations (2000 = 2^4 * 5^3) that is an odd step that is not a multiple of 5,
// as it always was.
func (c Catalog) LocationAt(i, j int) int {
	h := mix(uint64(i) ^ 0xabcdef12345)
	start := int(h % uint64(c.locations))
	step := 2*int((h>>20)%uint64(max(c.locations/4, 1))) + 1
	for gcd(step, c.locations) != 1 {
		step += 2
	}
	return (start + j*step) % c.locations
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// Pairs is how many sku and location pairs are in the catalogue. It walks every SKU, so a
// caller that needs it more than once keeps the answer.
func (c Catalog) Pairs() int64 {
	var n int64
	for i := 0; i < c.skus; i++ {
		n += int64(c.Count(i))
	}
	return n
}

// Pick returns a random position the catalogue stocks: a SKU, and one of the locations that
// stock it. intn returns a number in [0, n): pass math/rand/v2's IntN, which is safe for
// concurrent use, or a seeded source in a test.
func (c Catalog) Pick(intn func(n int) int) (sku, location string) {
	i := intn(c.skus)
	return SKU(i), Location(c.LocationAt(i, intn(c.Count(i))))
}

// Stocks reports whether the catalogue has this position: sku and location are written the
// way SKU and Location write them (nothing else is accepted, not even a sign or a space),
// and the location is one of those that stock the SKU. It is pure, so any task answers the
// same. A caller that must not trust its input checks it here before it builds a query or a
// record from it.
func (c Catalog) Stocks(sku, location string) bool {
	i, ok := idNumber(sku, "SKU-", 7, c.skus)
	if !ok {
		return false
	}
	j, ok := idNumber(location, "LOC-", 4, c.locations)
	if !ok {
		return false
	}
	for k := 0; k < c.Count(i); k++ {
		if c.LocationAt(i, k) == j {
			return true
		}
	}
	return false
}

// idNumber reads the number of an id written as prefix and exactly width ASCII digits, and
// reports whether it is below limit.
func idNumber(id, prefix string, width, limit int) (int, bool) {
	if len(id) != len(prefix)+width || id[:len(prefix)] != prefix {
		return 0, false
	}
	n := 0
	for _, d := range []byte(id[len(prefix):]) {
		if d < '0' || d > '9' {
			return 0, false
		}
		n = n*10 + int(d-'0')
	}
	return n, n < limit
}

// ShardOf is the shard SKU number i belongs to.
func ShardOf(i int) int { return i % Shards }

// Sampler picks keys for queries and live events. It is not safe for concurrent use:
// give every goroutine its own.
type Sampler struct {
	c         Catalog
	rnd       *rand.Rand
	missRatio float64
	perm      []int
}

// NewSampler returns a Sampler. missRatio is the share of queries on a SKU that does not
// exist.
func NewSampler(c Catalog, missRatio float64, seed uint64) *Sampler {
	s := &Sampler{c: c, rnd: rand.New(rand.NewPCG(seed, seed^0x5851f42d4c957f2d)), missRatio: missRatio, perm: make([]int, c.locations)}
	for i := range s.perm {
		s.perm[i] = i
	}
	return s
}

// QuerySKU returns the SKU for a query: one in the catalogue, or, with probability
// missRatio, one that is not (the numbers from the catalogue's size up).
func (s *Sampler) QuerySKU() (sku string, exists bool) {
	if s.rnd.Float64() < s.missRatio {
		return SKU(s.c.skus + s.rnd.IntN(s.c.skus)), false
	}
	return SKU(s.rnd.IntN(s.c.skus)), true
}

// QueryKey returns the sku and location of a primary key look-up: a position in the
// catalogue, or, with probability missRatio, one of a SKU that is not (the numbers from the
// catalogue's size up).
func (s *Sampler) QueryKey() (sku, location string, exists bool) {
	if s.rnd.Float64() < s.missRatio {
		return SKU(s.c.skus + s.rnd.IntN(s.c.skus)), Location(s.rnd.IntN(s.c.locations)), false
	}
	i := s.rnd.IntN(s.c.skus)
	return SKU(i), Location(s.c.LocationAt(i, s.rnd.IntN(s.c.Count(i)))), true
}

// LocationSet returns n distinct location ids chosen at random (n is clamped to
// 1..the catalogue's locations).
func (s *Sampler) LocationSet(n int) []string {
	n = max(1, min(n, s.c.locations))
	out := make([]string, n)
	for i := 0; i < n; i++ {
		j := i + s.rnd.IntN(s.c.locations-i)
		s.perm[i], s.perm[j] = s.perm[j], s.perm[i]
		out[i] = Location(s.perm[i])
	}
	return out
}

// SetSize returns a random number of locations for a by_locations query, 1..max.
func (s *Sampler) SetSize(max int) int { return 1 + s.rnd.IntN(max) }

// Event returns a random catalogue pair and a new quantity for a live event.
func (s *Sampler) Event() (sku, location string, quantity int) {
	i := s.rnd.IntN(s.c.skus)
	j := s.rnd.IntN(s.c.Count(i))
	return SKU(i), Location(s.c.LocationAt(i, j)), s.rnd.IntN(MaxQuantity + 1)
}

// Quantity returns a random quantity.
func (s *Sampler) Quantity() int { return s.rnd.IntN(MaxQuantity + 1) }
