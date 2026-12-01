package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lightninginv/internal/catalog"
	"lightninginv/internal/lightning"
	"lightninginv/internal/worker"
)

// fakeTable is the Lightning Table as the console sees it. With lag set, a write reaches the
// table only when the test calls apply, as a table that is updated from the topic a moment
// after the write is acknowledged.
type fakeTable struct {
	mu      sync.Mutex
	rows    map[string]int
	pending map[string]int
	lag     bool
	err     error
	lookups int
	topics  []string
	// onLookup, when set, runs at the start of every Lookup, with the 1-based call number.
	onLookup func(ctx context.Context, n int)
	// ctxErr makes a Lookup whose context has ended return its error, as the real client does.
	ctxErr bool
}

func key(sku, loc string) string { return catalog.Key(sku, loc) }

func (f *fakeTable) Lookup(ctx context.Context, topic, sku, loc string) (int, bool, error) {
	f.mu.Lock()
	f.lookups++
	n := f.lookups
	f.topics = append(f.topics, topic)
	hook, err, ctxErr := f.onLookup, f.err, f.ctxErr
	f.mu.Unlock()
	if hook != nil {
		hook(ctx, n)
	}
	if ctxErr && ctx.Err() != nil {
		return 0, false, ctx.Err()
	}
	if err != nil {
		return 0, false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	q, ok := f.rows[key(sku, loc)]
	return q, ok, nil
}

func (f *fakeTable) put(sku, loc string, q int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rows == nil {
		f.rows = map[string]int{}
	}
	f.rows[key(sku, loc)] = q
}

// apply makes the table catch up with the writes it has not shown yet.
func (f *fakeTable) apply() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k, q := range f.pending {
		f.rows[k] = q
	}
	f.pending = nil
}

func (f *fakeTable) lookupCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lookups
}

type written struct {
	sku, loc string
	quantity int32
}

type fakeWriter struct {
	mu     sync.Mutex
	writes []written
	err    error
	table  *fakeTable
	// onWrite, when set, runs at the start of every Write.
	onWrite func(ctx context.Context)
}

func (w *fakeWriter) Write(ctx context.Context, sku, loc string, q int32) (worker.Ack, error) {
	if w.onWrite != nil {
		w.onWrite(ctx)
	}
	if err := ctx.Err(); err != nil { // as the real writer, whose context has ended
		return worker.Ack{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return worker.Ack{}, w.err
	}
	w.writes = append(w.writes, written{sku, loc, q})
	if t := w.table; t != nil {
		t.mu.Lock()
		if t.lag {
			if t.pending == nil {
				t.pending = map[string]int{}
			}
			t.pending[key(sku, loc)] = int(q)
		} else {
			t.rows[key(sku, loc)] = int(q)
		}
		t.mu.Unlock()
	}
	return worker.Ack{Partition: 3, Offset: int64(100 + len(w.writes)), Elapsed: 12 * time.Millisecond}, nil
}

func (w *fakeWriter) all() []written {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]written(nil), w.writes...)
}

// console is a Service with the console configured, behind the real handler.
type console struct {
	s     *Service
	h     http.Handler
	table *fakeTable
	w     *fakeWriter
	clock *time.Time
	sku   string // a position the catalogue stocks
	loc   string
}

func newConsole(t *testing.T) *console {
	t.Helper()
	cat, err := catalog.New(10)
	if err != nil {
		t.Fatal(err)
	}
	table := &fakeTable{rows: map[string]int{}}
	w := &fakeWriter{table: table}
	clock := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	s := New(Options{DemoName: "d", Region: "us-east-1", Topic: "inventory_positions", Namespace: "ns",
		AccessToken: access, WorkerToken: wtok, Tables: &fakeTables{phase: lightning.PhaseActive},
		Catalog: cat, Positions: table, Writer: w, Now: func() time.Time { return clock }})
	s.setTable(lightning.PhaseActive, "", "")
	c := &console{s: s, h: newHandler(t, s), table: table, w: w, clock: &clock}
	c.sku = catalog.SKU(0)
	c.loc = catalog.Location(cat.LocationAt(0, 0))
	return c
}

func (c *console) post(path, body string) *httptest.ResponseRecorder {
	hdr := cookieHdr()
	hdr[CSRFHeader] = "1"
	return do(c.h, "POST", path, hdr, body)
}

func (c *console) body(sku, loc string) string {
	return fmt.Sprintf(`{"sku":%q,"location_id":%q}`, sku, loc)
}

func (c *console) adjust(action string) *httptest.ResponseRecorder {
	return c.post("/api/inventory/adjust", fmt.Sprintf(`{"sku":%q,"location_id":%q,"action":%q}`, c.sku, c.loc, action))
}

func (c *console) query() *httptest.ResponseRecorder {
	return c.post("/api/inventory/query", c.body(c.sku, c.loc))
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("%d %q: %v", rec.Code, rec.Body.String(), err)
	}
	return m
}

func keysOf(m map[string]any) string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	return strings.Join(sortStrings(ks), ",")
}

func sortStrings(s []string) []string {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
	return s
}

func TestSelectReturnsAStockedPosition(t *testing.T) {
	c := newConsole(t)
	c.s.console.lookup = newTokenBucket(1000, 1000, *c.clock) // 200 selections here: the bound is tested apart
	cat, _ := catalog.New(10)
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		rec := c.post("/api/inventory/select", "")
		if rec.Code != 200 {
			t.Fatal(rec.Code, rec.Body.String())
		}
		m := decodeMap(t, rec)
		if keysOf(m) != "location_id,sku" {
			t.Fatalf("shape %v", keysOf(m))
		}
		sku, loc := m["sku"].(string), m["location_id"].(string)
		if !cat.Stocks(sku, loc) {
			t.Fatalf("%s at %s is selected but the catalogue does not stock it", sku, loc)
		}
		seen[sku+loc] = true
	}
	if len(seen) < 150 {
		t.Fatalf("only %d different positions in 200 selections", len(seen))
	}
	if c.table.lookupCount() != 0 || len(c.w.all()) != 0 {
		t.Fatal("Select touched the table or Kafka")
	}
}

// Select is bounded with Query: it touches neither the table nor Kafka, but a loop on it is
// still a loop, and the three routes are bounded alike.
func TestSelectSharesQuerysBound(t *testing.T) {
	c := newConsole(t)
	c.table.put(c.sku, c.loc, 10)
	for i := 0; i < MaxLookupsPerSec; i++ {
		if rec := c.post("/api/inventory/select", ""); rec.Code != 200 {
			t.Fatalf("select %d: %d", i, rec.Code)
		}
	}
	rec := c.post("/api/inventory/select", "")
	if rec.Code != 429 || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("select over the bound: %d %v", rec.Code, rec.Header())
	}
	if rec := c.query(); rec.Code != 429 {
		t.Fatalf("query after the selections used the bound: %d", rec.Code)
	}
	*c.clock = c.clock.Add(time.Second)
	if rec := c.post("/api/inventory/select", ""); rec.Code != 200 {
		t.Fatalf("after a second: %d", rec.Code)
	}
}

