package main

import (
	"bytes"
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
