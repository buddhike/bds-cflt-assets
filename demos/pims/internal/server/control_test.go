package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pims/internal/compose"
	"pims/internal/pipeline"
	"pims/internal/sim"
	"pims/internal/simstate"
)

// controlRig is a service whose setup is done, with a simulation state store the test can see.
func controlRig(t *testing.T) (*rig, *simstate.Memory) {
	t.Helper()
	state := simstate.NewMemory()
	deps := fakeDeps(nil)
	deps.SimState = state
	r := newRigWith(t, deps)
	r.svc.Start(context.Background())
	waitFor(t, "setup", func() bool {
		st := r.svc.State()
		return st.Busy == "" && len(st.Steps) > 0 && st.Steps[len(st.Steps)-1].Status == "done"
	})
	return r, state
}

func control(t *testing.T, r *rig, token, body string) (*http.Response, string) {
	t.Helper()
	hdr := map[string]string{"Content-Type": "application/json"}
	if token != "" {
		hdr["Authorization"] = "Bearer " + token
	}
	return do(t, r.client(), "POST", r.srv.URL+"/control", body, hdr)
}

const stopped = `{"code":"SetSimulatorState","body":"Stopped"}`

func answer(t *testing.T, body string) map[string]string {
	t.Helper()
	var m map[string]string
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("the answer is not a JSON object of strings: %q", body)
	}
	return m
}

func TestControlNeedsItsOwnBearerToken(t *testing.T) {
	r, state := controlRig(t)
	if started, err := r.svc.StartSimulation(2); !started || err != nil {
		t.Fatal(started, err)
	}
	for name, tok := range map[string]string{
		"none":                  "",
		"wrong":                 "wrong-token-wrong-token-wrong-token",
		"the access token":      r.tok,
		"the shutdown token":    r.cfg.ShutdownToken,
		"the same, with a tail": r.cfg.ControlToken + "x",
		"a prefix of it":        r.cfg.ControlToken[:len(r.cfg.ControlToken)-1],
	} {
		res, body := control(t, r, tok, stopped)
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status %d (%s), want 401", name, res.StatusCode, body)
		}
		if res.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("%s: no WWW-Authenticate challenge", name)
		}
	}
	if !r.svc.State().Sim.Running {
		t.Error("a command with a wrong token stopped the simulation")
	}
	if running, _ := state.Running(context.Background()); !running {
		t.Error("a command with a wrong token changed the record")
	}
}

func TestControlIsNotOpenedByTheBrowserSessionAndNeedsNoCSRFHeader(t *testing.T) {
	r, _ := controlRig(t)
	// A signed-in browser, with no bearer, is refused: the route takes only the token.
	c := r.signedIn(t)
	if res, _ := do(t, c, "POST", r.srv.URL+"/control", stopped, post); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a cookie alone: %d, want 401", res.StatusCode)
	}
	// And the token alone, with no cookie and no X-PIMS header, is enough.
	if res, body := control(t, r, r.cfg.ControlToken, stopped); res.StatusCode != http.StatusOK {
		t.Errorf("the token alone: %d %s", res.StatusCode, body)
	}
}

func TestControlStopsTheSimulationByTheSamePathAsTheStopButtonAndASecondStopIsANoop(t *testing.T) {
	r, state := controlRig(t)
	if started, err := r.svc.StartSimulation(2); !started || err != nil {
		t.Fatal(started, err)
	}
	if running, _ := state.Running(context.Background()); !running {
		t.Fatal("the start did not claim")
	}

	res, body := control(t, r, r.cfg.ControlToken, stopped)
	got := answer(t, body)
	if res.StatusCode != http.StatusOK || got["status"] != "applied" || got["message"] == "" {
		t.Fatalf("first stop: %d %s", res.StatusCode, body)
	}
	if r.svc.State().Sim.Running {
		t.Error("the engine is still running")
	}
	if running, _ := state.Running(context.Background()); running {
		t.Error("running=false was not written")
	}

	res, body = control(t, r, r.cfg.ControlToken, stopped)
	if got := answer(t, body); res.StatusCode != http.StatusOK || got["status"] != "noop" || got["message"] == "" {
		t.Fatalf("second stop: %d %s, want 200 noop", res.StatusCode, body)
	}

	// Starting is a person's choice: after the hook stopped it, a person can start it again.
	if started, err := r.svc.StartSimulation(2); !started || err != nil {
		t.Errorf("start after the hook's stop: %v %v", started, err)
	}
}