// The console reads at most 4 KiB of a request. A body padded past it is refused, though it is
// valid JSON that the general limit (1 MiB) would take.
func TestConsoleBodiesAreSmall(t *testing.T) {
	c := newConsole(t)
	c.table.put(c.sku, c.loc, 10)
	pad := strings.Repeat(" ", maxConsoleBody)
	for path, body := range map[string]string{
		"/api/inventory/query":  c.body(c.sku, c.loc),
		"/api/inventory/adjust": fmt.Sprintf(`{"sku":%q,"location_id":%q,"action":"sell"}`, c.sku, c.loc),
	} {
		if rec := c.post(path, body); rec.Code != 200 {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		*c.clock = c.clock.Add(time.Minute)
		if rec := c.post(path, body+pad); rec.Code != 400 {
			t.Errorf("%s padded past %d bytes: %d", path, maxConsoleBody, rec.Code)
		}
		if rec := c.post(path, pad[:maxConsoleBody/2]+body); rec.Code != 200 {
			t.Errorf("%s with a little padding: %d", path, rec.Code)
		}
		*c.clock = c.clock.Add(time.Minute)
	}
	// the other routes keep their own limit
	if rec := do(c.h, "POST", "/api/events", func() map[string]string { h := cookieHdr(); h[CSRFHeader] = "1"; return h }(), `{"rate":20}`+pad); rec.Code != 200 {
		t.Errorf("the events route took a padded body differently: %d", rec.Code)
	}
}

func TestQueryReturnsTheQuantityAndTheLatency(t *testing.T) {
	c := newConsole(t)
	c.table.put(c.sku, c.loc, 37)
	rec := c.query()
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	m := decodeMap(t, rec)
	if keysOf(m) != "found,latency_ms,location_id,quantity,queried_at,sku" {
		t.Fatalf("shape %v", keysOf(m))
	}
	if m["found"] != true || m["quantity"] != float64(37) || m["sku"] != c.sku || m["location_id"] != c.loc {
		t.Fatalf("%v", m)
	}
	if l, ok := m["latency_ms"].(float64); !ok || l < 0 {
		t.Fatalf("latency_ms %v", m["latency_ms"])
	}
	if m["queried_at"] != "2026-12-01T10:00:00Z" {
		t.Fatalf("queried_at %v", m["queried_at"])
	}
	if c.table.topics[0] != "inventory_positions" {
		t.Fatalf("looked up in %q", c.table.topics[0])
	}

	// a position the table has not got is an answer: found is false and the quantity is null
	c.table.mu.Lock()
	delete(c.table.rows, key(c.sku, c.loc))
	c.table.mu.Unlock()
	rec = c.query()
	m = decodeMap(t, rec)
	if rec.Code != 200 || m["found"] != false || m["quantity"] != nil {
		t.Fatalf("%d %v", rec.Code, m)
	}
	if !strings.Contains(rec.Body.String(), `"quantity":null`) {
		t.Fatalf("a missing quantity is null, not 0: %s", rec.Body.String())
	}
}

// The browser's pair is checked against the catalogue before anything is looked up or written:
// nothing it sends reaches the table or Kafka unless the catalogue stocks it.
func TestInventoryRefusesWhatTheCatalogueDoesNotStock(t *testing.T) {
	c := newConsole(t)
	for name, p := range map[string][2]string{
		"empty":                      {"", ""},
		"a sku of nowhere":           {"SKU-1000000", c.loc},
		"a location of nowhere":      {c.sku, "LOC-2000"},
		"lower case":                 {"sku-0000000", c.loc},
		"a key":                      {catalog.Key(c.sku, c.loc), c.loc},
		"a sign":                     {"SKU-+000000", c.loc},
		"sql in the sku":             {"SKU-0000000' OR '1'='1", c.loc},
		"sql in the location":        {c.sku, "LOC-0001'; DROP TABLE x; --"},
		"a hex literal":              {c.sku, "LOC-0x01"},
		"a stocked sku, a wrong loc": {c.sku, otherLocation(t, c)},
	} {
		for _, path := range []string{"/api/inventory/query", "/api/inventory/adjust"} {
			body := c.body(p[0], p[1])
			if strings.HasSuffix(path, "adjust") {
				body = fmt.Sprintf(`{"sku":%q,"location_id":%q,"action":"sell"}`, p[0], p[1])
			}
			if rec := c.post(path, body); rec.Code != 400 {
				t.Errorf("%s %s: %d %s", name, path, rec.Code, rec.Body.String())
			}
		}
	}
	if c.table.lookupCount() != 0 || len(c.w.all()) != 0 {
		t.Fatalf("a refused position reached the table (%d look-ups) or Kafka (%d writes)", c.table.lookupCount(), len(c.w.all()))
	}
}

// otherLocation is a well-formed location that the catalogue does not stock at c.sku.
func otherLocation(t *testing.T, c *console) string {
	t.Helper()
	cat, _ := catalog.New(10)
	for j := 0; j < catalog.MaxLocations; j++ {
		if !cat.Stocks(c.sku, catalog.Location(j)) {
			return catalog.Location(j)
		}
	}
	t.Fatal("every location stocks the sku")
	return ""
}

// The browser sends a position and, for Sell and Stock, the word: never a quantity, a delta, a
// topic or an endpoint. A body that tries is refused whole.
func TestInventoryBodiesAreStrict(t *testing.T) {
	c := newConsole(t)
	c.table.put(c.sku, c.loc, 10)
	good := c.body(c.sku, c.loc)
	for name, c2 := range map[string]struct{ path, body string }{
		"query: a quantity":   {"/api/inventory/query", fmt.Sprintf(`{"sku":%q,"location_id":%q,"quantity":5}`, c.sku, c.loc)},
		"query: a topic":      {"/api/inventory/query", fmt.Sprintf(`{"sku":%q,"location_id":%q,"topic":"x"}`, c.sku, c.loc)},
		"query: trailing":     {"/api/inventory/query", good + good},
		"query: not json":     {"/api/inventory/query", `{"sku":`},
		"query: a number sku": {"/api/inventory/query", `{"sku":42,"location_id":"LOC-0001"}`},
		"query: empty body":   {"/api/inventory/query", ``},
		"adjust: a delta":     {"/api/inventory/adjust", fmt.Sprintf(`{"sku":%q,"location_id":%q,"action":"sell","delta":-100}`, c.sku, c.loc)},
		"adjust: a quantity":  {"/api/inventory/adjust", fmt.Sprintf(`{"sku":%q,"location_id":%q,"action":"sell","quantity":999}`, c.sku, c.loc)},
		"adjust: an endpoint": {"/api/inventory/adjust", fmt.Sprintf(`{"sku":%q,"location_id":%q,"action":"sell","endpoint":"http://evil"}`, c.sku, c.loc)},
		"adjust: no action":   {"/api/inventory/adjust", good},
		"adjust: buy":         {"/api/inventory/adjust", fmt.Sprintf(`{"sku":%q,"location_id":%q,"action":"buy"}`, c.sku, c.loc)},
		"adjust: upper case":  {"/api/inventory/adjust", fmt.Sprintf(`{"sku":%q,"location_id":%q,"action":"SELL"}`, c.sku, c.loc)},
		"adjust: a number":    {"/api/inventory/adjust", fmt.Sprintf(`{"sku":%q,"location_id":%q,"action":-1}`, c.sku, c.loc)},
		"adjust: trailing":    {"/api/inventory/adjust", fmt.Sprintf(`{"sku":%q,"location_id":%q,"action":"sell"} {}`, c.sku, c.loc)},
	} {
		if rec := c.post(c2.path, c2.body); rec.Code != 400 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	if c.table.lookupCount() != 0 || len(c.w.all()) != 0 {
		t.Fatal("a refused body reached the table or Kafka")
	}
}

// Like every other state change: the access cookie and the X-LIGHTNING header.
func TestInventoryNeedsTheGateAndTheHeader(t *testing.T) {
	c := newConsole(t)
	c.table.put(c.sku, c.loc, 10)
	body := map[string]string{
		"/api/inventory/select": "",
		"/api/inventory/query":  c.body(c.sku, c.loc),
		"/api/inventory/adjust": fmt.Sprintf(`{"sku":%q,"location_id":%q,"action":"sell"}`, c.sku, c.loc),
	}
	for path, b := range body {
		if rec := do(c.h, "POST", path, map[string]string{CSRFHeader: "1"}, b); rec.Code != 401 {
			t.Errorf("%s without the cookie: %d", path, rec.Code)
		}
		if rec := do(c.h, "POST", path, map[string]string{"Authorization": "Bearer " + access, CSRFHeader: "1"}, b); rec.Code != 401 {
			t.Errorf("%s with the token as a bearer: %d", path, rec.Code)
		}
		if rec := do(c.h, "POST", path, map[string]string{"Authorization": "Bearer " + wtok, CSRFHeader: "1"}, b); rec.Code != 401 {
			t.Errorf("%s with the worker token: %d", path, rec.Code)
		}
		if rec := do(c.h, "POST", path, cookieHdr(), b); rec.Code != 403 {
			t.Errorf("%s without the header: %d", path, rec.Code)
		}
		hdr := cookieHdr()
		hdr[CSRFHeader] = "0"
		if rec := do(c.h, "POST", path, hdr, b); rec.Code != 403 {
			t.Errorf("%s with the wrong header: %d", path, rec.Code)
		}
		// a read-only method is not a way in
		if rec := do(c.h, "GET", path, cookieHdr(), ""); rec.Code != 404 {
			t.Errorf("GET %s: %d", path, rec.Code)
		}
		// nor is the worker path
		if rec := do(c.h, "POST", "/internal"+strings.TrimPrefix(path, "/api"), map[string]string{"Authorization": "Bearer " + wtok}, b); rec.Code == 200 {
			t.Errorf("/internal%s answered 200", strings.TrimPrefix(path, "/api"))
		}
	}
	if c.table.lookupCount() != 0 || len(c.w.all()) != 0 {
		t.Fatal("a refused request reached the table or Kafka")
	}
	// and with both, it works
	if rec := c.post("/api/inventory/select", ""); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
}

// A console that is off (a control task that was not given what it needs, or whose setting was
// wrong) answers 503, and the rest of the API works.
func TestInventoryIsRefusedWhenNotConfigured(t *testing.T) {
	s, _, _, _ := newSvc(t)
	s.setTable(lightning.PhaseActive, "", "")
	h := newHandler(t, s)
	hdr := cookieHdr()
	hdr[CSRFHeader] = "1"
	for _, path := range []string{"/api/inventory/select", "/api/inventory/query", "/api/inventory/adjust"} {
		if rec := do(h, "POST", path, hdr, `{}`); rec.Code != 503 {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
	if rec := do(h, "GET", "/api/state", cookieHdr(), ""); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
}

func TestInventoryNeedsAnActiveTable(t *testing.T) {
	c := newConsole(t)
	c.table.put(c.sku, c.loc, 10)
	for _, phase := range []lightning.Phase{"", lightning.PhaseProvisioning, lightning.PhaseDeleting, lightning.PhaseFailed} {
		c.s.setTable(phase, "", "")
		if rec := c.query(); rec.Code != 409 {
			t.Errorf("query while %q: %d", phase, rec.Code)
		}
		if rec := c.adjust("sell"); rec.Code != 409 {
			t.Errorf("sell while %q: %d", phase, rec.Code)
		}
	}
	if c.table.lookupCount() != 0 || len(c.w.all()) != 0 {
		t.Fatal("the console used a table that is not active")
	}
	c.s.setTable(lightning.PhaseActive, "", "")
	if rec := c.query(); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
}

// The cycle the demo is for. Sell writes one less and says only what Kafka did; the table, which
// is updated from the topic, still answers the old quantity until it has caught up.
func TestSellAndStockWriteAndTheTableLags(t *testing.T) {
	c := newConsole(t)
	c.table.lag = true
	c.table.put(c.sku, c.loc, 10)

	rec := c.adjust("sell")
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	m := decodeMap(t, rec)
	if keysOf(m) != "ack_ms,action,location_id,note,offset,partition,previous_quantity,sku,written_at,written_quantity" {
		t.Fatalf("shape %v", keysOf(m))
	}
	if m["action"] != "sell" || m["previous_quantity"] != float64(10) || m["written_quantity"] != float64(9) ||
		m["partition"] != float64(3) || m["offset"] != float64(101) || m["ack_ms"] != float64(12) ||
		m["sku"] != c.sku || m["location_id"] != c.loc || m["written_at"] != "2026-12-01T10:00:00Z" {
		t.Fatalf("%v", m)
	}
	// it does not claim the table shows the write
	note, _ := m["note"].(string)
	if !strings.Contains(note, "may still return the previous quantity") || strings.Contains(strings.ToLower(note), "updated") {
		t.Fatalf("note %q", note)
	}
	if w := c.w.all(); len(w) != 1 || w[0] != (written{c.sku, c.loc, 9}) {
		t.Fatalf("written %v", w)
	}

	// read right after the write: the table has not caught up
	if m := decodeMap(t, c.query()); m["quantity"] != float64(10) {
		t.Fatalf("a read right after the write returned %v: the demo shows the lag", m["quantity"])
	}
	c.table.apply()
	if m := decodeMap(t, c.query()); m["quantity"] != float64(9) {
		t.Fatalf("after the table caught up: %v", m["quantity"])
	}

	// Stock writes one more
	rec = c.adjust("stock")
	m = decodeMap(t, rec)
	if rec.Code != 200 || m["action"] != "stock" || m["previous_quantity"] != float64(9) || m["written_quantity"] != float64(10) || m["offset"] != float64(102) {
		t.Fatalf("%d %v", rec.Code, m)
	}
	if w := c.w.all(); len(w) != 2 || w[1] != (written{c.sku, c.loc, 10}) {
		t.Fatalf("written %v", w)
	}

	// two clicks inside the lag both read the old quantity and write the same one: that is the
	// table lagging, not the cycles interleaving, and the responses say what was read and written
	c.table.apply()
	r1, r2 := decodeMap(t, c.adjust("sell")), decodeMap(t, c.adjust("sell"))
	if r1["previous_quantity"] != float64(10) || r2["previous_quantity"] != float64(10) || r1["written_quantity"] != float64(9) || r2["written_quantity"] != float64(9) {
		t.Fatalf("%v %v", r1, r2)
	}
}

func TestAdjustRefusals(t *testing.T) {
	c := newConsole(t)
	type tc struct {
		name   string
		rows   *int // nil: no row
		action string
		status int
		want   string
	}
	n := func(v int) *int { return &v }
	for _, x := range []tc{
		{"not in the table", nil, "sell", 404, "Load the catalogue first"},
		{"stock, not in the table", nil, "stock", 404, "Load the catalogue first"},
		{"nothing to sell", n(0), "sell", 409, "the quantity is 0"},
		{"the shelf is full", n(catalog.MaxQuantity), "stock", 409, "the shelf is full"},
		{"above the range", n(catalog.MaxQuantity + 1), "sell", 409, "outside 0 to 500"},
		{"above the range, stock", n(1 << 30), "stock", 409, "outside 0 to 500"},
		{"below the range", n(-3), "stock", 409, "outside 0 to 500"},
	} {
		c.table.mu.Lock()
		delete(c.table.rows, key(c.sku, c.loc))
		c.table.mu.Unlock()
		if x.rows != nil {
			c.table.put(c.sku, c.loc, *x.rows)
		}
		*c.clock = c.clock.Add(time.Minute) // keep the rate limit out of it
		rec := c.adjust(x.action)
		if rec.Code != x.status || !strings.Contains(rec.Body.String(), x.want) {
			t.Errorf("%s: %d %s", x.name, rec.Code, rec.Body.String())
		}
	}
	if w := c.w.all(); len(w) != 0 {
		t.Fatalf("a refused adjustment wrote %v", w)
	}

	// the edges that are allowed
	for name, x := range map[string]struct {
		have   int
		action string
		want   int32
	}{
		"sell the last one": {1, "sell", 0},
		"stock from zero":   {0, "stock", 1},
		"sell from the top": {catalog.MaxQuantity, "sell", catalog.MaxQuantity - 1},
		"stock to the top":  {catalog.MaxQuantity - 1, "stock", catalog.MaxQuantity},
	} {
		c.table.put(c.sku, c.loc, x.have)
		*c.clock = c.clock.Add(time.Minute)
		if rec := c.adjust(x.action); rec.Code != 200 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
			continue
		}
		if w := c.w.all(); w[len(w)-1].quantity != x.want {
			t.Errorf("%s: wrote %d, want %d", name, w[len(w)-1].quantity, x.want)
		}
	}
}

// Adjustments run one at a time, so their read-modify-write cycles never interleave. The table
// here is instant (no lag, no other writer), so the only way two sells can write the same
// quantity is to run side by side.
func TestAdjustmentsAreSerialised(t *testing.T) {
	c := newConsole(t)
	c.s.console.adjust = newTokenBucket(1000, 1000, *c.clock) // not what this test is about
	c.table.put(c.sku, c.loc, 50)
	var active, most atomic.Int32
	c.table.onLookup = func(ctx context.Context, _ int) {
		n := active.Add(1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond) // widen the window between the read and the write
	}
	c.w.onWrite = func(context.Context) { active.Add(-1) }

	const n = 12
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = c.adjust("sell").Code
		}()
	}
	wg.Wait()
	for i, code := range codes {
		if code != 200 {
			t.Errorf("request %d: %d", i, code)
		}
	}
	if most.Load() != 1 {
		t.Fatalf("%d adjustments were between their read and their write at once", most.Load())
	}
	seen := map[int32]bool{}
	for _, w := range c.w.all() {
		if seen[w.quantity] {
			t.Fatalf("two sells wrote %d: they raced", w.quantity)
		}
		seen[w.quantity] = true
	}
	if q, _, _ := c.table.Lookup(context.Background(), "t", c.sku, c.loc); q != 50-n {
		t.Fatalf("%d sells from 50 left %d", n, q)
	}
}

func TestAdjustmentsAndQueriesAreRateLimited(t *testing.T) {
	c := newConsole(t)
	c.table.put(c.sku, c.loc, 100)
	for i := 0; i < MaxAdjustmentsPerSec; i++ {
		if rec := c.adjust("sell"); rec.Code != 200 {
			t.Fatalf("adjustment %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	before := c.table.lookupCount()
	rec := c.adjust("sell")
	if rec.Code != 429 || rec.Header().Get("Retry-After") != "1" || !strings.Contains(rec.Body.String(), "at most 5 adjustments per second") {
		t.Fatalf("over the bound: %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	if c.table.lookupCount() != before || len(c.w.all()) != MaxAdjustmentsPerSec {
		t.Fatal("a refused adjustment reached the table or Kafka")
	}
	// the bound refills at 5 per second: 200 ms is one more
	*c.clock = c.clock.Add(200 * time.Millisecond)
	if rec := c.adjust("stock"); rec.Code != 200 {
		t.Fatalf("after 200 ms: %d", rec.Code)
	}
	if rec := c.adjust("stock"); rec.Code != 429 {
		t.Fatalf("a second one at once: %d", rec.Code)
	}
	// a long pause does not bank more than the burst
	*c.clock = c.clock.Add(time.Hour)
	ok := 0
	for i := 0; i < 2*MaxAdjustmentsPerSec; i++ {
		if c.adjust("stock").Code == 200 {
			ok++
		}
	}
	if ok != MaxAdjustmentsPerSec {
		t.Fatalf("%d adjustments after an hour idle, want the burst of %d", ok, MaxAdjustmentsPerSec)
	}

	// Query has its own bound, and it does not use the adjustments'
	*c.clock = c.clock.Add(time.Hour)
	for i := 0; i < MaxLookupsPerSec; i++ {
		if rec := c.query(); rec.Code != 200 {
			t.Fatalf("query %d: %d", i, rec.Code)
		}
	}
	if rec := c.query(); rec.Code != 429 || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("query over the bound: %d", rec.Code)
	}
	*c.clock = c.clock.Add(time.Second)
	if rec := c.adjust("sell"); rec.Code != 200 {
		t.Fatalf("queries used the adjustments' bound: %d", rec.Code)
	}
}

func TestTokenBucket(t *testing.T) {
	now := time.Unix(1000, 0)
	b := newTokenBucket(2, 3, now)
	for i := 0; i < 3; i++ {
		if !b.allow(now) {
			t.Fatalf("burst call %d refused", i)
		}
	}
	if b.allow(now) {
		t.Fatal("a fourth call at once")
	}
	if !b.allow(now.Add(500 * time.Millisecond)) {
		t.Fatal("no token after half a second at 2 per second")
	}
	if b.allow(now.Add(500 * time.Millisecond)) {
		t.Fatal("two tokens after half a second")
	}
	// the clock going back neither refills nor breaks it
	if b.allow(now) {
		t.Fatal("a token from a clock that went back")
	}
	late := now.Add(time.Hour)
	for i := 0; i < 3; i++ {
		if !b.allow(late) {
			t.Fatalf("call %d after an hour", i)
		}
	}
	if b.allow(late) {
		t.Fatal("more than the burst after an hour")
	}
}

func TestConsoleBoundsAreTheDocumentedOnes(t *testing.T) {
	if MaxAdjustmentsPerSec != 5 || MaxLookupsPerSec != 20 || InventoryTimeout != 10*time.Second {
		t.Fatal("the console's bounds changed: update CLAUDE.md and the design doc with them")
	}
	if ActionSell != "sell" || ActionStock != "stock" {
		t.Fatal("the actions are part of the API the UI is written against")
	}
}

// What the table or Kafka does wrong is told to the browser with a status of its own and a
// fixed message for the kind of failure, in words that do not claim the write went through. What
// the other side said, an address included, is not in the response: the log has it.
func TestConsoleFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
		want   string
	}{
		"rate limited":  {lightning.ErrRateLimited, 429, "the Lightning Table is rate limiting queries (429)"},
		"not available": {lightning.ErrNotFound, 409, "the Lightning Table is not available yet (404)"},
		"asynchronous":  {lightning.ErrAsync, 502, "answered asynchronously (202)"},
		"refused":       {&lightning.StatusError{Status: 403, Detail: "user_unauthorized: the 'DeveloperRead' role is missing"}, 502, "refused the query (HTTP 403)"},
		"a bad answer":  {fmt.Errorf("%w: no quantity column in the result schema", lightning.ErrUnexpectedAnswer), 502, "not the documented shape"},
		"unreachable":   {errors.New("something went wrong"), 502, "could not reach the Lightning Table"},
		"too slow":      {context.DeadlineExceeded, 504, "did not answer in"},
	} {
		for _, path := range []string{"query", "sell"} {
			c := newConsole(t)
			c.table.put(c.sku, c.loc, 10)
			c.table.err = tc.err
			var rec *httptest.ResponseRecorder
			if path == "query" {
				rec = c.query()
			} else {
				rec = c.adjust("sell")
			}
			body := rec.Body.String()
			if rec.Code != tc.status || !strings.Contains(body, tc.want) {
				t.Errorf("%s %s: %d %s", name, path, rec.Code, body)
			}
			for _, leak := range []string{"user_unauthorized", "DeveloperRead", "something went wrong", "no quantity column"} {
				if strings.Contains(body, leak) {
					t.Errorf("%s %s: the response holds what the other side said (%q): %s", name, path, leak, body)
				}
			}
			if tc.status == 429 && rec.Header().Get("Retry-After") != "1" {
				t.Errorf("%s %s: no Retry-After", name, path)
			}
			if len(c.w.all()) != 0 {
				t.Errorf("%s %s: wrote after a failed read", name, path)
			}
		}
	}

	for name, tc := range map[string]struct {
		err    error
		status int
		want   string
		not    string
	}{
		"not acknowledged": {errors.New("NOT_ENOUGH_REPLICAS: messages are rejected"), 502, "may or may not have been written", "NOT_ENOUGH_REPLICAS"},
		"no ack in time":   {context.DeadlineExceeded, 504, "may or may not have been written", ""},
		"not built":        {fmt.Errorf("%w: boom", worker.ErrEncode), 500, "nothing was written", "may or may not"},
		"bad quantity":     {fmt.Errorf("%w: 501", worker.ErrQuantity), 500, "nothing was written", "may or may not"},
	} {
		c := newConsole(t)
		c.table.put(c.sku, c.loc, 10)
		c.w.err = tc.err
		rec := c.adjust("sell")
		body := rec.Body.String()
		if rec.Code != tc.status || !strings.Contains(body, tc.want) || (tc.not != "" && strings.Contains(body, tc.not)) {
			t.Errorf("%s: %d %s", name, rec.Code, body)
		}
		if strings.Contains(body, "written_quantity") || strings.Contains(body, "offset") {
			t.Errorf("%s: a failed write reads like a success: %s", name, body)
		}
	}
}

// The errors of a real network are in the log and not in the response: the response must not
// give whoever holds the cookie the address of a broker, an IP of the VPC or Confluent's detail.
func TestConsoleResponsesHoldNoAddressOrUpstreamText(t *testing.T) {
	opErr := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(10, 0, 3, 17), Port: 443}, Err: errors.New("connect: connection refused")}
	for name, tc := range map[string]struct {
		lookupErr, writeErr error
	}{
		"a network error": {
			lookupErr: &url.Error{Op: "Post", URL: "https://sql.us-east-1.aws.confluent.cloud/query/v1", Err: opErr},
			writeErr:  &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(10, 0, 3, 17), Port: 9092}, Err: errors.New("i/o timeout")},
		},
		"a Kafka client error": {
			lookupErr: &lightning.StatusError{Status: 403, Detail: "user_unauthorized: the user 'sa-123456' is not allowed to access the 'lkc-9z8y7' cluster"},
			writeErr:  errors.New("unable to dial: dial tcp 10.0.3.17:9092: i/o timeout (b0-pkc-abc12.us-east-1.aws.confluent.cloud:9092, SASL user sa-123456)"),
		},
	} {
		logs := captureLogs(t)
		c := newConsole(t)
		c.table.put(c.sku, c.loc, 10)
		var bodies []string
		c.table.err = tc.lookupErr
		bodies = append(bodies, c.query().Body.String(), c.adjust("sell").Body.String())
		c.table.err = nil
		c.w.err = tc.writeErr
		bodies = append(bodies, c.adjust("sell").Body.String())
		for _, body := range bodies {
			if !strings.Contains(body, `"error"`) {
				t.Errorf("%s: not an error: %s", name, body)
			}
			for _, leak := range []string{"10.0.3.17", "confluent.cloud", "9092", ":443", "dial", "tcp", "i/o timeout", "connection refused", "sa-123456", "lkc-9z8y7", "user_unauthorized", "SASL"} {
				if strings.Contains(body, leak) {
					t.Errorf("%s: the response holds %q: %s", name, leak, body)
				}
			}
		}
		// what was left out of the response is in the log, for whoever runs the demo
		out := logs.String()
		if !strings.Contains(out, "10.0.3.17") || (name == "a Kafka client error" && !strings.Contains(out, "user_unauthorized")) {
			t.Errorf("%s: the log does not hold the detail:\n%s", name, out)
		}
	}
}

