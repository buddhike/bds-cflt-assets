package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"lightninginv/internal/catalog"
	"lightninginv/internal/lightning"
)

const ctok = "control-token-control-token-1234"

var errUnreachable = errors.New("dial tcp: unreachable")

func newControlSvc(t *testing.T) (*Service, http.Handler, *fakeSim) {
	t.Helper()
	return newControlSvcWith(t, newFakeSim())
}

func newControlSvcWith(t *testing.T, sim *fakeSim) (*Service, http.Handler, *fakeSim) {
	t.Helper()
	cat, _ := catalog.New(10)
	s := New(Options{DemoName: "d", Region: "us-east-1", Topic: "inventory_positions", Namespace: "ns",
		AccessToken: access, WorkerToken: wtok, ControlToken: ctok, Tables: &fakeTables{phase: lightning.PhaseActive}, Catalog: cat,
		Sim: sim, Now: func() time.Time { return time.Unix(1_000_000, 0) }})
	s.setTable(lightning.PhaseActive, "", "")
	s.settleReleases()
	return s, newHandler(t, s), sim
}

func bearerHdr(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token, "Content-Type": "application/json"}
}

const stopBody = `{"code":"SetSimulatorState","body":"Stopped"}`

type answer struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Error   string `json:"error"`
}

func control(t *testing.T, h http.Handler, hdr map[string]string, body string) (int, answer, string) {
	t.Helper()
	rec := do(h, "POST", "/control", hdr, body)
	var a answer
	_ = json.Unmarshal(rec.Body.Bytes(), &a)
	return rec.Code, a, rec.Body.String()
}