func TestControlRefusesToStartAnything(t *testing.T) {
	r, _ := controlRig(t)
	for _, b := range []string{"Started", "", "stopped", "Stopped ", "Running", `"Stopped"`, "Stopped\n"} {
		payload, _ := json.Marshal(map[string]string{"code": "SetSimulatorState", "body": b})
		res, body := control(t, r, r.cfg.ControlToken, string(payload))
		if res.StatusCode != http.StatusBadRequest || answer(t, body)["error"] != "invalid_body" {
			t.Errorf("body %q: %d %s, want 400 invalid_body", b, res.StatusCode, body)
		}
	}
	if r.svc.State().Sim.Running {
		t.Error("Started started the simulator")
	}
}

func TestControlAnUnknownCodeIs501(t *testing.T) {
	r, _ := controlRig(t)
	res, body := control(t, r, r.cfg.ControlToken, `{"code":"RebootEverything","body":"now"}`)
	if res.StatusCode != http.StatusNotImplemented || answer(t, body)["error"] != "unknown_command" {
		t.Errorf("%d %s, want 501 unknown_command", res.StatusCode, body)
	}
}

func TestControlRejectsARequestThatIsNotACommand(t *testing.T) {
	r, _ := controlRig(t)
	for name, body := range map[string]string{
		"empty":                           "",
		"not JSON":                        "stop it",
		"a truncated object":              `{"code":"SetSimulatorState"`,
		"an array":                        `["SetSimulatorState","Stopped"]`,
		"a number for a code":             `{"code":7,"body":"Stopped"}`,
		"a number for a body":             `{"code":"SetSimulatorState","body":7}`,
		"no code":                         `{"body":"Stopped"}`,
		"an empty code":                   `{"code":"","body":"Stopped"}`,
		"a code that starts with a digit": `{"code":"1Set","body":"Stopped"}`,
		"a code with a space":             `{"code":"Set Simulator","body":"Stopped"}`,
		"a code of 65 characters":         `{"code":"A` + strings.Repeat("b", 64) + `","body":"Stopped"}`,
		"two objects":                     stopped + stopped,
		"junk after the object":           stopped + "x",
	} {
		res, out := control(t, r, r.cfg.ControlToken, body)
		if res.StatusCode != http.StatusBadRequest || answer(t, out)["error"] != "invalid_request" {
			t.Errorf("%s: %d %s, want 400 invalid_request", name, res.StatusCode, out)
		}
	}
	if r.svc.State().Sim.Running {
		t.Error("a malformed request started something")
	}
}

func TestControlIgnoresFieldsItDoesNotKnow(t *testing.T) {
	// A newer Launchpad may send more than code and body, and an older demo must still understand it.
	r, _ := controlRig(t)
	res, body := control(t, r, r.cfg.ControlToken, `{"code":"SetSimulatorState","body":"Stopped","requestId":"abc","extra":{"a":1}}`)
	if res.StatusCode != http.StatusOK || answer(t, body)["status"] != "noop" {
		t.Errorf("%d %s", res.StatusCode, body)
	}
}

