package worker

import (
	"context"
	"encoding/hex"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lightninginv/internal/catalog"
	"lightninginv/internal/cw"
	"lightninginv/internal/protocol"
)

func TestPlanCatalog(t *testing.T) {
	base, _ := catalog.New(10)
	got, err := planCatalog(base, protocol.Plan{})
	if err != nil || got.Size() != catalog.FullSize {
		t.Fatalf("a plan without a size is %+v, %v: want the full catalogue", got.Size(), err)
	}
	got, err = planCatalog(base, protocol.Plan{SKUs: 100, Locations: 5})
	if err != nil || got.Size() != (catalog.Size{SKUs: 100, Locations: 5}) {
		t.Fatalf("%+v, %v", got.Size(), err)
	}
	for _, pl := range []protocol.Plan{{SKUs: 100}, {Locations: 5}, {SKUs: -1, Locations: 5}, {SKUs: catalog.MaxSKUs + 1, Locations: 5}, {SKUs: 5, Locations: catalog.MaxLocations + 1}} {
		if _, err := planCatalog(base, pl); err == nil {
			t.Errorf("%+v accepted", pl)
		}
	}
}

// A size that cannot be used leaves the last good catalogue in place, whatever came first.
func TestSamplingKeepsTheLastGoodCatalogue(t *testing.T) {
	base, _ := catalog.New(10)
	f := sampling{base: base, seed: 1}
	first := f.sampler(protocol.Plan{SKUs: 100, Locations: 5})
	if again := f.sampler(protocol.Plan{SKUs: 100, Locations: 5}); again != first {
		t.Error("the same size made a new sampler")
	}
	if kept := f.sampler(protocol.Plan{SKUs: -5, Locations: 5}); kept != first {
		t.Error("a size that is not valid replaced the sampler")
	}
	if next := f.sampler(protocol.Plan{SKUs: 10, Locations: 2}); next == first {
		t.Error("a new size kept the old sampler")
	}
	// With nothing good yet, the configured (full-size) catalogue stands in.
	g := sampling{base: base, seed: 1}
	if g.sampler(protocol.Plan{SKUs: -5, Locations: 5}) == nil {
		t.Fatal("no sampler")
	}
}

// planSwitch serves the plan a test sets, to a worker whose control link is kept fresh.
type planSwitch struct{ v atomic.Pointer[protocol.Plan] }

func (s *planSwitch) set(p protocol.Plan) { s.v.Store(&p) }
func (s *planSwitch) get() protocol.Plan  { return *s.v.Load() }

func parseKey(t *testing.T, key string) (sku, loc int) {
	t.Helper()
	parts := strings.Split(key, "|")
	if len(parts) != 2 || len(parts[0]) != 11 || len(parts[1]) != 8 {
		t.Fatalf("key %q is not sku|location", key)
	}
	for _, c := range parts[0][4:] {
		sku = sku*10 + int(c-'0')
	}
	for _, c := range parts[1][4:] {
		loc = loc*10 + int(c-'0')
	}
	return sku, loc
}