// Every way the look-up or the write can fail leaves a line in the log, sentence case and one
// line, with nothing secret in it.
func TestEveryConsoleFailureIsLogged(t *testing.T) {
	for name, tc := range map[string]struct {
		lookupErr, writeErr error
		want                string
	}{
		"timeout":     {lookupErr: context.DeadlineExceeded, want: "The Lightning Table did not answer a console look-up in time"},
		"rate limit":  {lookupErr: lightning.ErrRateLimited, want: "The Lightning Table rate limited a console look-up"},
		"404":         {lookupErr: lightning.ErrNotFound, want: "The Lightning Table was not available to a console look-up (404)"},
		"202":         {lookupErr: lightning.ErrAsync, want: "The Lightning Table answered a console look-up asynchronously (202)"},
		"refused":     {lookupErr: &lightning.StatusError{Status: 403, Detail: "x"}, want: "The Lightning Table refused a console look-up"},
		"unexpected":  {lookupErr: fmt.Errorf("%w: x", lightning.ErrUnexpectedAnswer), want: "unexpected shape"},
		"unreachable": {lookupErr: errors.New("boom"), want: "Could not reach the Lightning Table for a console look-up"},
		"write late":  {writeErr: context.DeadlineExceeded, want: "A console write was not acknowledged in time"},
		"write fails": {writeErr: errors.New("boom"), want: "Kafka did not acknowledge a console write"},
		"not built":   {writeErr: fmt.Errorf("%w: x", worker.ErrEncode), want: "A console record could not be built"},
	} {
		logs := captureLogs(t)
		c := newConsole(t)
		c.table.put(c.sku, c.loc, 10)
		c.table.err = tc.lookupErr
		c.w.err = tc.writeErr
		c.adjust("sell")
		line := logLine(logs.String(), tc.want)
		if line == "" {
			t.Errorf("%s: no log line %q:\n%s", name, tc.want, logs.String())
			continue
		}
		// the line says which position, so a failure can be traced to it
		for _, attr := range []string{"sku=" + c.sku, "location=" + c.loc, "action=sell", "operation=adjust"} {
			if !strings.Contains(line, attr) {
				t.Errorf("%s: the log line lacks %s: %s", name, attr, line)
			}
		}
		// and a failed write, what it was to write
		if tc.writeErr != nil && !(strings.Contains(line, "quantity=9") && strings.Contains(line, "previous=10")) {
			t.Errorf("%s: the log line of a failed write lacks previous=10 and quantity=9: %s", name, line)
		}
	}

	// a failed Query is traced to its position too
	qlogs := captureLogs(t)
	qc := newConsole(t)
	qc.table.err = lightning.ErrRateLimited
	qc.query()
	if line := logLine(qlogs.String(), "The Lightning Table rate limited a console look-up"); !strings.Contains(line, "operation=query") ||
		!strings.Contains(line, "sku="+qc.sku) || !strings.Contains(line, "location="+qc.loc) {
		t.Errorf("a failed query does not say which position: %q", line)
	}

	// a wait that gave up is logged too
	logs := captureLogs(t)
	c := newConsole(t)
	c.s.console.timeout = 50 * time.Millisecond
	c.s.console.slot <- struct{}{} // another adjustment holds the turn
	c.table.put(c.sku, c.loc, 10)
	if rec := within(t, 5*time.Second, func() *httptest.ResponseRecorder { return c.adjust("sell") }); rec.Code != 429 {
		t.Fatalf("%d", rec.Code)
	}
	if !strings.Contains(logs.String(), "A console adjustment gave up waiting for another to finish") {
		t.Errorf("no log line for a wait that gave up:\n%s", logs.String())
	}
}