func TestControlReadsAtMostSixteenKiBAndTheBodyFieldAtMostFourKiB(t *testing.T) {
	r, _ := controlRig(t)
	if started, err := r.svc.StartSimulation(2); !started || err != nil {
		t.Fatal(started, err)
	}
	pad := func(n int) string { return strings.Repeat(" ", n) }
	// The whole request is read through a 16 KiB limit, and refused above it before any decoding.
	for name, body := range map[string]string{
		"16 KiB and a byte":       stopped + pad(controlMaxRequest-len(stopped)+1),
		"a large request":         `{"code":"SetSimulatorState","body":"` + strings.Repeat("x", 1<<20) + `"}`,
		"not JSON, and too large": strings.Repeat("x", controlMaxRequest+1),
	} {
		res, out := control(t, r, r.cfg.ControlToken, body)
		if res.StatusCode != http.StatusRequestEntityTooLarge || answer(t, out)["error"] != "too_large" {
			t.Errorf("%s: %d %.80s, want 413 too_large", name, res.StatusCode, out)
		}
	}
	if !r.svc.State().Sim.Running {
		t.Error("an oversized request stopped the simulation")
	}
	// Exactly at the limit is read, and understood.
	if res, out := control(t, r, r.cfg.ControlToken, stopped+pad(controlMaxRequest-len(stopped))); res.StatusCode != http.StatusOK {
		t.Errorf("a request of exactly %d bytes: %d %s", controlMaxRequest, res.StatusCode, out)
	}

	// The body FIELD may be 4096 bytes, and no more, counted in bytes and not characters. The
	// code in these is one the demo does not know, so a body at the limit is 501 and one over it
	// is 400: the cap is the envelope's, whatever the command.
	field := func(body string) string { return `{"code":"SomethingNew","body":` + jsonString(t, body) + `}` }
	for name, c := range map[string]struct {
		body   string
		status int
		err    string
	}{
		"4096 bytes":                    {strings.Repeat("x", controlMaxBody), http.StatusNotImplemented, "unknown_command"},
		"4097 bytes":                    {strings.Repeat("x", controlMaxBody+1), http.StatusBadRequest, "invalid_body"},
		"2048 two-byte characters":      {strings.Repeat("\u00e9", controlMaxBody/2), http.StatusNotImplemented, "unknown_command"},
		"2049 two-byte characters":      {strings.Repeat("\u00e9", controlMaxBody/2+1), http.StatusBadRequest, "invalid_body"},
		"a body that is mostly escapes": {strings.Repeat("\n", controlMaxBody+1), http.StatusBadRequest, "invalid_body"},
	} {
		res, out := control(t, r, r.cfg.ControlToken, field(c.body))
		if res.StatusCode != c.status || answer(t, out)["error"] != c.err {
			t.Errorf("%s: %d %.80s, want %d %s", name, res.StatusCode, out, c.status, c.err)
		}
	}
	// A real command with a body over the cap is refused the same way, and does nothing.
	res, out := control(t, r, r.cfg.ControlToken, `{"code":"SetSimulatorState","body":`+jsonString(t, strings.Repeat("S", controlMaxBody+1))+`}`)
	if res.StatusCode != http.StatusBadRequest || answer(t, out)["error"] != "invalid_body" {
		t.Errorf("SetSimulatorState with a long body: %d %.80s", res.StatusCode, out)
	}
}

func jsonString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Whatever follows the object is refused. A decoder's More() says no to a closing brace or bracket,
// so a check built on it would let these through.
func TestControlRefusesAnythingAfterTheObject(t *testing.T) {
	r, _ := controlRig(t)
	for name, tail := range map[string]string{
		"a closing brace":   "}",
		"a closing bracket": "]",
		"a comma":           ",",
		"a second object":   stopped,
		"text":              " x",
		"a NUL":             "\x00",
		"two braces":        "}}",
	} {
		res, out := control(t, r, r.cfg.ControlToken, stopped+tail)
		if res.StatusCode != http.StatusBadRequest || answer(t, out)["error"] != "invalid_request" {
			t.Errorf("%s: %d %s, want 400 invalid_request", name, res.StatusCode, out)
		}
	}
	// White space after it is not data.
	if res, out := control(t, r, r.cfg.ControlToken, stopped+" \r\n\t\n"); res.StatusCode != http.StatusOK {
		t.Errorf("trailing white space: %d %s", res.StatusCode, out)
	}
}

