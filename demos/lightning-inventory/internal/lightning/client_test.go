package lightning

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestQueries(t *testing.T) {
	if got := SKUQuery("inventory_positions", "SKU-0000001"); got != "SELECT sku, location_id, quantity FROM `inventory_positions` WHERE sku = 'SKU-0000001'" {
		t.Fatal(got)
	}
	got := LocationsQuery("t", "SKU-1", []string{"LOC-1", "LOC-2"})
	if got != "SELECT sku, location_id, quantity FROM `t` WHERE sku = 'SKU-1' AND location_id IN ('LOC-1', 'LOC-2')" {
		t.Fatal(got)
	}
	locs := make([]string, 39)
	for i := range locs {
		locs[i] = fmt.Sprintf("L%d", i)
	}
	got = LocationsQuery("t", "S", locs)
	if n := strings.Count(got, "location_id IN ("); n != 3 || !strings.Contains(got, "AND (location_id IN ('L0', ") || !strings.HasSuffix(got, "'L38'))") {
		t.Fatal(got)
	}
	if !strings.Contains(got, "'L18') OR location_id IN ('L19'") || !strings.Contains(got, "'L37') OR location_id IN ('L38'") {
		t.Fatal("lists of 19", got)
	}
	if strings.Contains(LocationsQuery("t", "S", locs[:19]), "OR") {
		t.Fatal("nineteen locations are one list")
	}
	if got := LocationsQuery("t", "S", locs[:20]); strings.Count(got, "location_id IN (") != 2 {
		t.Fatal("twenty locations are two lists", got)
	}
	if !ValidTopic("inventory_positions") || ValidTopic("a-b") || ValidTopic("`x") {
		t.Fatal("topic validation")
	}
}

func TestQuery(t *testing.T) {
	var status = http.StatusOK
	var gotBody map[string]any
	var user, pass string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ = r.BasicAuth()
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(status)
		if status == 400 {
			_, _ = w.Write([]byte(`{"errors":[{"code":"bad_request","detail":"statement too long"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"result":{"data":[["a"],["b"]]}}`))
	}))
	defer srv.Close()
	q := &Querier{Endpoint: srv.URL, Catalog: "env-1", Database: "lkc-1", Auth: Auth{"k", "s"}, HTTP: srv.Client()}
	rows, err := q.Query(context.Background(), "SELECT 1")
	if err != nil || rows != 2 {
		t.Fatal(rows, err)
	}
	if user != "k" || pass != "s" || gotBody["catalog_name"] != "env-1" || gotBody["database_name"] != "lkc-1" || gotBody["query"] != "SELECT 1" {
		t.Fatalf("request: %v %v %v", user, pass, gotBody)
	}
	for st, want := range map[int]error{202: ErrAsync, 429: ErrRateLimited, 404: ErrNotFound} {
		status = st
		if _, err := q.Query(context.Background(), "x"); err != want {
			t.Errorf("%d: %v", st, err)
		}
	}
	status = 500
	if _, err := q.Query(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "500") {
		t.Errorf("500: %v", err)
	}
	status = 400
	if _, err := q.Query(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "bad_request: statement too long") {
		t.Errorf("a 400 names what Confluent said: %v", err)
	}
}

