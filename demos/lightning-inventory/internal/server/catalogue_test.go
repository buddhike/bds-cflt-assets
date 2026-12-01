package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"lightninginv/internal/catalog"
	"lightninginv/internal/lightning"
	"lightninginv/internal/protocol"
)

func ptr(n int) *int { return &n }

// newSizedSvc is a Service that knows its catalogue's density, as the real one does.
func newSizedSvc(t *testing.T) *Service {
	t.Helper()
	cat, err := catalog.New(10)
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Unix(1_000_000, 0)
	s := New(Options{DemoName: "d", Region: "us-east-1", Topic: "inventory_positions", Namespace: "ns",
		AccessToken: access, WorkerToken: wtok, Tables: &fakeTables{phase: lightning.PhaseActive}, Catalog: cat,
		Now: func() time.Time { return clock }})
	s.setTable(lightning.PhaseActive, "", "")
	return s
}

func TestTheCatalogueIsTheFullOneUntilChosen(t *testing.T) {
	s := newSizedSvc(t)
	c := s.State().Catalogue
	if c.SKUs != catalog.MaxSKUs || c.Locations != catalog.MaxLocations || c.SizeLocked {
		t.Fatalf("%+v", c)
	}
	// about 10 million positions, as the demo always had
	if c.Positions < 9_500_000 || c.Positions > 10_500_000 {
		t.Fatalf("%d positions at the full size", c.Positions)
	}
	if c.SKUsBounds != (Bounds{Min: 1, Max: catalog.MaxSKUs, Default: catalog.MaxSKUs}) || c.LocationsBounds != (Bounds{Min: 1, Max: catalog.MaxLocations, Default: catalog.MaxLocations}) {
		t.Fatalf("%+v %+v", c.SKUsBounds, c.LocationsBounds)
	}
	for _, role := range []string{"producer", "query"} {
		p, _ := s.Heartbeat(hb("w-"+role, role))
		if p.SKUs != catalog.MaxSKUs || p.Locations != catalog.MaxLocations {
			t.Errorf("the %s plan: %d SKUs, %d locations", role, p.SKUs, p.Locations)
		}
	}
}

func TestChoosingASizeSetsTheStateAndEveryPlan(t *testing.T) {
	s := newSizedSvc(t)
	if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(100), Locations: ptr(5)}); err != nil {
		t.Fatal(err)
	}
	c := s.State().Catalogue
	full, _ := catalog.New(10)
	small, _ := full.WithSize(catalog.Size{SKUs: 100, Locations: 5})
	if c.SKUs != 100 || c.Locations != 5 || c.Positions != small.Pairs() || c.SizeLocked {
		t.Fatalf("%+v", c)
	}
	if c.Positions < 100 || c.Positions > 500 {
		t.Fatalf("%d positions for 100 SKUs at 5 locations", c.Positions)
	}
	for _, role := range []string{"producer", "query"} {
		p, _ := s.Heartbeat(hb("w-"+role, role))
		if p.SKUs != 100 || p.Locations != 5 {
			t.Errorf("the %s plan: %d SKUs, %d locations", role, p.SKUs, p.Locations)
		}
	}
	// It can be chosen again while nothing is locked, down to one SKU at one location.
	if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(1), Locations: ptr(1)}); err != nil {
		t.Fatal(err)
	}
	if c := s.State().Catalogue; c.SKUs != 1 || c.Locations != 1 || c.Positions != 1 {
		t.Fatalf("%+v", c)
	}
}

