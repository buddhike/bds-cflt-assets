package main

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"lightninginv/internal/catalog"
	"lightninginv/internal/config"
	"lightninginv/internal/server"
	"lightninginv/internal/worker"
)

const token = "0123456789012345678901234567890123"

// controlConfig is a valid configuration of the control task, as config.Load makes it.
func controlConfig(t *testing.T) config.Config {
	t.Helper()
	env := map[string]string{
		"LIGHTNING_ROLE": "control", "LIGHTNING_AWS_REGION": "us-east-1", "LIGHTNING_DEMO_NAME": "d-1",
		"LIGHTNING_TOPIC": "inventory_positions", "LIGHTNING_WORKER_TOKEN": token, "LIGHTNING_ACCESS_TOKEN": token,
		"LIGHTNING_ENVIRONMENT_ID": "env-1", "LIGHTNING_KAFKA_CLUSTER_ID": "lkc-1",
		"LIGHTNING_METRICS_NAMESPACE": "LightningInventory/d-1", "LIGHTNING_KAFKA_BOOTSTRAP": "b:9092",
		"LIGHTNING_VALUE_SCHEMA_ID": "100001",
		"LIGHTNING_STATUS_API_KEY":  "st", "LIGHTNING_STATUS_API_SECRET": "sts",
		"LIGHTNING_CLOUD_API_KEY": "m", "LIGHTNING_CLOUD_API_SECRET": "ms",
		"LIGHTNING_CONSOLE_KAFKA_API_KEY": "ck", "LIGHTNING_CONSOLE_KAFKA_API_SECRET": "cks",
		"LIGHTNING_CONSOLE_GLOBAL_API_KEY": "cg", "LIGHTNING_CONSOLE_GLOBAL_API_SECRET": "cgs",
	}
	cfg, err := config.Load(func(n string) string { return env[n] })
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

type logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func capture(t *testing.T) *logs {
	t.Helper()
	l := &logs{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(l, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return l
}

func TestConsoleIsBuiltFromAGoodConfiguration(t *testing.T) {
	l := capture(t)
	c := newConsole(controlConfig(t), http.DefaultClient)
	defer c.close()
	if c.positions == nil || c.writer == nil || c.catalog == (zeroCatalog()) {
		t.Fatalf("the console is off: %+v\n%s", c, l.String())
	}
	if out := l.String(); out != "" {
		t.Fatalf("a good configuration logged:\n%s", out)
	}
}

// A console setting that is present and wrong turns the console off with an Error line, and does
// not stop the control task: the UI, the heartbeat and the loads do not depend on it.
func TestABadConsoleSettingTurnsTheConsoleOffNotTheTask(t *testing.T) {
	for name, mutate := range map[string]func(*config.Config){
		"a bootstrap that is not host:port": func(c *config.Config) { c.KafkaBootstrap = "host:notaport" },
		"no schema id":                      func(c *config.Config) { c.ValueSchemaID = 0 },
		"no catalogue density":              func(c *config.Config) { c.LocationsPerSKU = 0 },
	} {
		l := capture(t)
		cfg := controlConfig(t)
		mutate(&cfg)
		c := newConsole(cfg, http.DefaultClient)
		if c.positions != nil || c.writer != nil || c.catalog != zeroCatalog() {
			t.Errorf("%s: the console is not off: %+v", name, c)
		}
		if c.close == nil {
			t.Fatalf("%s: no close", name)
		}
		c.close() // callable
		out := l.String()
		if !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "The inventory console is off") {
			t.Errorf("%s: no Error line:\n%s", name, out)
		}
		for _, secret := range []string{"cks", "cgs", token} {
			if strings.Contains(out, secret) {
				t.Errorf("%s: the log holds a secret:\n%s", name, out)
			}
		}

		// the task around it still serves: the console answers 503, everything else works
		svc := server.New(server.Options{DemoName: "d", Topic: cfg.Topic, AccessToken: token, WorkerToken: token,
			Catalog: c.catalog, Positions: c.positions, Writer: c.writer})
		h := svc.Handler(fs.FS(fstest.MapFS{"index.html": {Data: []byte("ui")}}))
		if rec := serve(h, "GET", "/healthz", nil, ""); rec.Code != 200 {
			t.Errorf("%s: /healthz %d", name, rec.Code)
		}
		login := serve(h, "GET", "/?access="+token, nil, "")
		cookie := login.Result().Cookies()
		if len(cookie) != 1 {
			t.Fatalf("%s: no cookie: %d", name, login.Code)
		}
		hdr := map[string]string{"Cookie": cookie[0].Name + "=" + cookie[0].Value, "X-LIGHTNING": "1"}
		if rec := serve(h, "GET", "/api/state", hdr, ""); rec.Code != 200 {
			t.Errorf("%s: /api/state %d", name, rec.Code)
		}
		for _, p := range []string{"select", "query", "adjust"} {
			if rec := serve(h, "POST", "/api/inventory/"+p, hdr, `{}`); rec.Code != 503 {
				t.Errorf("%s: console %s: %d, want 503", name, p, rec.Code)
			}
		}
		if rec := serve(h, "POST", "/internal/heartbeat", map[string]string{"Authorization": "Bearer " + token}, `{"id":"w1","role":"query"}`); rec.Code != 200 {
			t.Errorf("%s: a worker's heartbeat: %d", name, rec.Code)
		}
	}
}

func serve(h http.Handler, method, path string, hdr map[string]string, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func zeroCatalog() catalog.Catalog { return catalog.Catalog{} }

// recordingRT answers every request with body and keeps who signed it.
type recordingRT struct {
	mu    sync.Mutex
	users []string
	pass  []string
	body  string
}

func (r *recordingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	u, p, _ := req.BasicAuth()
	r.mu.Lock()
	r.users, r.pass = append(r.users, u), append(r.pass, p)
	r.mu.Unlock()
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(r.body)), Request: req}, nil
}

func (r *recordingRT) signedBy() (users, pass []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.users...), append([]string(nil), r.pass...)
}