func TestTableStatus(t *testing.T) {
	var calls []string
	var ua, user string
	status := http.StatusOK
	body := list("inventory_positions", "ACTIVE", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		ua = r.Header.Get("User-Agent")
		user, _, _ = r.BasicAuth()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	tb := NewTables("env-1", "lkc-1", "inventory_positions", Auth{"k", "s"}, srv.Client())
	tb.BaseURL = srv.URL
	ctx := context.Background()
	if p, _, err := tb.Status(ctx); err != nil || p != PhaseActive {
		t.Fatal(p, err)
	}
	if want := "GET /rtce/v1/rtce-topics?environment=env-1&spec.kafka_cluster=lkc-1"; calls[0] != want {
		t.Fatalf("got %q", calls[0])
	}
	if ua == "" || user != "k" {
		t.Fatalf("user agent %q, user %q", ua, user)
	}
	body = list("inventory_positions", "FAILED", "nope")
	if p, msg, err := tb.Status(ctx); err != nil || p != PhaseFailed || msg != "nope" {
		t.Fatal(p, msg, err)
	}
	status, body = 404, ""
	if _, _, err := tb.Status(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	status = 200
	for name, b := range map[string]string{
		"another table only": list("other_topic", "ACTIVE", ""),
		"an empty list":      `{"data":[]}`,
	} {
		body = b
		if _, _, err := tb.Status(ctx); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	body = `{"data":[` + item("other_topic", "ACTIVE", "") + `,` + item("inventory_positions", "PROVISIONING", "") + `]}`
	if p, _, err := tb.Status(ctx); err != nil || p != PhaseProvisioning {
		t.Fatal("the table among others:", p, err)
	}
	body = "not json"
	if _, _, err := tb.Status(ctx); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("a body that is not the list is an error: %v", err)
	}
	status = 429
	if _, _, err := tb.Status(ctx); !errors.Is(err, ErrRateLimited) {
		t.Fatal(err)
	}
	status = 403
	_, _, err := tb.Status(ctx)
	var se *StatusError
	if !errors.As(err, &se) || !se.Client() {
		t.Fatalf("403: %v", err)
	}
	if se.Detail != "" {
		t.Fatalf("a 403 with no error body has no detail: %q", se.Detail)
	}
	status, body = 403, `{"errors":[{"code":"user_unauthorized","title":"User Access Unauthorized","detail":"The user 'sa-1' is not allowed to access the 'x' resource without the 'Y' role."}]}`
	_, _, err = tb.Status(ctx)
	if !errors.As(err, &se) || !strings.Contains(err.Error(), "user_unauthorized: The user 'sa-1' is not allowed") {
		t.Fatalf("a 403 names what Confluent said: %v", err)
	}
	status, body = 403, "<html>not json</html>"
	if _, _, err = tb.Status(ctx); err == nil || err.Error() != "unexpected HTTP status 403" {
		t.Fatalf("an answer that is not Confluent's error body adds nothing: %v", err)
	}
	status = 503
	if _, _, err = tb.Status(ctx); !errors.As(err, &se) || se.Client() {
		t.Fatalf("503: %v", err)
	}
	// the client never writes: only GET reaches the API
	for _, c := range calls {
		if !strings.HasPrefix(c, "GET ") {
			t.Fatalf("a call that is not a read: %s", c)
		}
	}
}

func TestErrorDetail(t *testing.T) {
	long := strings.Repeat("é", 400)
	for name, c := range map[string]struct{ body, want string }{
		"empty":         {``, ""},
		"not json":      {`<html>`, ""},
		"no errors":     {`{"errors":[]}`, ""},
		"null error":    {`{"errors":[null]}`, ""},
		"wrong type":    {`{"errors":"x"}`, ""},
		"code, detail":  {`{"errors":[{"code":"c","title":"T","detail":"D"}]}`, "c: D"},
		"title instead": {`{"errors":[{"code":"c","title":"T"}]}`, "c: T"},
		"no code":       {`{"errors":[{"detail":"D"}]}`, "D"},
		"code only":     {`{"errors":[{"code":"c"}]}`, "c"},
		"one line":      {`{"errors":[{"code":"c","detail":"a\n\tb   c"}]}`, "c: a b c"},
		"rune safe":     {`{"errors":[{"detail":"` + long + `"}]}`, strings.Repeat("é", maxDetail) + "…"},
	} {
		if got := errorDetail([]byte(c.body)); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

func item(topic, phase, msg string) string {
	return `{"spec":{"topic_name":"` + topic + `"},"status":{"phase":"` + phase + `","error_message":"` + msg + `"}}`
}

func list(topic, phase, msg string) string { return `{"data":[` + item(topic, phase, msg) + `]}` }

func TestTableStatusFollowsPages(t *testing.T) {
	var calls []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.RequestURI())
		if r.URL.Query().Get("page_token") == "" {
			_, _ = w.Write([]byte(`{"data":[` + item("other_topic", "ACTIVE", "") + `],"metadata":{"next":"` + srv.URL + `/rtce/v1/rtce-topics?environment=env-1&spec.kafka_cluster=lkc-1&page_token=p2"}}`))
			return
		}
		_, _ = w.Write([]byte(list("inventory_positions", "ACTIVE", "")))
	}))
	defer srv.Close()
	tb := NewTables("env-1", "lkc-1", "inventory_positions", Auth{"k", "s"}, srv.Client())
	tb.BaseURL = srv.URL
	if p, _, err := tb.Status(context.Background()); err != nil || p != PhaseActive || len(calls) != 2 {
		t.Fatal(p, err, calls)
	}
}