func TestASizeOutsideTheBoundsIsRefusedAndChangesNothing(t *testing.T) {
	s := newSizedSvc(t)
	for name, c := range map[string]SizeChange{
		"nothing":            {},
		"no locations":       {SKUs: ptr(10)},
		"no skus":            {Locations: ptr(10)},
		"zero skus":          {SKUs: ptr(0), Locations: ptr(5)},
		"zero locations":     {SKUs: ptr(5), Locations: ptr(0)},
		"negative skus":      {SKUs: ptr(-1), Locations: ptr(5)},
		"negative locations": {SKUs: ptr(5), Locations: ptr(-1)},
		"too many skus":      {SKUs: ptr(catalog.MaxSKUs + 1), Locations: ptr(5)},
		"too many locations": {SKUs: ptr(5), Locations: ptr(catalog.MaxLocations + 1)},
	} {
		if err := s.ChangeCatalogueSize(c); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
	if c := s.State().Catalogue; c.SKUs != catalog.MaxSKUs || c.Locations != catalog.MaxLocations {
		t.Fatalf("a refused size changed the catalogue: %+v", c)
	}
	// The largest size is allowed.
	if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(catalog.MaxSKUs), Locations: ptr(catalog.MaxLocations)}); err != nil {
		t.Fatal(err)
	}
}

// Once the load of the catalogue has started the size is fixed, even if the load never finishes.
func TestTheSizeIsFixedOnceTheLoadHasStarted(t *testing.T) {
	s := newSizedSvc(t)
	s.Heartbeat(hb("p1", "producer"))
	if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(100), Locations: ptr(5)}); err != nil {
		t.Fatal(err)
	}
	if err := s.StartSeed(); err != nil {
		t.Fatal(err)
	}
	if c := s.State().Catalogue; !c.SizeLocked || c.SKUs != 100 {
		t.Fatalf("%+v", c)
	}
	if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(200), Locations: ptr(5)}); !errors.Is(err, ErrConflict) {
		t.Fatalf("%v, want ErrConflict", err)
	}
	if c := s.State().Catalogue; c.SKUs != 100 {
		t.Fatalf("a refused size changed the catalogue: %+v", c)
	}
	// Choosing the size that is already there is not a change.
	if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(100), Locations: ptr(5)}); err != nil {
		t.Fatalf("the same size was refused: %v", err)
	}
	// The workers keep getting it.
	if p, _ := s.Heartbeat(hb("p1", "producer")); p.SKUs != 100 || p.Locations != 5 || p.SeedEpoch == 0 {
		t.Fatalf("%+v", p)
	}
}

// A load that was refused (no producer, table not active) leaves the size free.
func TestARefusedLoadDoesNotFixTheSize(t *testing.T) {
	s := newSizedSvc(t)
	if err := s.StartSeed(); !errors.Is(err, ErrConflict) { // no producer is running
		t.Fatalf("%v", err)
	}
	if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(100), Locations: ptr(5)}); err != nil {
		t.Fatalf("the size was fixed by a load that never started: %v", err)
	}
}

// Starting the live events writes positions of the catalogue as it is, so it fixes the size too.
// Stopping them does not free it, a rate does not fix it, and the queries (which only read) do not.
func TestTheSizeIsFixedOnceTheEventsHaveRun(t *testing.T) {
	yes, no := true, false
	s := newSizedSvc(t)
	if err := s.ChangeEvents(LoadChange{Rate: ptr(50)}); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeQueries(LoadChange{Running: &yes, Rate: ptr(5)}); err != nil {
		t.Fatal(err)
	}
	if c := s.State().Catalogue; c.SizeLocked {
		t.Fatal("a rate or the queries fixed the size")
	}
	if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(100), Locations: ptr(5)}); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeEvents(LoadChange{Running: &yes}); err != nil {
		t.Fatal(err)
	}
	if c := s.State().Catalogue; !c.SizeLocked {
		t.Fatal("starting the events did not fix the size")
	}
	if err := s.ChangeEvents(LoadChange{Running: &no}); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeCatalogueSize(SizeChange{SKUs: ptr(7), Locations: ptr(5)}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stopping the events freed the size: %v", err)
	}
}