// Which credential three of the control task's clients sign with: the console's look-up (its
// Global key), the console's Kafka client (its Kafka key) and the table's status reader (the
// status key). The browser can reach the console (Query, Sell, Stock), so the console must use the
// console account's keys and never the status account's, which is CloudClusterAdmin. The config has
// a different value for every key, so a client wired to another one shows.
//
// It pins the helpers newConsole and newTables, and the constructor newKafkaSender. It does NOT
// cover runControl's own wiring of those helpers into server.Options, nor the fourth client, the
// Metrics API's, built there from the Cloud key (confluentmetrics.New).
func TestTheHelpersBuildingTheConsoleAndStatusClientsUseTheRightKeys(t *testing.T) {
	cfg := controlConfig(t)
	keys := map[string]string{"console Global": cfg.ConsoleGlobalAPIKey, "console Kafka": cfg.ConsoleKafkaAPIKey, "status": cfg.StatusAPIKey, "cloud": cfg.CloudAPIKey}
	seen := map[string]string{}
	for name, k := range keys {
		if other, dup := seen[k]; dup || k == "" {
			t.Fatalf("the config gives %s and %s the same key %q: the test could not tell them apart", name, other, k)
		}
		seen[k] = name
	}
	if cfg.ConsoleGlobalAPIKey != "cg" || cfg.StatusAPIKey != "st" || cfg.ConsoleKafkaAPIKey != "ck" {
		t.Fatalf("controlConfig changed: %q %q %q", cfg.ConsoleGlobalAPIKey, cfg.StatusAPIKey, cfg.ConsoleKafkaAPIKey)
	}

	// the console's look-up (Query, and the read of Sell and Stock): the console's Global key
	lookup := &recordingRT{body: `{"result":{"schema":{"columns":[{"name":"quantity"}]},"data":[["7"]]}}`}
	var sentUser, sentSecret, sentBootstrap, sentTopic string
	old := newKafkaSender
	newKafkaSender = func(bootstrap, key, secret, topic string) (*worker.KafkaSender, error) {
		sentUser, sentSecret, sentBootstrap, sentTopic = key, secret, bootstrap, topic
		return old(bootstrap, key, secret, topic)
	}
	defer func() { newKafkaSender = old }()
	con := newConsole(cfg, &http.Client{Transport: lookup})
	defer con.close()
	if con.positions == nil {
		t.Fatal("the console is off")
	}
	if q, found, err := con.positions.Lookup(context.Background(), cfg.Topic, "SKU-0000000", "LOC-1126"); err != nil || !found || q != 7 {
		t.Fatalf("%d %v %v", q, found, err)
	}
	if users, pass := lookup.signedBy(); len(users) != 1 || users[0] != "cg" || pass[0] != "cgs" {
		t.Fatalf("the console's look-up was signed by %v / %v, want the console's Global key cg / cgs (not the status account's st)", users, pass)
	}

	// the console's Kafka client: the console's Kafka key
	if sentUser != "ck" || sentSecret != "cks" || sentBootstrap != "b:9092" || sentTopic != "inventory_positions" {
		t.Fatalf("the console's Kafka client was made with %q / %q for %q on %q, want ck / cks for b:9092 on inventory_positions", sentUser, sentSecret, sentBootstrap, sentTopic)
	}

	// the table's status: the status account's key
	status := &recordingRT{body: `{"data":[{"spec":{"topic_name":"inventory_positions"},"status":{"phase":"ACTIVE"}}]}`}
	if phase, _, err := newTables(cfg, &http.Client{Transport: status}).Status(context.Background()); err != nil || phase != "ACTIVE" {
		t.Fatalf("%q %v", phase, err)
	}
	if users, pass := status.signedBy(); len(users) != 1 || users[0] != "st" || pass[0] != "sts" {
		t.Fatalf("the table's status was read with %v / %v, want the status key st / sts", users, pass)
	}
}