// logLine returns the first line of logs that holds msg, or "".
func logLine(logs, msg string) string {
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, msg) {
			return line
		}
	}
	return ""
}

// The browser leaving is not a failure of the table or Kafka: nothing is logged and the error
// is the context's, so the handler stays silent.
func TestABrowserThatLeftIsNotAFailure(t *testing.T) {
	logs := captureLogs(t)
	c := newConsole(t)
	// the error is the context's and a fixed text: what upstream wrapped it in (a URL, a broker)
	// cannot reach a browser by this path
	upstream := fmt.Errorf(`Post "https://sql.us-east-1.aws.confluent.cloud/query/v1": dial tcp 10.0.3.17:443: %w`, context.Canceled)
	if err := c.s.lookupFailure(upstream); !errors.Is(err, context.Canceled) || err.Error() != "request cancelled: context canceled" {
		t.Fatalf("lookupFailure: %v", err)
	}
	if err := c.s.writeFailure(fmt.Errorf("produce to b0-pkc-abc12.us-east-1.aws.confluent.cloud:9092: %w", context.Canceled)); !errors.Is(err, context.Canceled) || err.Error() != "request cancelled: context canceled" {
		t.Fatalf("writeFailure: %v", err)
	}
	if out := logs.String(); out != "" {
		t.Fatalf("a browser that left was logged as a failure:\n%s", out)
	}
	// and through the handler: a query whose request context has ended gets no answer
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.table.put(c.sku, c.loc, 10)
	c.table.ctxErr = true
	hdr := cookieHdr()
	hdr[CSRFHeader] = "1"
	req := httptest.NewRequest("POST", "/api/inventory/query", strings.NewReader(c.body(c.sku, c.loc))).WithContext(ctx)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	if rec.Body.Len() != 0 {
		t.Fatalf("a request whose browser left was answered: %d %s", rec.Code, rec.Body.String())
	}
}