func TestControlBeforeSetupHasNothingToStop(t *testing.T) {
	r := newRig(t, nil) // setup not started: there is no simulator yet
	res, body := control(t, r, r.cfg.ControlToken, stopped)
	if got := answer(t, body); res.StatusCode != http.StatusOK || got["status"] != "noop" {
		t.Errorf("%d %s, want 200 noop", res.StatusCode, body)
	}
}

func TestControlReports500WhenItTriedAndFailed(t *testing.T) {
	r, state := controlRig(t)
	if started, err := r.svc.StartSimulation(2); !started || err != nil {
		t.Fatal(started, err)
	}
	state.Err = errors.New("dynamodb is down")
	res, body := control(t, r, r.cfg.ControlToken, stopped)
	// Never 502, 503 or 504: Launchpad reads those as "the demo did not answer".
	if res.StatusCode != http.StatusInternalServerError || answer(t, body)["error"] == "" {
		t.Errorf("%d %s, want 500 with an error", res.StatusCode, body)
	}
	if r.svc.State().Sim.Running {
		t.Error("the engine kept running because the table was down: stopping the cost comes first")
	}
}

func TestControlTokenIsNeverEchoed(t *testing.T) {
	r, _ := controlRig(t)
	for _, tok := range []string{r.cfg.ControlToken, "wrong-token-wrong-token-wrong-token"} {
		_, body := control(t, r, tok, `{"code":"Nope","body":"`+r.cfg.ControlToken+`"}`)
		if strings.Contains(body, r.cfg.ControlToken) {
			t.Errorf("the answer repeats the token: %s", body)
		}
	}
}

func TestEveryCommandInTheTableHasAValidCode(t *testing.T) {
	for code := range commands {
		if !controlCode.MatchString(code) {
			t.Errorf("code %q cannot be sent: it does not match the contract's pattern", code)
		}
	}
	if _, ok := commands["SetSimulatorState"]; !ok || len(commands) != 1 {
		t.Errorf("the table has %d entries: today there is exactly SetSimulatorState", len(commands))
	}
}

// slowRig is a service whose database is slow to answer a start's load, for as long as the test says.
func slowRig(t *testing.T) (*rig, *slowLoad, *simstate.Memory) {
	t.Helper()
	slow := &slowLoad{loaded: make(chan struct{}, 4)}
	state := simstate.NewMemory()
	deps := fakeDeps(nil)
	deps.SimState = state
	deps.PrepareDB = func(context.Context, compose.MySQLSecrets) (pipeline.Database, error) {
		return pipeline.Database{Store: slow, Closer: closer{}}, nil
	}
	r := newRigWith(t, deps)
	r.svc.Start(context.Background())
	waitFor(t, "setup", func() bool {
		st := r.svc.State()
		return st.Busy == "" && len(st.Steps) > 0 && st.Steps[len(st.Steps)-1].Status == "done"
	})
	return r, slow, state
}

// slowLoad is a simulator store whose Load waits until its context ends once hang is set.
type slowLoad struct {
	nopStore
	hang   atomic.Bool
	loaded chan struct{}
}

func (s *slowLoad) Load(ctx context.Context, _ time.Time) (sim.Snapshot, error) {
	if s.hang.Load() {
		s.loaded <- struct{}{}
		<-ctx.Done()
		return sim.Snapshot{}, ctx.Err()
	}
	return sim.Snapshot{}, nil
}