// The live events draw from the catalogue the plan describes, and follow it when the size changes.
func TestProducerEventsFollowThePlansSize(t *testing.T) {
	codec, _ := NewCodec(1)
	base, _ := catalog.New(10)
	fs := &fakeSender{}
	ctl := NewControl("http://unused.invalid", "tok")
	p := &Producer{Ctl: ctl, Sender: fs, Codec: codec, Catalog: base, Seed: 1}
	var sw planSwitch
	sw.set(protocol.Plan{Run: true, Rate: 200, Workers: 1, SKUs: 100, Locations: 5})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	keepFresh(ctx, ctl, sw.get)
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()

	waitFor := func(n int) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for fs.n() < n {
			if time.Now().After(deadline) {
				t.Fatalf("only %d records", fs.n())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitFor(60)
	// Switch the size, then take the keys sent after the switch has reached the producer.
	sw.set(protocol.Plan{Run: true, Rate: 200, Workers: 1, SKUs: 10, Locations: 2})
	time.Sleep(200 * time.Millisecond) // keepFresh refreshes every 20 ms
	fs.mu.Lock()
	from := len(fs.keys)
	fs.mu.Unlock()
	waitFor(from + 60)
	cancel()
	<-done

	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, k := range fs.keys[:60] {
		if sku, loc := parseKey(t, k); sku >= 100 || loc >= 5 {
			t.Fatalf("%s is outside a catalogue of 100 SKUs and 5 locations", k)
		}
	}
	for _, k := range fs.keys[from:] {
		if sku, loc := parseKey(t, k); sku >= 10 || loc >= 2 {
			t.Fatalf("%s is outside a catalogue of 10 SKUs and 2 locations", k)
		}
	}
}

// A shard of a small catalogue holds exactly the positions of its SKUs, and nothing outside the size.
func TestProducerLoadsAShardOfASmallCatalogue(t *testing.T) {
	codec, _ := NewCodec(1)
	base, _ := catalog.New(10)
	size := catalog.Size{SKUs: 100, Locations: 5}
	small, _ := base.WithSize(size)
	fs := &fakeSender{}
	ctl := NewControl("http://unused.invalid", "tok")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	keepFresh(ctx, ctl, func() protocol.Plan {
		return protocol.Plan{SeedEpoch: 1, SeedShards: []int{3}, SeedRate: SeedRecordsPerSec, SKUs: size.SKUs, Locations: size.Locations}
	})
	p := &Producer{Ctl: ctl, Sender: fs, Codec: codec, Catalog: base, Seed: 1, seedEpoch: 1}
	n, err := p.loadShard(ctx, 3, 1)
	if err != nil {
		t.Fatal(err)
	}
	// SKUs 3 and 67 are the shard's: 100 SKUs, 64 shards.
	want := small.Count(3) + small.Count(67)
	if int(n) != want || fs.n() != want {
		t.Fatalf("returned %d, sent %d, the shard holds %d", n, fs.n(), want)
	}
	for _, k := range fs.keys {
		sku, loc := parseKey(t, k)
		if !small.Stocks(catalog.SKU(sku), catalog.Location(loc)) || catalog.ShardOf(sku) != 3 {
			t.Fatalf("%s is not a position of shard 3 of the small catalogue", k)
		}
	}
}

// With fewer SKUs than shards some shards are empty: they load at once, send nothing and are done.
func TestProducerLoadsAnEmptyShard(t *testing.T) {
	codec, _ := NewCodec(1)
	base, _ := catalog.New(10)
	fs := &fakeSender{}
	ctl := NewControl("http://unused.invalid", "tok")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	keepFresh(ctx, ctl, func() protocol.Plan {
		return protocol.Plan{SeedEpoch: 1, SeedShards: []int{20}, SeedRate: SeedRecordsPerSec, SKUs: 10, Locations: 3}
	})
	p := &Producer{Ctl: ctl, Sender: fs, Codec: codec, Catalog: base, Seed: 1, seedEpoch: 1}
	n, err := p.loadShard(ctx, 20, 1)
	if err != nil || n != 0 || fs.n() != 0 {
		t.Fatalf("an empty shard returned %d, %v and sent %d", n, err, fs.n())
	}
}

// A shard is loaded for the epoch of the plan it started under: a plan of another load (or none,
// when it has gone stale) has nothing to load, and nothing is sent.
func TestProducerDoesNotLoadForAnotherEpoch(t *testing.T) {
	codec, _ := NewCodec(1)
	base, _ := catalog.New(10)
	fs := &fakeSender{}
	ctl := NewControl("http://unused.invalid", "tok")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	keepFresh(ctx, ctl, func() protocol.Plan {
		return protocol.Plan{SeedEpoch: 2, SeedShards: []int{3}, SeedRate: SeedRecordsPerSec, SKUs: 100, Locations: 5}
	})
	p := &Producer{Ctl: ctl, Sender: fs, Codec: codec, Catalog: base, Seed: 1, seedEpoch: 1}
	if _, err := p.loadShard(ctx, 3, 1); err != errLeaseLost || fs.n() != 0 {
		t.Fatalf("got %v and %d records, want the lease lost and nothing sent", err, fs.n())
	}
}

var (
	skuInSQL = regexp.MustCompile(`SKU-(\d{7})`)
	locInSQL = regexp.MustCompile(`LOC-(\d{4})`)
	hexInSQL = regexp.MustCompile(`key = x'([0-9a-f]+)'`)
)

func numberIn(t *testing.T, re *regexp.Regexp, s string) []int {
	t.Helper()
	var out []int
	for _, m := range re.FindAllStringSubmatch(s, -1) {
		n := 0
		for _, c := range m[1] {
			n = n*10 + int(c-'0')
		}
		out = append(out, n)
	}
	return out
}

// The queries ask for SKUs and locations of the catalogue the plan describes, in every scenario,
// and follow it when the size changes. With no misses, nothing asked for is outside it.
func TestQuerierFollowsThePlansSize(t *testing.T) {
	base, _ := catalog.New(10)
	var mu sync.Mutex
	var sqls []string
	q := &Querier{
		Ctl: NewControl("http://unused.invalid", "tok"), Rec: cw.NewRecorder(), Pub: &fakePub{secs: map[string][]*cw.Second{}},
		Topic: "inventory_positions", Catalog: base, MissRatio: 0, Seed: 5,
		Query: func(_ context.Context, sql string) (int, error) {
			mu.Lock()
			sqls = append(sqls, sql)
			mu.Unlock()
			return 1, nil
		},
	}
	var sw planSwitch
	sw.set(protocol.Plan{Run: true, Rate: 400, Workers: 1, SKUs: 100, Locations: 5})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	keepFresh(ctx, q.Ctl, sw.get)
	done := make(chan struct{})
	go func() { q.Run(ctx); close(done) }()
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(sqls) }
	waitFor := func(n int) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for count() < n {
			if time.Now().After(deadline) {
				t.Fatalf("only %d queries", count())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitFor(150)
	sw.set(protocol.Plan{Run: true, Rate: 400, Workers: 1, SKUs: 10, Locations: 2})
	time.Sleep(200 * time.Millisecond)
	from := count()
	waitFor(from + 150)
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	check := func(sql string, skus, locs int) {
		t.Helper()
		if m := hexInSQL.FindStringSubmatch(sql); m != nil {
			raw, err := hex.DecodeString(m[1])
			if err != nil {
				t.Fatal(err)
			}
			sku, loc := parseKey(t, string(raw))
			if sku >= skus || loc >= locs {
				t.Fatalf("the key look-up %q is outside %d SKUs and %d locations", raw, skus, locs)
			}
			return
		}
		for _, n := range numberIn(t, skuInSQL, sql) {
			if n >= skus {
				t.Fatalf("%q asks for a SKU outside %d", sql, skus)
			}
		}
		for _, n := range numberIn(t, locInSQL, sql) {
			if n >= locs {
				t.Fatalf("%q asks for a location outside %d", sql, locs)
			}
		}
	}
	for _, sql := range sqls[:150] {
		check(sql, 100, 5)
	}
	for _, sql := range sqls[from:] {
		check(sql, 10, 2)
	}
}