// What is logged of what upstream said is one line and at most 300 runes.
func TestOneLineIsShort(t *testing.T) {
	if got := oneLine("a\n  b\t\tc \r\n d"); got != "a b c d" {
		t.Fatalf("%q", got)
	}
	long := strings.Repeat("é", 400)
	got := oneLine(long)
	if r := []rune(got); len(r) != 301 || string(r[:300]) != strings.Repeat("é", 300) || r[300] != '…' {
		t.Fatalf("%d runes", len(r))
	}
	if got := oneLine(strings.Repeat("x", 300)); got != strings.Repeat("x", 300) {
		t.Fatal("300 runes are kept whole")
	}
}

// A request is bounded by the console's timeout: a table or Kafka that does not answer does not
// hold it open, or the place in line.
func TestConsoleRequestsAreBounded(t *testing.T) {
	c := newConsole(t)
	c.s.console.timeout = 50 * time.Millisecond
	c.table.put(c.sku, c.loc, 10)
	c.table.onLookup = func(ctx context.Context, _ int) { <-ctx.Done() }
	c.table.ctxErr = true
	start := time.Now()
	if rec := within(t, 5*time.Second, func() *httptest.ResponseRecorder { return c.query() }); rec.Code != 504 {
		t.Fatalf("query: %d %s", rec.Code, rec.Body.String())
	}
	if rec := within(t, 5*time.Second, func() *httptest.ResponseRecorder { return c.adjust("sell") }); rec.Code != 504 {
		t.Fatalf("sell: %d %s", rec.Code, rec.Body.String())
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("the requests were not bounded")
	}

	// a write that is not acknowledged in time
	c.table.onLookup, c.table.ctxErr = nil, false
	c.w.onWrite = func(ctx context.Context) { <-ctx.Done() }
	c.w.err = context.DeadlineExceeded
	*c.clock = c.clock.Add(time.Minute)
	if rec := within(t, 5*time.Second, func() *httptest.ResponseRecorder { return c.adjust("sell") }); rec.Code != 504 || !strings.Contains(rec.Body.String(), "may or may not") {
		t.Fatalf("write: %d %s", rec.Code, rec.Body.String())
	}

	// and the place in line is free again
	c.w.onWrite, c.w.err = nil, nil
	*c.clock = c.clock.Add(time.Minute)
	if rec := within(t, 5*time.Second, func() *httptest.ResponseRecorder { return c.adjust("sell") }); rec.Code != 200 {
		t.Fatalf("after the timeouts: %d %s", rec.Code, rec.Body.String())
	}
}

