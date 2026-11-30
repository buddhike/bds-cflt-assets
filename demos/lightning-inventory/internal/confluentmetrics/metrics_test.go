package confluentmetrics

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Aggregations []struct{ Metric string } `json:"aggregations"`
			Filter       struct{ Value string }    `json:"filter"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if u, p, _ := r.BasicAuth(); u != "k" || p != "s" || req.Filter.Value != "lkc-1" {
			w.WriteHeader(401)
			return
		}
		switch {
		case strings.HasSuffix(req.Aggregations[0].Metric, "ccu_minutes"):
			_, _ = w.Write([]byte(`{"data":[{"timestamp":"2026-11-04T00:00:00Z","value":2,"metric.topic":"inventory_positions"},{"timestamp":"2026-11-04T00:01:00Z","value":3,"metric.topic":"inventory_positions"},{"timestamp":"2026-11-04T00:01:00Z","value":50,"metric.topic":"other"}]}`))
		case strings.HasSuffix(req.Aggregations[0].Metric, "dp_scanned_bytes"):
			_, _ = w.Write([]byte(`{"data":[{"timestamp":"2026-11-04T00:01:00Z","value":1000,"metric.topic":"inventory_positions"}]}`))
		default:
			_, _ = w.Write([]byte(`{"data":[{"timestamp":"2026-11-04T00:00:00Z","value":10,"metric.topic":"inventory_positions"},{"timestamp":"2026-11-04T00:01:00Z","value":12,"metric.topic":"inventory_positions"}]}`))
		}
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL, Key: "k", Secret: "s", ClusterID: "lkc-1", Topic: "inventory_positions", HTTP: srv.Client()}
	u, err := c.Usage(context.Background(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if u.CCUMinutes != 5 || u.ScannedBytes != 1000 || u.StorageBytes != 12 || u.AsOf == 0 {
		t.Fatalf("%+v", u)
	}
	// Minute by minute, oldest first, the other topic's points left out.
	t0 := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC).Unix()
	if want := []Point{{t0, 2}, {t0 + 60, 3}}; !slices.Equal(u.CCUSeries, want) {
		t.Fatalf("ccu series %v, want %v", u.CCUSeries, want)
	}
	if want := []Point{{t0 + 60, 1000}}; !slices.Equal(u.ScannedSeries, want) {
		t.Fatalf("scanned series %v, want %v", u.ScannedSeries, want)
	}
	if want := []Point{{t0, 10}, {t0 + 60, 12}}; !slices.Equal(u.StorageSeries, want) {
		t.Fatalf("storage series %v, want %v", u.StorageSeries, want)
	}
	c.Key = "bad"
	if _, err := c.Usage(context.Background(), time.Now()); err == nil {
		t.Fatal("401 accepted")
	}
}

// The series are what the charts plot: sorted, one point per minute, the counters added up
// within a minute and the gauge's last point winning, and never null in the JSON.
func TestUsageSeries(t *testing.T) {
	bodies := map[string]string{
		// Out of order; two points in minute 0 (one unaligned) with no topic are added up.
		"ccu_minutes":      `{"data":[{"timestamp":"2026-11-04T00:01:00Z","value":3},{"timestamp":"2026-11-04T00:00:00Z","value":2},{"timestamp":"2026-11-04T00:00:30Z","value":4}]}`,
		"dp_scanned_bytes": `{"data":[]}`,
		// Two points in minute 0: the later one wins.
		"storage_bytes": `{"data":[{"timestamp":"2026-11-04T00:00:00Z","value":10},{"timestamp":"2026-11-04T00:00:20Z","value":11},{"timestamp":"2026-11-04T00:01:00Z","value":12}]}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Aggregations []struct{ Metric string } `json:"aggregations"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for suffix, body := range bodies {
			if strings.HasSuffix(req.Aggregations[0].Metric, suffix) {
				_, _ = w.Write([]byte(body))
				return
			}
		}
		w.WriteHeader(500)
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL, Key: "k", Secret: "s", ClusterID: "lkc-1", Topic: "inventory_positions", HTTP: srv.Client()}
	u, err := c.Usage(context.Background(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC).Unix()
	if want := []Point{{t0, 6}, {t0 + 60, 3}}; !slices.Equal(u.CCUSeries, want) {
		t.Fatalf("ccu series %v, want %v", u.CCUSeries, want)
	}
	if want := []Point{{t0, 11}, {t0 + 60, 12}}; !slices.Equal(u.StorageSeries, want) {
		t.Fatalf("storage series %v, want %v", u.StorageSeries, want)
	}
	if u.CCUMinutes != 9 || u.StorageBytes != 12 || u.ScannedBytes != 0 {
		t.Fatalf("%+v", u)
	}
	// The UI reads these keys, and an empty series is [], not null.
	raw, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"ccu_series":[{"t":`, `"scanned_series":[]`, `"storage_series":[{"t":`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("%s lacks %s", raw, want)
		}
	}
}