// Launchpad gives the hook 10 seconds and would report "unreachable" while a start was still reading the database.
func TestControlStopsASimulationThatIsStillStartingWithinItsDeadline(t *testing.T) {
	r, slow, state := slowRig(t)
	c := r.signedIn(t)
	slow.hang.Store(true)
	started := make(chan int, 1)
	go func() { started <- startStatus(c, r.srv.URL) }()
	<-slow.loaded

	begun := time.Now()
	res, body := control(t, r, r.cfg.ControlToken, stopped)
	if took := time.Since(begun); took > 3*time.Second {
		t.Errorf("the hook took %v while a start was loading: it waited behind it", took)
	}
	if got := answer(t, body); res.StatusCode != http.StatusOK || got["status"] != "applied" {
		t.Errorf("%d %s, want 200 applied: a start in flight is something stopped", res.StatusCode, body)
	}
	select {
	case code := <-started:
		if code != http.StatusConflict {
			t.Errorf("the cancelled start answered %d, want 409", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the start never ended")
	}
	if r.svc.State().Sim.Running {
		t.Error("the engine started after the hook stopped it")
	}
	if running, _ := state.Running(context.Background()); running {
		t.Error("the claim was left held")
	}
	// And the stop button is the same call, so it is as quick.
	slow.hang.Store(true)
	go startStatus(c, r.srv.URL)
	<-slow.loaded
	begun = time.Now()
	if res, _ := do(t, c, "POST", r.srv.URL+"/api/simulation/stop", "", post); res.StatusCode != http.StatusOK || time.Since(begun) > 3*time.Second {
		t.Errorf("the stop button during a slow start: %d after %v", res.StatusCode, time.Since(begun))
	}
}

// startStatus presses Start and says what came back. It is for a goroutine, so it never fails a test.
func startStatus(c *http.Client, base string) int {
	req, err := http.NewRequest("POST", base+"/api/simulation/start", strings.NewReader(`{"rate":2}`))
	if err != nil {
		return 0
	}
	for k, v := range post {
		req.Header.Set(k, v)
	}
	res, err := c.Do(req)
	if err != nil {
		return 0
	}
	defer res.Body.Close()
	return res.StatusCode
}

// gatedRelease is a state store whose record cannot be written until the test lets it, and which
// gives up when its context ends, as the DynamoDB store's calls do.
type gatedRelease struct {
	*simstate.Memory
	gate chan struct{}
}

func (g *gatedRelease) Release(ctx context.Context) error {
	select {
	case <-g.gate:
		return g.Memory.Release(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestControlAnswers500WhenItCannotFinishInTime(t *testing.T) {
	old := controlDeadline
	controlDeadline = 150 * time.Millisecond
	t.Cleanup(func() { controlDeadline = old })

	state := &gatedRelease{Memory: simstate.NewMemory(), gate: make(chan struct{})}
	t.Cleanup(func() { close(state.gate) })
	deps := fakeDeps(nil)
	deps.SimState = state
	r := newRigWith(t, deps)
	r.svc.Start(context.Background())
	waitFor(t, "setup", func() bool {
		st := r.svc.State()
		return st.Busy == "" && len(st.Steps) > 0 && st.Steps[len(st.Steps)-1].Status == "done"
	})

	begun := time.Now()
	res, body := control(t, r, r.cfg.ControlToken, stopped)
	// 500, never 502, 503 or 504: those mean "the demo did not answer", and this one did, in time.
	if res.StatusCode != http.StatusInternalServerError || answer(t, body)["error"] == "" {
		t.Errorf("%d %s, want 500 with an error", res.StatusCode, body)
	}
	if took := time.Since(begun); took > time.Second {
		t.Errorf("the answer took %v with a deadline of %v", took, controlDeadline)
	}
	for _, secret := range awsSecrets {
		if strings.Contains(body, secret) {
			t.Errorf("the answer carries %q: %s", secret, body)
		}
	}
}

func TestTheControlDeadlineIsInsideWhatLaunchpadWaits(t *testing.T) {
	if controlDeadline >= 10*time.Second || controlDeadline < 5*time.Second {
		t.Errorf("controlDeadline = %v: Launchpad waits 10 seconds, so the demo must answer a little before that", controlDeadline)
	}
}