// Waiting behind another adjustment is part of the request's time: it ends with the timeout.
// The adjustment that was running has the same limit, from its own start, so one that is stuck
// (here, a table that ignores its context) is over its deadline when its read returns. It sends
// nothing, answers that nothing was written, and the place in line is free again.
func TestWaitingForAnotherAdjustmentIsBounded(t *testing.T) {
	c := newConsole(t)
	c.s.console.timeout = 200 * time.Millisecond
	c.s.console.adjust = newTokenBucket(1000, 1000, *c.clock)
	c.table.put(c.sku, c.loc, 10)
	release := make(chan struct{})
	started := make(chan struct{})
	c.table.onLookup = func(_ context.Context, n int) {
		if n == 1 {
			close(started)
			<-release // the first adjustment is stuck, whatever its context says
		}
	}
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- c.adjust("sell") }()
	<-started
	rec := within(t, 5*time.Second, func() *httptest.ResponseRecorder { return c.adjust("sell") })
	// busy is ours, not a gateway timeout: the browser may ask again at once
	if rec.Code != 429 || rec.Header().Get("Retry-After") != "1" || !strings.Contains(rec.Body.String(), "another adjustment is still running") ||
		strings.Contains(rec.Body.String(), "did not answer") {
		t.Fatalf("%d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	if c.table.lookupCount() != 1 {
		t.Fatal("the waiting adjustment read the table before its turn")
	}
	close(release)
	if rec := within(t, 5*time.Second, func() *httptest.ResponseRecorder { return <-first }); rec.Code != 429 || !strings.Contains(rec.Body.String(), "nothing was written") {
		t.Fatalf("the stuck adjustment, over its deadline when its read returned: %d %s", rec.Code, rec.Body.String())
	}
	if w := c.w.all(); len(w) != 0 {
		t.Fatalf("written %v: a request past its deadline writes nothing", w)
	}
	c.table.onLookup = nil
	if rec := within(t, 5*time.Second, func() *httptest.ResponseRecorder { return c.adjust("sell") }); rec.Code != 200 {
		t.Fatalf("the place in line is free again: %d %s", rec.Code, rec.Body.String())
	}
}

// A panic in the middle of an adjustment is a 500, and the next one is not stuck behind it.
func TestAPanicDoesNotBlockTheNextAdjustment(t *testing.T) {
	c := newConsole(t)
	c.table.put(c.sku, c.loc, 10)
	c.table.onLookup = func(_ context.Context, n int) {
		if n == 1 {
			panic("boom")
		}
	}
	rec := c.adjust("sell")
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "boom") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if rec := c.adjust("sell"); rec.Code != 200 {
		t.Fatalf("the next adjustment: %d %s", rec.Code, rec.Body.String())
	}
}

// An adjustment that has its turn is finished whether or not the browser waits for it: the read
// and the write belong together. The fakes end a call whose context has ended, as the real ones
// do, so this fails if the adjustment is tied to the browser's context.
func TestAdjustmentOutlivesTheBrowser(t *testing.T) {
	c := newConsole(t)
	c.table.ctxErr = true
	c.table.put(c.sku, c.loc, 10)
	ctx, cancel := context.WithCancel(context.Background())
	c.table.onLookup = func(context.Context, int) { cancel() } // the browser goes away mid-adjustment
	res, err := c.s.AdjustPosition(ctx, AdjustRequest{SKU: c.sku, LocationID: c.loc, Action: ActionSell})
	if err != nil || res.WrittenQuantity != 9 {
		t.Fatalf("%+v %v", res, err)
	}
	if w := c.w.all(); len(w) != 1 || w[0].quantity != 9 {
		t.Fatalf("written %v", w)
	}
	// and the same when the browser leaves while the record is being written
	ctx2, cancel2 := context.WithCancel(context.Background())
	c.table.onLookup = nil
	c.w.onWrite = func(context.Context) { cancel2() }
	*c.clock = c.clock.Add(time.Minute)
	if res, err := c.s.AdjustPosition(ctx2, AdjustRequest{SKU: c.sku, LocationID: c.loc, Action: ActionSell}); err != nil || res.WrittenQuantity != 8 {
		t.Fatalf("%+v %v", res, err)
	}
}

// An adjustment that is still waiting for its turn when the browser leaves writes nothing, and
// does not even read: the browser is not there to see the result.
func TestQueuedAdjustmentLeavesWithItsBrowser(t *testing.T) {
	c := newConsole(t)
	c.s.console.adjust = newTokenBucket(1000, 1000, *c.clock)
	c.table.put(c.sku, c.loc, 10)
	release := make(chan struct{})
	started := make(chan struct{})
	c.table.onLookup = func(_ context.Context, n int) {
		if n == 1 {
			close(started)
			<-release
		}
	}
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- c.adjust("sell") }()
	<-started

	// one through the service, one through the handler, both queued behind the first
	svcCtx, svcCancel := context.WithCancel(context.Background())
	svcDone := make(chan error, 1)
	go func() {
		_, err := c.s.AdjustPosition(svcCtx, AdjustRequest{SKU: c.sku, LocationID: c.loc, Action: ActionSell})
		svcDone <- err
	}()
	reqCtx, reqCancel := context.WithCancel(context.Background())
	hdr := cookieHdr()
	hdr[CSRFHeader] = "1"
	req := httptest.NewRequest("POST", "/api/inventory/adjust",
		strings.NewReader(fmt.Sprintf(`{"sku":%q,"location_id":%q,"action":"sell"}`, c.sku, c.loc))).WithContext(reqCtx)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	handled := make(chan struct{})
	go func() { c.h.ServeHTTP(rec, req); close(handled) }()
	time.Sleep(100 * time.Millisecond) // both are waiting for their turn

	svcCancel()
	reqCancel()
	if err := within(t, 5*time.Second, func() error { return <-svcDone }); !errors.Is(err, context.Canceled) {
		t.Fatalf("the queued adjustment, browser gone: %v", err)
	}
	within(t, 5*time.Second, func() struct{} { <-handled; return struct{}{} })
	if rec.Body.Len() != 0 {
		t.Fatalf("a request whose browser left was answered: %d %s", rec.Code, rec.Body.String())
	}

	close(release)
	if r := within(t, 5*time.Second, func() *httptest.ResponseRecorder { return <-first }); r.Code != 200 {
		t.Fatalf("the running adjustment: %d %s", r.Code, r.Body.String())
	}
	if n := c.table.lookupCount(); n != 1 {
		t.Fatalf("%d look-ups: a queued adjustment whose browser had left still read the table", n)
	}
	if w := c.w.all(); len(w) != 1 || w[0].quantity != 9 {
		t.Fatalf("written %v: only the adjustment that had its turn writes", w)
	}
}