// The size is the catalogue's, not the console's: a position the chosen size does not stock is
// refused, though the full catalogue has it, and Select stays inside the size.
func TestTheConsoleFollowsTheChosenSize(t *testing.T) {
	c := newConsole(t)
	full, _ := catalog.New(10)
	// A SKU and location of the full catalogue that a 10 by 3 one does not have.
	sku, loc := catalog.SKU(500), catalog.Location(full.LocationAt(500, 0))
	if !full.Stocks(sku, loc) {
		t.Fatal("setup")
	}
	if rec := c.post("/api/inventory/query", c.body(sku, loc)); rec.Code != http.StatusOK {
		t.Fatalf("%d before the size is chosen: %s", rec.Code, rec.Body)
	}
	if rec := c.post("/api/catalogue/size", `{"skus":10,"locations":3}`); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := c.post("/api/inventory/query", c.body(sku, loc)); rec.Code != http.StatusBadRequest {
		t.Fatalf("%d for a position outside the chosen size: %s", rec.Code, rec.Body)
	}
	small, _ := full.WithSize(catalog.Size{SKUs: 10, Locations: 3})
	for i := 0; i < 15; i++ { // Select shares a bound of 20 per second
		rec := c.post("/api/inventory/select", `{}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		var p Position
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		if !small.Stocks(p.SKU, p.LocationID) {
			t.Fatalf("Select gave %s at %s, outside 10 SKUs and 3 locations", p.SKU, p.LocationID)
		}
	}
}

func TestTheSizeEndpoint(t *testing.T) {
	c := newConsole(t)
	rec := c.post("/api/catalogue/size", `{"skus":100,"locations":5}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var st State
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Catalogue.SKUs != 100 || st.Catalogue.Locations != 5 || st.Catalogue.Positions == 0 {
		t.Fatalf("the answer is the new state: %+v", st.Catalogue)
	}
	for name, body := range map[string]string{
		"out of bounds":    `{"skus":0,"locations":5}`,
		"missing field":    `{"skus":100}`,
		"an unknown field": `{"skus":100,"locations":5,"topic":"x"}`,
		"a string":         `{"skus":"100","locations":5}`,
		"a fraction":       `{"skus":100.5,"locations":5}`,
		"trailing data":    `{"skus":100,"locations":5}{}`,
		"not json":         `skus=100`,
		"empty":            ``,
	} {
		if rec := c.post("/api/catalogue/size", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if got := c.s.State().Catalogue; got.SKUs != 100 || got.Locations != 5 {
		t.Fatalf("a refused request changed the size: %+v", got)
	}
	// Asked faster than a person chooses, it answers 429 and says when to try again.
	var limited *httptest.ResponseRecorder
	for i := 0; i < 10 && (limited == nil || limited.Code != http.StatusTooManyRequests); i++ {
		limited = c.post("/api/catalogue/size", fmt.Sprintf(`{"skus":%d,"locations":5}`, 200+i))
	}
	if limited.Code != http.StatusTooManyRequests || limited.Header().Get("Retry-After") != "1" {
		t.Errorf("a size changed over and over: %d, Retry-After %q", limited.Code, limited.Header().Get("Retry-After"))
	}
	// Like every state change it needs the access cookie and the header.
	if rec := do(c.h, "POST", "/api/catalogue/size", nil, `{"skus":100,"locations":5}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("without the cookie: %d", rec.Code)
	}
	if rec := do(c.h, "POST", "/api/catalogue/size", cookieHdr(), `{"skus":100,"locations":5}`); rec.Code != http.StatusForbidden {
		t.Errorf("without the header: %d", rec.Code)
	}
	// And a fixed size answers 409.
	c.s.Heartbeat(protocol.Heartbeat{ID: "p1", Role: "producer"})
	if err := c.s.StartSeed(); err != nil {
		t.Fatal(err)
	}
	if rec := c.post("/api/catalogue/size", `{"skus":200,"locations":5}`); rec.Code != http.StatusConflict {
		t.Errorf("a fixed size: %d %s", rec.Code, rec.Body)
	}
}