// The key is sent with every request, so a next page on another host is not followed.
func TestTableStatusRefusesAnotherHost(t *testing.T) {
	var other int
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { other++ }))
	defer evil.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[],"metadata":{"next":"` + evil.URL + `/x"}}`))
	}))
	defer srv.Close()
	tb := NewTables("env-1", "lkc-1", "inventory_positions", Auth{"k", "s"}, srv.Client())
	tb.BaseURL = srv.URL
	if _, _, err := tb.Status(context.Background()); err == nil || errors.Is(err, ErrNotFound) || other != 0 {
		t.Fatalf("err %v, calls to the other host %d", err, other)
	}
}

// A list that never ends is not followed for ever.
func TestTableStatusStopsAfterMaxPages(t *testing.T) {
	var n int
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		_, _ = w.Write([]byte(`{"data":[],"metadata":{"next":"` + srv.URL + `/again"}}`))
	}))
	defer srv.Close()
	tb := NewTables("env-1", "lkc-1", "inventory_positions", Auth{"k", "s"}, srv.Client())
	tb.BaseURL = srv.URL
	if _, _, err := tb.Status(context.Background()); err == nil || n != maxPages {
		t.Fatalf("err %v after %d pages", err, n)
	}
}

func TestKeyQuery(t *testing.T) {
	want := "SELECT * FROM `t` WHERE key = x'534b552d317c4c4f432d32'"
	if got := KeyQuery("t", "SKU-1", "LOC-2"); got != want {
		t.Fatalf("got %q", got)
	}
}

// answer is a 200 body of the documented shape: a schema with the named columns, and rows.
func answer(columns []string, rows ...string) string {
	var cols []string
	for _, c := range columns {
		cols = append(cols, `{"name":"`+c+`","type":{"type":"VARCHAR","nullable":false,"length":2147483647}}`)
	}
	return `{"api_version":"query/v1","kind":"Statement","result":{"result_format":"JSON","schema":{"columns":[` +
		strings.Join(cols, ",") + `]},"data":[` + strings.Join(rows, ",") + `]}}`
}

func TestLookup(t *testing.T) {
	var gotBody map[string]any
	var user, pass string
	status, body := http.StatusOK, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ = r.BasicAuth()
		gotBody = nil
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	q := &Querier{Endpoint: srv.URL, Catalog: "env-1", Database: "lkc-1", Auth: Auth{"k", "s"}, HTTP: srv.Client()}
	ctx := context.Background()

	// the request is the primary key look-up, and it is bounded
	body = answer([]string{"key", "sku", "location_id", "quantity"}, `["534b","SKU-0000001","LOC-0002","42"]`)
	n, found, err := q.Lookup(ctx, "t", "SKU-0000001", "LOC-0002")
	if err != nil || !found || n != 42 {
		t.Fatal(n, found, err)
	}
	if want := KeyQuery("t", "SKU-0000001", "LOC-0002"); gotBody["query"] != want {
		t.Fatalf("query %v, want %q", gotBody["query"], want)
	}
	if user != "k" || pass != "s" || gotBody["catalog_name"] != "env-1" || gotBody["database_name"] != "lkc-1" {
		t.Fatalf("request: %v %v %v", user, pass, gotBody)
	}
	opts, _ := gotBody["options"].(map[string]any)
	if opts["result_format"] != "JSON" || opts["max_result_rows"] != float64(lookupRows) {
		t.Fatalf("options %v", opts)
	}

	for name, c := range map[string]struct {
		body  string
		want  int
		found bool
	}{
		// the column is found by its name, wherever SELECT * puts it
		"quantity first":   {answer([]string{"quantity", "sku"}, `["7","SKU-1"]`), 7, true},
		"quantity last":    {answer([]string{"key", "sku", "location_id", "quantity"}, `["a","b","c","0"]`), 0, true},
		"upper case name":  {answer([]string{"SKU", "QUANTITY"}, `["x","499"]`), 499, true},
		"a bare number":    {answer([]string{"quantity"}, `[12]`), 12, true},
		"no row":           {answer([]string{"key", "sku", "location_id", "quantity"}), 0, false},
		"no row, no shape": {`{"result":{"data":[]}}`, 0, false},
		// not documented whether `data` is sent for zero rows: a 200 without it reads as no row,
		// the same as an empty one (the design doc lists this as unknown)
		"no data at all": {`{"result":{"schema":{"columns":[{"name":"quantity"}]}}}`, 0, false},
		"no result":      {`{}`, 0, false},
	} {
		body = c.body
		n, found, err := q.Lookup(ctx, "t", "SKU-0000001", "LOC-0002")
		if err != nil || n != c.want || found != c.found {
			t.Errorf("%s: %d %v %v", name, n, found, err)
		}
	}

	// A row that is not of the documented shape is an error, and one of a kind callers can tell
	// from a network failure, and it never yields a quantity. (A 200 with no row at all, or with
	// no `data`, is not here: it reads as no such row, above.)
	for name, b := range map[string]string{
		"not json":            `<html>`,
		"rows are not arrays": `{"result":{"data":[{"quantity":1}]}}`,
		"no schema":           `{"result":{"data":[["1"]]}}`,
		"no quantity column":  answer([]string{"sku", "location_id"}, `["a","b"]`),
		"two quantity cols":   answer([]string{"quantity", "Quantity"}, `["1","2"]`),
		"short row":           answer([]string{"sku", "quantity"}, `["a"]`),
		"null":                answer([]string{"quantity"}, `[null]`),
		"not a number":        answer([]string{"quantity"}, `["lots"]`),
		"a fraction":          answer([]string{"quantity"}, `["1.5"]`),
		"too big":             answer([]string{"quantity"}, `["3000000000"]`),
		"an object":           answer([]string{"quantity"}, `[{"v":1}]`),
		"two rows":            answer([]string{"quantity"}, `["1"]`, `["2"]`),
	} {
		body = b
		if _, found, err := q.Lookup(ctx, "t", "SKU-0000001", "LOC-0002"); err == nil || found || !errors.Is(err, ErrUnexpectedAnswer) {
			t.Errorf("%s: found=%v err=%v", name, found, err)
		}
	}

	// the same failures as Query
	for st, want := range map[int]error{202: ErrAsync, 429: ErrRateLimited, 404: ErrNotFound} {
		status = st
		if _, _, err := q.Lookup(ctx, "t", "SKU-0000001", "LOC-0002"); err != want {
			t.Errorf("%d: %v", st, err)
		}
	}
	status, body = 400, `{"errors":[{"code":"bad_request","detail":"nope"}]}`
	if _, _, err := q.Lookup(ctx, "t", "SKU-0000001", "LOC-0002"); err == nil || !strings.Contains(err.Error(), "bad_request: nope") {
		t.Errorf("a 400 names what Confluent said: %v", err)
	}
	status = 500
	var se *StatusError
	if _, _, err := q.Lookup(ctx, "t", "SKU-0000001", "LOC-0002"); !errors.As(err, &se) || se.Status != 500 {
		t.Errorf("500: %v", err)
	}
}

// The look-up ends with its context: a table that does not answer cannot hold a request for ever.
func TestLookupStopsWithItsContext(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	q := &Querier{Endpoint: srv.URL, Auth: Auth{"k", "s"}, HTTP: srv.Client()}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, _, err := q.Lookup(ctx, "t", "SKU-0000001", "LOC-0002"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the look-up did not stop at its deadline")
	}
}

// The hot path keeps counting rows by whatever shape they have: only Lookup reads values.
func TestQueryStillCountsRows(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(answer([]string{"a", "b"}, `["1","2"]`, `["3","4"]`, `["5","6"]`)))
	}))
	defer srv.Close()
	q := &Querier{Endpoint: srv.URL, Auth: Auth{"k", "s"}, HTTP: srv.Client()}
	if n, err := q.Query(context.Background(), "SELECT 1"); err != nil || n != 3 {
		t.Fatal(n, err)
	}
}

// An Auth does not print its key or its secret, whichever way it is printed or logged, and it
// still signs a request.
func TestAuthIsRedacted(t *testing.T) {
	a := Auth{Key: "KEYKEYKEY1234", Secret: "SECRETSECRET5678"}
	q := &Querier{Endpoint: "https://x", Catalog: "env-1", Database: "lkc-1", Auth: a}
	tb := NewTables("env-1", "lkc-1", "t", a, nil)
	var logs bytes.Buffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("auth", "auth", a, "querier", q, "tables", tb)
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("auth", "auth", a, "querier", q)
	for name, got := range map[string]string{
		"%v": fmt.Sprintf("%v", a), "%+v": fmt.Sprintf("%+v", a), "%#v": fmt.Sprintf("%#v", a), "%s": fmt.Sprintf("%s", a),
		"Sprint": fmt.Sprint(a), "querier %+v": fmt.Sprintf("%+v", q), "querier %#v": fmt.Sprintf("%#v", q),
		"tables %+v": fmt.Sprintf("%+v", tb), "log": logs.String(),
	} {
		if strings.Contains(got, "KEYKEYKEY1234") || strings.Contains(got, "SECRETSECRET5678") {
			t.Errorf("%s prints a credential: %s", name, got)
		}
	}
	if !strings.Contains(fmt.Sprint(a), "redacted") || !strings.Contains(logs.String(), "redacted") {
		t.Error("the redaction is not visible")
	}
	req, _ := http.NewRequest("GET", "https://x", nil)
	a.apply(req)
	if u, p, ok := req.BasicAuth(); !ok || u != "KEYKEYKEY1234" || p != "SECRETSECRET5678" {
		t.Fatalf("the request is not signed: %v %v %v", u, p, ok)
	}
}