// With the real client against a fake of the query endpoint: what reaches Confluent is the
// primary key look-up of the position, built from a pair the catalogue stocks, and the quantity
// is read from the documented JSON.
func TestConsoleWithTheRealQuerier(t *testing.T) {
	var mu sync.Mutex
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		queries = append(queries, req.Query)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"api_version":"query/v1","kind":"Statement","result":{"result_format":"JSON","schema":{"columns":[` +
			`{"name":"key","type":{"type":"VARBINARY","nullable":false}},{"name":"sku","type":{"type":"VARCHAR","nullable":false}},` +
			`{"name":"location_id","type":{"type":"VARCHAR","nullable":false}},{"name":"quantity","type":{"type":"INTEGER","nullable":false}}]},` +
			`"data":[["abc","SKU-0000000","LOC-1126","25"]]}}`))
	}))
	defer srv.Close()
	c := newConsole(t)
	c.s.o.Positions = &lightning.Querier{Endpoint: srv.URL, Catalog: "env-1", Database: "lkc-1", Auth: lightning.Auth{Key: "k", Secret: "s"}, HTTP: srv.Client()}

	m := decodeMap(t, c.query())
	if m["found"] != true || m["quantity"] != float64(25) {
		t.Fatalf("%v", m)
	}
	rec := c.adjust("stock")
	m = decodeMap(t, rec)
	if rec.Code != 200 || m["previous_quantity"] != float64(25) || m["written_quantity"] != float64(26) {
		t.Fatalf("%d %v", rec.Code, m)
	}
	want := lightning.KeyQuery("inventory_positions", c.sku, c.loc)
	mu.Lock()
	defer mu.Unlock()
	if len(queries) != 2 || queries[0] != want || queries[1] != want {
		t.Fatalf("queries %q, want two of %q", queries, want)
	}

	// a pair the catalogue does not stock never reaches the endpoint
	c2 := c.post("/api/inventory/query", c.body("SKU-1000000", c.loc))
	if c2.Code != 400 || len(queries) != 2 {
		t.Fatalf("%d, %d queries", c2.Code, len(queries))
	}
}

// Nothing the console logs holds a token, a cookie or a key. The credentials of the request (the
// access cookie, the tokens, an Authorization header) and the keys the console's clients hold are
// all put where a careless log line could reach them, and each path that logs is taken: a success,
// a refusal by the table, an unreachable table and a Kafka error. An upstream that echoed a
// credential into its own error text would reach the log: the app cannot know what an upstream
// invents, and the credentials it holds never enter an error (Auth redacts itself).
func TestConsoleLogsHoldNoSecrets(t *testing.T) {
	const key, secret = "CONSOLEKEY1234567", "CONSOLESECRET7654321"
	refuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		_, _ = w.Write([]byte(`{"errors":[{"code":"user_unauthorized","detail":"the role is missing"}]}`))
	}))
	defer refuse.Close()
	gone := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	goneURL := gone.URL
	gone.Close() // nothing listens here any more

	logs := captureLogs(t)
	c := newConsole(t)
	c.table.put(c.sku, c.loc, 10)
	hdr := cookieHdr()
	hdr[CSRFHeader] = "1"
	hdr["Authorization"] = "Bearer " + wtok // a request that carries every credential there is
	req := func(path, body string) *httptest.ResponseRecorder { return do(c.h, "POST", path, hdr, body) }
	adjust := fmt.Sprintf(`{"sku":%q,"location_id":%q,"action":"sell"}`, c.sku, c.loc)

	req("/api/inventory/adjust", adjust) // a success
	for _, endpoint := range []string{refuse.URL, goneURL} {
		c.s.o.Positions = &lightning.Querier{Endpoint: endpoint, Catalog: "env-1", Database: "lkc-1", Auth: lightning.Auth{Key: key, Secret: secret}, HTTP: http.DefaultClient}
		*c.clock = c.clock.Add(time.Minute)
		req("/api/inventory/query", c.body(c.sku, c.loc))
		req("/api/inventory/adjust", adjust)
	}
	c.s.o.Positions = c.table
	c.w.err = errors.New("NOT_ENOUGH_REPLICAS")
	*c.clock = c.clock.Add(time.Minute)
	req("/api/inventory/adjust", adjust)

	out := logs.String()
	for _, want := range []string{"The console wrote a position", "The Lightning Table refused a console look-up", "Could not reach the Lightning Table for a console look-up", "Kafka did not acknowledge a console write"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the path that logs %q was not taken, so the check proves nothing:\n%s", want, out)
		}
	}
	for _, secret := range []string{access, wtok, cookieValue(access), key, secret, "Authorization", "Bearer", CookieName, CSRFHeader} {
		if strings.Contains(out, secret) {
			t.Fatalf("the log holds %q:\n%s", secret, out)
		}
	}
}

// logBuffer is a log destination that other goroutines (a write that finishes late) may write
// to meanwhile.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// captureLogs sends slog's default logger to a buffer until the test ends.
func captureLogs(t *testing.T) *logBuffer {
	t.Helper()
	buf := &logBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

// within runs f and fails the test if it has not returned in d, so a regression that makes a
// request wait for ever fails at once instead of hanging until go test's own timeout.
func within[T any](t *testing.T, d time.Duration, f func() T) T {
	t.Helper()
	ch := make(chan T, 1)
	go func() { ch <- f() }()
	select {
	case v := <-ch:
		return v
	case <-time.After(d):
		t.Fatalf("did not return in %v", d)
		panic("unreachable")
	}
}

// blockingSender is a Kafka client that does not answer until it is released and ignores its
// context, as franz-go does for a produce request it has already written.
type blockingSender struct{ release chan struct{} }

func (b blockingSender) SendSync(context.Context, string, []byte) (int32, int64, error) {
	<-b.release
	return 1, 1, nil
}

// A broker that does not answer cannot hold an adjustment, or the place in line, beyond the
// console's timeout, even though the Kafka client would keep waiting.
func TestAdjustReturnsAtItsTimeoutWhenKafkaIgnoresTheContext(t *testing.T) {
	c := newConsole(t)
	c.s.console.timeout = 100 * time.Millisecond
	c.table.put(c.sku, c.loc, 10)
	release := make(chan struct{})
	defer close(release)
	codec, _ := worker.NewCodec(1)
	c.s.o.Writer = &worker.Writer{Codec: codec, Sender: blockingSender{release}}

	start := time.Now()
	rec := within(t, 5*time.Second, func() *httptest.ResponseRecorder { return c.adjust("sell") })
	if rec.Code != 504 || !strings.Contains(rec.Body.String(), "may or may not") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("the adjustment took %v: it waited for Kafka", d)
	}

	// the place in line is free: the next adjustment is served at once
	c.s.o.Writer = c.w
	start = time.Now()
	if rec := within(t, 5*time.Second, func() *httptest.ResponseRecorder { return c.adjust("sell") }); rec.Code != 200 {
		t.Fatalf("the next adjustment: %d %s", rec.Code, rec.Body.String())
	}
	if time.Since(start) > time.Second {
		t.Fatal("the next adjustment waited behind the one that timed out")
	}
}

// A request whose browser has already left starts nothing. With the turn free both cases of the
// wait are ready, and Go picks one at random, so one call proves nothing: it is run many times.
func TestAPreCancelledBrowserStartsNothing(t *testing.T) {
	c := newConsole(t)
	c.s.console.adjust = newTokenBucket(100000, 100000, *c.clock)
	c.table.put(c.sku, c.loc, 400)
	for i := 0; i < 400; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := c.s.AdjustPosition(ctx, AdjustRequest{SKU: c.sku, LocationID: c.loc, Action: ActionSell}); !errors.Is(err, context.Canceled) {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if n := c.table.lookupCount(); n != 0 {
		t.Fatalf("a browser that had left made %d reads of the table in 400 calls", n)
	}
	if w := c.w.all(); len(w) != 0 {
		t.Fatalf("a browser that had left made %d writes in 400 calls", len(w))
	}
	// and no turn was left taken
	if rec := within(t, 5*time.Second, func() *httptest.ResponseRecorder { return c.adjust("sell") }); rec.Code != 200 {
		t.Fatalf("the next adjustment: %d %s", rec.Code, rec.Body.String())
	}
}

// A turn that comes with almost no time left is the busy answer, and nothing has been read: an
// adjustment started with too little time ends cut off at the deadline, which is the worst answer
// ("may or may not have been written"). With time to spare the same turn is served.
func TestATurnWithTooLittleTimeLeftIsBusy(t *testing.T) {
	for name, tc := range map[string]struct {
		releaseAfter time.Duration
		status       int
	}{
		"turn at 94 % of the time": {940 * time.Millisecond, 429},
		"turn at half the time":    {500 * time.Millisecond, 200},
	} {
		c := newConsole(t)
		c.s.console.timeout = time.Second // at least a tenth of it must be left: 100 ms
		c.table.put(c.sku, c.loc, 10)
		c.s.console.slot <- struct{}{} // another adjustment holds the turn
		start := time.Now()
		got := make(chan *httptest.ResponseRecorder, 1)
		go func() { got <- c.adjust("sell") }()
		time.Sleep(tc.releaseAfter - time.Since(start))
		<-c.s.console.slot
		rec := within(t, 5*time.Second, func() *httptest.ResponseRecorder { return <-got })
		if rec.Code != tc.status {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
			continue
		}
		if tc.status == 429 {
			if !strings.Contains(rec.Body.String(), "too little time left") || rec.Header().Get("Retry-After") != "1" {
				t.Errorf("%s: %v %s", name, rec.Header(), rec.Body.String())
			}
			if n := c.table.lookupCount(); n != 0 || len(c.w.all()) != 0 {
				t.Errorf("%s: %d reads and %d writes after a busy answer", name, n, len(c.w.all()))
			}
		} else if w := c.w.all(); len(w) != 1 || w[0].quantity != 9 {
			t.Errorf("%s: written %v", name, w)
		}
	}
}

// The whole request has one deadline, from its own start: the wait for the turn and the work
// share it. The adjustment ahead of this one gives up its turn at 60 % of the time, and this one's
// look-up then blocks until its context ends, which must be at 100 % of the time, not at 160 %
// (a fresh timeout started when the turn came).
func TestTheWaitAndTheWorkShareOneDeadline(t *testing.T) {
	const timeout = 500 * time.Millisecond
	c := newConsole(t)
	c.s.console.timeout = timeout
	c.s.console.adjust = newTokenBucket(1000, 1000, *c.clock)
	c.table.put(c.sku, c.loc, 10)
	c.table.ctxErr = true
	started := make(chan struct{})
	c.table.onLookup = func(ctx context.Context, n int) {
		switch n {
		case 1: // the adjustment ahead holds its turn for 60 % of the time, whatever its context says
			close(started)
			time.Sleep(timeout * 6 / 10)
		case 2: // this one waits for its context to end
			<-ctx.Done()
		}
	}
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- c.adjust("sell") }()
	<-started
	start := time.Now()
	rec := within(t, 5*time.Second, func() *httptest.ResponseRecorder { return c.adjust("sell") })
	took := time.Since(start)
	if rec.Code != 504 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if took < timeout*9/10 || took > timeout*13/10 {
		t.Fatalf("the request took %v, want about the %v timeout from its own start (a timeout restarted at the turn would be about %v)", took, timeout, timeout*16/10)
	}
	if rec := within(t, 5*time.Second, func() *httptest.ResponseRecorder { return <-first }); rec.Code != 200 {
		t.Fatalf("the adjustment ahead: %d %s", rec.Code, rec.Body.String())
	}
}

// notSentAnswer checks the answer for a write that was never sent: the busy 429, saying nothing
// was written, and never the "may or may not have been written" of a write that timed out in
// flight; and a log line that does not claim a missed ack.
func notSentAnswer(t *testing.T, name string, rec *httptest.ResponseRecorder, logs string) {
	t.Helper()
	body := rec.Body.String()
	if rec.Code != 429 || rec.Header().Get("Retry-After") != "1" || !strings.Contains(body, "nothing was written") {
		t.Errorf("%s: %d %v %s", name, rec.Code, rec.Header(), body)
	}
	for _, claim := range []string{"may or may not", "Kafka did not acknowledge", "did not answer"} {
		if strings.Contains(body, claim) {
			t.Errorf("%s: the response claims %q though nothing was sent: %s", name, claim, body)
		}
	}
	if !strings.Contains(logs, "A console write was not sent") {
		t.Errorf("%s: no log line for a write that was not sent:\n%s", name, logs)
	}
	for _, claim := range []string{"A console write was not acknowledged in time", "Kafka did not acknowledge a console write"} {
		if strings.Contains(logs, claim) {
			t.Errorf("%s: the log says %q though Kafka was never contacted:\n%s", name, claim, logs)
		}
	}
	if line := logLine(logs, "A console write was not sent"); !strings.Contains(line, "operation=adjust") || !strings.Contains(line, "action=sell") {
		t.Errorf("%s: the line does not name the position: %s", name, line)
	}
}

// A read that returns at the deadline leaves no time to write. Nothing is sent, the response says
// nothing was written (it does not say "may or may not"), and the log does not claim a missed ack:
// Kafka was never contacted.
func TestAReadThatEndsAtTheDeadlineWritesNothingAndSaysSo(t *testing.T) {
	logs := captureLogs(t)
	c := newConsole(t)
	c.s.console.timeout = 300 * time.Millisecond
	c.table.put(c.sku, c.loc, 10)
	c.table.onLookup = func(ctx context.Context, _ int) { <-ctx.Done() } // the read answers at the deadline
	rec := within(t, 5*time.Second, func() *httptest.ResponseRecorder { return c.adjust("sell") })
	notSentAnswer(t, "read at the deadline", rec, logs.String())
	if w := c.w.all(); len(w) != 0 {
		t.Fatalf("a write was sent: %v", w)
	}
}

// The writer's own answer for a context that had ended is read the same way: ErrNotSent wraps
// DeadlineExceeded, and the console must not answer it as a write that timed out in flight.
func TestAWriteThatWasNotSentIsNotMaybeWritten(t *testing.T) {
	logs := captureLogs(t)
	c := newConsole(t)
	c.table.put(c.sku, c.loc, 10)
	c.w.err = fmt.Errorf("%w: %w", worker.ErrNotSent, context.DeadlineExceeded)
	notSentAnswer(t, "not sent", c.adjust("sell"), logs.String())
	// and a write that timed out in flight is still the maybe, with its 504
	c = newConsole(t)
	c.table.put(c.sku, c.loc, 10)
	c.w.err = context.DeadlineExceeded
	if rec := c.adjust("sell"); rec.Code != 504 || !strings.Contains(rec.Body.String(), "may or may not") {
		t.Fatalf("a write that timed out in flight: %d %s", rec.Code, rec.Body.String())
	}
}