func startEverything(t *testing.T, s *Service) {
	t.Helper()
	if _, err := s.ApplyEvents(LoadChange{Running: yes()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyQueries(LoadChange{Running: yes()}); err != nil {
		t.Fatal(err)
	}
}

// The hook stops the events and every query scenario, by the path of the Stop buttons, and a second
// stop is a noop.
func TestTheControlHookStopsTheSimulationAndIsIdempotent(t *testing.T) {
	s, h, sim := newControlSvc(t)
	startEverything(t, s)
	if st := s.State(); !st.Events.Running || !st.Queries.Running {
		t.Fatalf("%+v", st)
	}
	code, a, raw := control(t, h, bearerHdr(ctok), stopBody)
	if code != 200 || a.Status != "applied" || !strings.Contains(a.Message, "the inventory events and the queries") {
		t.Fatalf("%d %s", code, raw)
	}
	st := s.State()
	if st.Events.Running || st.Queries.Running || st.Queries.ByScenario["by_sku"].Running || st.Queries.ByScenario["by_key"].Running {
		t.Fatalf("something still runs: %+v", st)
	}
	s.bg.Wait() // the table is told in the background
	if got := sim.running(); len(got) != 0 {
		t.Fatalf("the table still says %v: the engine stops, then running=false is written", got)
	}
	// Workers learn it from their next heartbeat.
	if p, _ := s.Heartbeat(hb("p1", "producer")); p.Run {
		t.Fatal("a producer is still told to run")
	}
	if q, _ := s.Heartbeat(hb("q1", "query")); q.Run || len(q.Scenarios) != 0 {
		t.Fatalf("a query worker is still told to run: %+v", q)
	}
	// Twice is safe, and says so.
	code, a, raw = control(t, h, bearerHdr(ctok), stopBody)
	if code != 200 || a.Status != "noop" || !strings.Contains(a.Message, "Nothing was running") {
		t.Fatalf("%d %s", code, raw)
	}
	// And a person can start again afterwards: the table was released.
	if res, err := s.ApplyEvents(LoadChange{Running: yes()}); err != nil || !res.Started {
		t.Fatalf("%+v %v", res, err)
	}
	// Only the queries running is still an "applied".
	if _, err := s.ApplyEvents(LoadChange{Running: no()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyQueries(LoadChange{Scenarios: map[string]bool{"by_key": true}}); err != nil {
		t.Fatal(err)
	}
	if code, a, raw = control(t, h, bearerHdr(ctok), stopBody); code != 200 || a.Status != "applied" || strings.Contains(a.Message, "events") {
		t.Fatalf("%d %s", code, raw)
	}
}

// Starting is a person's action in the demo: the hook refuses it, and anything but "Stopped".
func TestTheControlHookRefusesToStartAnything(t *testing.T) {
	s, h, sim := newControlSvc(t)
	for _, body := range []string{"Started", "Running", "stopped", "STOPPED", " Stopped", "Stopped ", "", "Stopped\n", `{"state":"Stopped"}`, "Pause"} {
		raw, _ := json.Marshal(map[string]string{"code": "SetSimulatorState", "body": body})
		code, a, out := control(t, h, bearerHdr(ctok), string(raw))
		if code != 400 || a.Error != "invalid_body" {
			t.Errorf("body %q: %d %s", body, code, out)
		}
	}
	if st := s.State(); st.Events.Running || st.Queries.Running || len(sim.running()) != 0 {
		t.Fatalf("a refused command started something: %+v", st)
	}
	// A missing body is the empty one.
	if code, a, out := control(t, h, bearerHdr(ctok), `{"code":"SetSimulatorState"}`); code != 400 || a.Error != "invalid_body" {
		t.Errorf("no body: %d %s", code, out)
	}
	// A refused command changes nothing that runs.
	startEverything(t, s)
	if code, _, _ := control(t, h, bearerHdr(ctok), `{"code":"SetSimulatorState","body":"Started"}`); code != 400 {
		t.Fatal(code)
	}
	if st := s.State(); !st.Events.Running || !st.Queries.Running {
		t.Fatalf("a refused command stopped something: %+v", st)
	}
}

func TestAnUnknownCommandIs501(t *testing.T) {
	_, h, _ := newControlSvc(t)
	for _, c := range []string{"SetSimulatorRate", "Reboot", "setSimulatorState", "A", strings.Repeat("A", 64)} {
		code, a, raw := control(t, h, bearerHdr(ctok), `{"code":"`+c+`","body":"x"}`)
		if code != 501 || a.Error != "unknown_command" {
			t.Errorf("%s: %d %s", c, code, raw)
		}
	}
}

// The route takes only the control token as a bearer. The cookie, the access token and the worker
// token are not it, and a wrong token does nothing.
func TestTheControlHookNeedsTheControlToken(t *testing.T) {
	s, h, _ := newControlSvc(t)
	startEverything(t, s)
	cookie := cookieHdr()
	cookie["Content-Type"] = "application/json"
	cookie[CSRFHeader] = "1"
	for name, hdr := range map[string]map[string]string{
		"no credentials":        {"Content-Type": "application/json"},
		"the access cookie":     cookie,
		"the access token":      bearerHdr(access),
		"the worker token":      bearerHdr(wtok),
		"a wrong token":         bearerHdr("control-token-control-token-9999"),
		"a prefix of the token": bearerHdr(ctok[:len(ctok)-1]),
		"the token and more":    bearerHdr(ctok + "x"),
		"an empty bearer":       {"Authorization": "Bearer "},
		"another scheme":        {"Authorization": "Basic " + ctok},
		"the token as it is":    {"Authorization": ctok},
		"the token in a query":  {},
	} {
		path := "/control"
		if name == "the token in a query" {
			path += "?token=" + ctok + "&access=" + ctok
		}
		rec := do(h, "POST", path, hdr, stopBody)
		if rec.Code != 401 {
			t.Errorf("%s: %d", name, rec.Code)
		}
		if strings.Contains(rec.Body.String(), ctok) {
			t.Errorf("%s: the answer holds the token", name)
		}
	}
	if st := s.State(); !st.Events.Running || !st.Queries.Running {
		t.Fatalf("a refused command stopped something: %+v", st)
	}
	// The scheme is case-insensitive, as bearer tokens are.
	if code, _, raw := control(t, h, map[string]string{"Authorization": "bearer " + ctok}, stopBody); code != 200 {
		t.Errorf("%d %s", code, raw)
	}
}

// A demo with no control token has no hook: nothing opens it, not even an empty bearer.
func TestWithNoControlTokenTheHookIsOff(t *testing.T) {
	s, _, _, _ := newSvc(t)
	h := newHandler(t, s)
	for _, hdr := range []map[string]string{bearerHdr(""), bearerHdr("x"), {"Authorization": "Bearer "}, {}} {
		if rec := do(h, "POST", "/control", hdr, stopBody); rec.Code != 401 {
			t.Errorf("%v: %d", hdr, rec.Code)
		}
	}
}

func TestTheControlRequestIsStrict(t *testing.T) {
	s, h, _ := newControlSvc(t)
	startEverything(t, s)
	for name, body := range map[string]string{
		"malformed JSON":        `{"code":"SetSimulatorState","body":`,
		"not JSON":              `Stopped`,
		"empty":                 ``,
		"an array":              `["SetSimulatorState","Stopped"]`,
		"a string":              `"Stopped"`,
		"data after the object": stopBody + `{"code":"x"}`,
		"text after the object": stopBody + ` x`,
		"a number for the body": `{"code":"SetSimulatorState","body":1}`,
		"a null code":           `{"code":null,"body":"Stopped"}`,
		"no code":               `{"body":"Stopped"}`,
		"an empty code":         `{"code":"","body":"Stopped"}`,
		"a code with a space":   `{"code":"Set Simulator","body":"Stopped"}`,
		"a code with a dash":    `{"code":"Set-Simulator","body":"Stopped"}`,
		"a code from a digit":   `{"code":"1Set","body":"Stopped"}`,
		"a code too long":       `{"code":"` + strings.Repeat("A", 65) + `","body":"Stopped"}`,
		"a path in the code":    `{"code":"../Stopped","body":"Stopped"}`,
	} {
		code, a, raw := control(t, h, bearerHdr(ctok), body)
		if code != 400 || a.Error != "invalid_request" {
			t.Errorf("%s: %d %s", name, code, raw)
		}
	}
	if st := s.State(); !st.Events.Running || !st.Queries.Running {
		t.Fatalf("a refused command stopped something: %+v", st)
	}
}

// The body field of a command is at most 4096 bytes, and the whole request is read through a 16 KiB
// limit. More of the request is 413 and is never decoded, so it cannot become a command. A body
// field over 4096 bytes in a request that fits is 400 invalid_body, for any code.
func TestTheControlRequestAndItsBodyAreBounded(t *testing.T) {
	s, h, _ := newControlSvc(t)
	startEverything(t, s)
	command := func(code string, bodyLen int) string {
		return `{"code":"` + code + `","body":"` + strings.Repeat("a", bodyLen) + `"}`
	}
	// A body field of exactly 4096 bytes is read (and here it is an unknown command, which is 501).
	if code, _, raw := control(t, h, bearerHdr(ctok), command("SetSomethingElse", 4096)); code != 501 {
		t.Errorf("a body of 4096 bytes: %d %s", code, raw)
	}
	// One byte more is invalid_body, whatever the code, and before the command is looked up.
	for _, c := range []string{"SetSimulatorState", "SetSomethingElse"} {
		code, a, raw := control(t, h, bearerHdr(ctok), command(c, 4097))
		if code != 400 || a.Error != "invalid_body" {
			t.Errorf("%s with a body of 4097 bytes: %d %s", c, code, raw)
		}
	}
	// The body field is counted in bytes after the JSON is decoded: escapes do not hide its size.
	escaped := `{"code":"SetSomethingElse","body":"` + strings.Repeat(`\u00e9`, 2049) + `"}` // 2049 x 2 bytes = 4098
	if code, a, raw := control(t, h, bearerHdr(ctok), escaped); code != 400 || a.Error != "invalid_body" {
		t.Errorf("a body of 4098 bytes by escapes: %d %s", code, raw)
	}
	// The whole request: 16 KiB is read, one byte more is 413 and never decoded.
	pad := func(total int) string { // a valid request of exactly total bytes, padded after the object
		base := `{"code":"SetSomethingElse","body":"x"}`
		return base + strings.Repeat(" ", total-len(base))
	}
	if code, _, raw := control(t, h, bearerHdr(ctok), pad(16384)); code != 501 {
		t.Errorf("16384 bytes: %d %s", code, raw)
	}
	for _, n := range []int{16385, 20000, 1 << 20} {
		code, a, raw := control(t, h, bearerHdr(ctok), pad(n))
		if code != 413 || a.Error != "too_large" {
			t.Errorf("%d bytes: %d %s", n, code, raw[:min(len(raw), 200)])
		}
	}
	// A valid stop with padding past 16 KiB is 413 and does not run.
	if code, _, _ := control(t, h, bearerHdr(ctok), stopBody+strings.Repeat(" ", 16384)); code != 413 {
		t.Errorf("padded stop: %d", code)
	}
	// A request near the limit with an oversize body field is the body that is wrong, not the size.
	if code, a, raw := control(t, h, bearerHdr(ctok), command("SetSimulatorState", 16000)); code != 400 || a.Error != "invalid_body" {
		t.Errorf("a body of 16000 bytes: %d %s", code, raw[:min(len(raw), 200)])
	}
	if st := s.State(); !st.Events.Running || !st.Queries.Running {
		t.Fatalf("a refused command stopped something: %+v", st)
	}
}

// A newer Launchpad may add a field. This demo ignores what it does not know, as PIMS and API
// diagnosis do, so the same request is not a 400 here and a 200 there. What follows the object is
// still refused.
func TestTheControlRequestIgnoresFieldsItDoesNotKnow(t *testing.T) {
	s, h, _ := newControlSvc(t)
	startEverything(t, s)
	if code, a, raw := control(t, h, bearerHdr(ctok), `{"code":"SetSimulatorState","body":"Stopped","extra":1,"nested":{"a":[1,2]},"request_id":"r-1"}`); code != 200 || a.Status != "applied" {
		t.Fatalf("unknown fields: %d %s", code, raw)
	}
	if st := s.State(); st.Events.Running || st.Queries.Running {
		t.Fatalf("%+v", st)
	}
	// Unknown fields do not make an unknown body valid, and data after the object is still a 400.
	if code, a, raw := control(t, h, bearerHdr(ctok), `{"code":"SetSimulatorState","body":"Started","extra":1}`); code != 400 || a.Error != "invalid_body" {
		t.Errorf("%d %s", code, raw)
	}
	for _, body := range []string{stopBody + `{"code":"x"}`, stopBody + ` x`, stopBody + `,`} {
		if code, a, raw := control(t, h, bearerHdr(ctok), body); code != 400 || a.Error != "invalid_request" {
			t.Errorf("%q: %d %s", body, code, raw)
		}
	}
}

// The route is for POST, outside the cookie gate, and reachable through CloudFront: that is how
// Launchpad, which is not in the VPC, calls it. The workers' route is the one CloudFront refuses.
func TestTheControlHookIsReachableThroughCloudFront(t *testing.T) {
	s, h, _ := newControlSvc(t)
	startEverything(t, s)
	hdr := bearerHdr(ctok)
	hdr["X-Amz-Cf-Id"] = "abc"
	hdr["CloudFront-Forwarded-Proto"] = "https"
	hdr["X-Forwarded-Proto"] = "https"
	code, a, raw := control(t, h, hdr, stopBody)
	if code != 200 || a.Status != "applied" {
		t.Fatalf("%d %s", code, raw)
	}
	// And the heartbeat, which workers call, is not.
	whdr := bearerHdr(wtok)
	whdr["X-Amz-Cf-Id"] = "abc"
	if rec := do(h, "POST", "/internal/heartbeat", whdr, `{"id":"w","role":"query"}`); rec.Code != 401 {
		t.Errorf("heartbeat through CloudFront: %d", rec.Code)
	}
	// Other methods are not the hook.
	for _, m := range []string{"GET", "PUT", "DELETE", "PATCH"} {
		rec := do(h, m, "/control", bearerHdr(ctok), stopBody)
		if rec.Code == 200 {
			t.Errorf("%s /control answered 200", m)
		}
	}
	rec := do(h, "POST", "/control", bearerHdr(ctok), stopBody)
	if got := rec.Header().Get("Content-Type"); got != "application/json" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("headers: %v", rec.Header())
	}
}

// A stop must not need the table: the engine stops, the hook answers, and the release is owed.
func TestTheControlHookStopsEvenWhenTheTableIsDown(t *testing.T) {
	s, h, sim := newControlSvc(t)
	startEverything(t, s)
	sim.setErrs(nil, errUnreachable)
	code, a, raw := control(t, h, bearerHdr(ctok), stopBody)
	if code != 200 || a.Status != "applied" {
		t.Fatalf("%d %s", code, raw)
	}
	if st := s.State(); st.Events.Running || st.Queries.Running {
		t.Fatalf("%+v", st)
	}
	if strings.Contains(raw, "unreachable") {
		t.Errorf("the table's error is in the answer: %s", raw)
	}
	s.bg.Wait()
	sim.setErrs(nil, nil)
	s.settleReleases()
	if got := sim.running(); len(got) != 0 {
		t.Fatalf("the release was never written: %v", got)
	}
}

// The catalogue load is seeding, not simulating: a stop says so and leaves it.
func TestTheControlHookLeavesTheCatalogueLoad(t *testing.T) {
	s, h, _ := newControlSvc(t)
	s.Heartbeat(hb("p1", "producer"))
	if err := s.StartSeed(); err != nil {
		t.Fatal(err)
	}
	// Only the load runs: nothing to stop.
	code, a, raw := control(t, h, bearerHdr(ctok), stopBody)
	if code != 200 || a.Status != "noop" {
		t.Fatalf("%d %s", code, raw)
	}
	if s.State().Catalogue.Status != "loading" {
		t.Fatal("the catalogue load was stopped")
	}
	if _, err := s.ApplyEvents(LoadChange{Running: yes()}); err != nil {
		t.Fatal(err)
	}
	code, a, raw = control(t, h, bearerHdr(ctok), stopBody)
	if code != 200 || a.Status != "applied" || !strings.Contains(a.Message, "catalogue load") {
		t.Fatalf("%d %s", code, raw)
	}
	if s.State().Catalogue.Status != "loading" {
		t.Fatal("the catalogue load was stopped")
	}
}

// The token is in no log line and no answer.
func TestTheControlTokenIsNeverLogged(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)
	s, h, _ := newControlSvc(t)
	startEverything(t, s)
	control(t, h, bearerHdr(ctok), stopBody)
	control(t, h, bearerHdr("control-token-control-token-9999"), stopBody)
	control(t, h, bearerHdr(ctok), `{"code":"Reboot","body":"x"}`)
	if strings.Contains(buf.String(), ctok) || strings.Contains(buf.String(), "control-token-control-token-9999") {
		t.Errorf("a token is in the log:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "A control command was applied") {
		t.Errorf("an applied command is not logged:\n%s", buf.String())
	}
}

// A new code is one entry in the table: the table is what the route consults, and the one command
// is SetSimulatorState.
func TestTheCommandTableHasTheOneCommand(t *testing.T) {
	var names []string
	for n := range commands {
		names = append(names, n)
		if !codePattern.MatchString(n) {
			t.Errorf("%q is not a valid command code", n)
		}
	}
	if len(names) != 1 || names[0] != "SetSimulatorState" {
		t.Errorf("commands: %v", names)
	}
}
