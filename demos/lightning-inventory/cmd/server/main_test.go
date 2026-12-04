package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"lightninginv/internal/catalogstore"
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
		"LIGHTNING_TOPIC": "inventory_positions", "LIGHTNING_WORKER_TOKEN": "worker-token-worker-token-1234", "LIGHTNING_ACCESS_TOKEN": token, "LIGHTNING_CONTROL_TOKEN": "control-token-control-token-1234",
		"LIGHTNING_ENVIRONMENT_ID": "env-1", "LIGHTNING_KAFKA_CLUSTER_ID": "lkc-1",
		"LIGHTNING_METRICS_NAMESPACE": "LightningInventory/d-1", "LIGHTNING_KAFKA_BOOTSTRAP": "b:9092",
		"LIGHTNING_CATALOGUE_TABLE": "d-1-catalogue",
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
	if c.positions == nil || c.writer == nil {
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
	} {
		l := capture(t)
		cfg := controlConfig(t)
		mutate(&cfg)
		c := newConsole(cfg, http.DefaultClient)
		if c.positions != nil || c.writer != nil {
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
		cat, err := controlCatalogue(cfg)
		if err != nil {
			t.Fatal(err)
		}
		svc := server.New(server.Options{DemoName: "d", Topic: cfg.Topic, AccessToken: token, WorkerToken: token,
			Catalog: cat, Positions: c.positions, Writer: c.writer})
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
		rec := serve(h, "GET", "/api/state", hdr, "")
		if rec.Code != 200 {
			t.Errorf("%s: /api/state %d", name, rec.Code)
		}
		// The catalogue is control's, not the console's: with the console off the page still says
		// how many positions the catalogue has, and the size can still be chosen.
		var st struct {
			Catalogue struct {
				Positions int64 `json:"positions"`
			} `json:"catalogue"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || st.Catalogue.Positions < 9_000_000 {
			t.Errorf("%s: the catalogue has %d positions with the console off (%v)", name, st.Catalogue.Positions, err)
		}
		size := serve(h, "POST", "/api/catalogue/size", hdr, `{"skus":100,"locations":5}`)
		if err := json.Unmarshal(size.Body.Bytes(), &st); size.Code != 200 || err != nil || st.Catalogue.Positions < 100 || st.Catalogue.Positions > 500 {
			t.Errorf("%s: choosing a size with the console off: %d, %d positions (%v)", name, size.Code, st.Catalogue.Positions, err)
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

// fakeRestorer fails the first n times it is asked.
type fakeRestorer struct {
	failFirst int
	calls     int
	err       error
}

func (f *fakeRestorer) Restore(context.Context) error {
	f.calls++
	if f.calls <= f.failFirst {
		return f.err
	}
	return nil
}

func TestRestoreIsTriedAgainBeforeItGivesUp(t *testing.T) {
	boom := errors.New("AccessDenied")
	ok := &fakeRestorer{}
	if err := restoreCatalogue(context.Background(), ok, 3, time.Millisecond); err != nil || ok.calls != 1 {
		t.Fatalf("%v after %d calls", err, ok.calls)
	}
	later := &fakeRestorer{failFirst: 2, err: boom}
	if err := restoreCatalogue(context.Background(), later, 3, time.Millisecond); err != nil || later.calls != 3 {
		t.Fatalf("%v after %d calls: a permission that takes a moment must be waited for", err, later.calls)
	}
	never := &fakeRestorer{failFirst: 100, err: boom}
	err := restoreCatalogue(context.Background(), never, 3, time.Millisecond)
	if !errors.Is(err, boom) || never.calls != 3 || !strings.Contains(err.Error(), "could not be restored") {
		t.Fatalf("%v after %d calls", err, never.calls)
	}
}

// A saved record that is not usable is not tried again: it will read the same next time.
func TestAnUnusableRecordIsNotRetried(t *testing.T) {
	f := &fakeRestorer{failFirst: 100, err: fmt.Errorf("%w: skus is missing", catalogstore.ErrNotUsable)}
	start := time.Now()
	err := restoreCatalogue(context.Background(), f, restoreAttempts, time.Minute)
	if !errors.Is(err, catalogstore.ErrNotUsable) || f.calls != 1 || time.Since(start) > 5*time.Second {
		t.Fatalf("%v after %d calls in %v", err, f.calls, time.Since(start))
	}
	// The operator is told what mends it, because the task will not.
	if !strings.Contains(err.Error(), "delete the item with id catalogue") {
		t.Fatalf("no remedy in %q", err)
	}
}

// The restore, at its slowest, ends before the control service's health check gives up on the task,
// leaving the load balancer the time it needs to see the task healthy: a task that listens late
// is stopped as unhealthy. The limits are read from the Terraform, not copied here.
func TestTheRestoreFitsInTheHealthCheckGrace(t *testing.T) {
	number := func(file, pattern string) int {
		t.Helper()
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		m := regexp.MustCompile(pattern).FindSubmatch(b)
		if m == nil {
			t.Fatalf("%s has no %s", file, pattern)
		}
		n, err := strconv.Atoi(string(m[1]))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	grace := time.Duration(number("../../tf/ecs.tf", `(?m)^\s*health_check_grace_period_seconds\s*=\s*(\d+)`)) * time.Second
	interval := time.Duration(number("../../tf/network.tf", `(?m)^\s*interval\s*=\s*(\d+)`)) * time.Second
	checks := number("../../tf/network.tf", `(?m)^\s*healthy_threshold\s*=\s*(\d+)`)
	// Each attempt is a read and a first write, each as long as catalogstore lets a call take.
	worst := time.Duration(restoreAttempts)*2*catalogstore.DefaultTimeout + time.Duration(restoreAttempts-1)*restoreWait
	healthy := time.Duration(checks) * interval
	if worst+healthy >= grace {
		t.Fatalf("the restore can take %v and the load balancer needs %v more to see the task healthy, past the %v the control service is given", worst, healthy, grace)
	}
}

func TestRestoreStopsWhenTheTaskIsStopped(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := &fakeRestorer{failFirst: 100, err: errors.New("x")}
	start := time.Now()
	if err := restoreCatalogue(ctx, f, restoreAttempts, time.Minute); err == nil || f.calls != 1 || time.Since(start) > 5*time.Second {
		t.Fatalf("%v after %d calls in %v", err, f.calls, time.Since(start))
	}
}

// The store is the one table the configuration names, and its calls are the two the task's role
// allows (the type does not offer any other).
func TestTheCatalogueStoreUsesTheConfiguredTable(t *testing.T) {
	cfg := controlConfig(t)
	st := newCatalogueStore(cfg, aws.Config{Region: cfg.AWSRegion})
	if st.Table != "d-1-catalogue" || st.API == nil {
		t.Fatalf("%+v", st)
	}
	// The same table keeps the catalogue's item and the simulation's, through the same two calls.
	var _ catalogstore.Store = st
	var _ catalogstore.Simulation = st
}

// Without a key the access gate is the legacy one. With one it is the signed one, and a key that
// cannot be used stops the task: it never falls back to the legacy mode, which would open the demo
// to the raw token.
func TestTheAccessGateModeFollowsTheKey(t *testing.T) {
	cfg := controlConfig(t)
	if v, err := newLinks(cfg); v != nil || err != nil {
		t.Fatalf("no key: %v, %v", v, err)
	}
	cfg.AccessPublicKey = "MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEGki3yJR4hjLadhpnXs8fNyGrt/GetNZUaR+WVkNVpBugNgaLlSKF1lcuUckO1fveCGvOJ7sa30WCabFjTiZNyQ=="
	cfg.LaunchpadAud = "sample-demo/3f9a1c"
	v, err := newLinks(cfg)
	if err != nil || v == nil {
		t.Fatalf("the golden key: %v, %v", v, err)
	}
	if _, err := v.Link("v1.a.b", time.Now()); err == nil {
		t.Error("a junk link verified")
	}
	for name, key := range map[string]string{"not base64": "%%%", "not a key": "aGVsbG8=", "truncated": cfg.AccessPublicKey[:50]} {
		bad := cfg
		bad.AccessPublicKey = key
		v, err := newLinks(bad)
		if v != nil || err == nil || !strings.Contains(err.Error(), "the demo does not start") {
			t.Errorf("%s: %v, %v", name, v, err)
		}
		if strings.Contains(err.Error(), key) && len(key) > 10 {
			t.Errorf("%s: the error holds the key", name)
		}
	}
	// A key with no audience cannot be used either.
	noAud := cfg
	noAud.LaunchpadAud = ""
	if _, err := newLinks(noAud); err == nil {
		t.Error("a key with no audience was accepted")
	}
}

// Only the exact empty string is the legacy mode. A key that is only white space is a key that
// cannot be used: the task does not start, and the demo is never open to the raw token.
func TestAWhiteSpaceKeyStopsTheTaskAndIsNeverTheLegacyMode(t *testing.T) {
	for _, v := range []string{" ", "\t", "\n", "   \n  "} {
		cfg := controlConfig(t)
		cfg.AccessPublicKey, cfg.LaunchpadAud = v, "sample-demo/3f9a1c"
		if got, err := newLinks(cfg); got != nil || err == nil {
			t.Errorf("%q: %v, %v", v, got, err)
		}
	}
	// Through config.Load, as the task reads its environment.
	for _, v := range []string{" ", "\n"} {
		env := map[string]string{
			"LIGHTNING_ROLE": "control", "LIGHTNING_AWS_REGION": "us-east-1", "LIGHTNING_DEMO_NAME": "d-1",
			"LIGHTNING_TOPIC": "inventory_positions", "LIGHTNING_WORKER_TOKEN": "worker-token-worker-token-1234", "LIGHTNING_ACCESS_TOKEN": token,
			"LIGHTNING_CONTROL_TOKEN":  "control-token-control-token-1234",
			"LIGHTNING_ENVIRONMENT_ID": "env-1", "LIGHTNING_KAFKA_CLUSTER_ID": "lkc-1", "LIGHTNING_METRICS_NAMESPACE": "n/d-1",
			"LIGHTNING_KAFKA_BOOTSTRAP": "b:9092", "LIGHTNING_CATALOGUE_TABLE": "d-1-catalogue", "LIGHTNING_VALUE_SCHEMA_ID": "100001",
			"LIGHTNING_STATUS_API_KEY": "st", "LIGHTNING_STATUS_API_SECRET": "sts", "LIGHTNING_CLOUD_API_KEY": "m", "LIGHTNING_CLOUD_API_SECRET": "ms",
			"LIGHTNING_CONSOLE_KAFKA_API_KEY": "ck", "LIGHTNING_CONSOLE_KAFKA_API_SECRET": "cks",
			"LIGHTNING_CONSOLE_GLOBAL_API_KEY": "cg", "LIGHTNING_CONSOLE_GLOBAL_API_SECRET": "cgs",
			"LIGHTNING_ACCESS_PUBLIC_KEY": v, "LIGHTNING_LAUNCHPAD_AUD": "lightning-inventory/default",
		}
		cfg, err := config.Load(func(n string) string { return env[n] })
		if err != nil {
			t.Fatalf("%q: %v", v, err)
		}
		if got, err := newLinks(cfg); got != nil || err == nil {
			t.Errorf("%q through config.Load: %v, %v: the task took it for the legacy mode", v, got, err)
		}
	}
}
