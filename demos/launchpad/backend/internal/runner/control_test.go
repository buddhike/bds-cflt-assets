package runner_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"launchpad/internal/control"
	"launchpad/internal/runner"
	"launchpad/internal/runs"
)

var stop = control.Command{Code: "SetSimulatorState", Body: "Stopped"}

// controlledDemo stands in for a demo's control route. It records each request, and answers by calling reply.
type controlledDemo struct {
	*httptest.Server
	mu    sync.Mutex
	got   []recorded
	reply func(w http.ResponseWriter, r *http.Request)
}

type recorded struct {
	Method, Path, Auth, ContentType string
	Body                            string
}

func (f *fixture) controlledDemo(t *testing.T, reply func(w http.ResponseWriter, r *http.Request)) *controlledDemo {
	t.Helper()
	d := &controlledDemo{reply: reply}
	d.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		d.got = append(d.got, recorded{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(body)})
		d.mu.Unlock()
		d.reply(w, r)
	}))
	t.Cleanup(d.Close)
	f.runner.HTTP = d.Client()
	return d
}

func (d *controlledDemo) requests() []recorded {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]recorded(nil), d.got...)
}

func answer(status int, body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// running launches the ctl demo with a hook that points at url, so it has a stored hook and is running.
func (f *fixture) runningWithHook(t *testing.T, url string) {
	t.Helper()
	f.setControl(controlJSON(url, controlToken), "")
	f.launchAndRun(t, "ctl")
}

func (f *fixture) send(t *testing.T, demo string, cmd control.Command) control.Reply {
	t.Helper()
	reply, err := f.runner.Control(ctx, runner.Event{DemoID: demo, Control: &cmd})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestACommandIsPostedToTheHookWithTheBearerTokenAndTheDemosAnswerIsReturned(t *testing.T) {
	f := newFixture(t)
	d := f.controlledDemo(t, answer(200, `{"status":"applied","message":"Stopped 2 simulations"}`))
	f.runningWithHook(t, d.URL+"/control")

	reply := f.send(t, "ctl", stop)
	if reply.Outcome != "done" || reply.Status != "applied" || reply.Message != "Stopped 2 simulations" {
		t.Fatalf("reply %+v", reply)
	}
	reqs := d.requests()
	if len(reqs) != 1 {
		t.Fatalf("%d requests", len(reqs))
	}
	r := reqs[0]
	if r.Method != "POST" || r.Path != "/control" || r.Auth != "Bearer "+controlToken || r.ContentType != "application/json" {
		t.Errorf("request %+v", r)
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(r.Body), &body); err != nil || !reflect.DeepEqual(body, map[string]string{"code": "SetSimulatorState", "body": "Stopped"}) {
		t.Errorf("body %q, %v", r.Body, err)
	}
	// What a demo reads is one small object, with the two fields and nothing else, far inside its limits of 4096
	// bytes for the body field and 16 KiB for the request.
	if r.Body != `{"code":"SetSimulatorState","body":"Stopped"}` || len(r.Body) > 16*1024 || len(body["body"]) > control.MaxBodyBytes {
		t.Errorf("the request is %q", r.Body)
	}
}

func TestANoopFromTheDemoIsPassedOn(t *testing.T) {
	f := newFixture(t)
	d := f.controlledDemo(t, answer(200, `{"status":"noop","message":"Nothing was running"}`))
	f.runningWithHook(t, d.URL+"/control")
	if reply := f.send(t, "ctl", stop); reply.Outcome != "done" || reply.Status != "noop" {
		t.Fatalf("reply %+v", reply)
	}
	// Sending the same command twice is safe.
	if reply := f.send(t, "ctl", stop); reply.Outcome != "done" {
		t.Fatalf("reply %+v", reply)
	}
}

func TestOnlyTheStopCommandIsEverSentToADemo(t *testing.T) {
	f := newFixture(t)
	d := f.controlledDemo(t, answer(200, `{"status":"applied","message":"x"}`))
	f.runningWithHook(t, d.URL+"/control")
	for _, cmd := range []control.Command{
		{Code: "SetSimulatorState", Body: "Started"},
		{Code: "SetSimulatorState", Body: ""},
		{Code: "Reboot", Body: "Stopped"},
		{Code: "", Body: ""},
		{Code: "SetSimulatorState", Body: `{"x":1}`},
	} {
		if reply := f.send(t, "ctl", cmd); reply.Outcome != "invalid_command" {
			t.Errorf("%+v: reply %+v", cmd, reply)
		}
	}
	if n := len(d.requests()); n != 0 {
		t.Fatalf("%d requests reached the demo", n)
	}
}

func TestACommandForAnInstanceThatIsNotDeployedOrHasNoHookNeverReachesADemo(t *testing.T) {
	f := newFixture(t)
	d := f.controlledDemo(t, answer(200, `{"status":"applied","message":"x"}`))
	if reply := f.send(t, "ctl", stop); reply.Outcome != "not_deployed" {
		t.Fatalf("not deployed: %+v", reply)
	}
	if reply, err := f.runner.Control(ctx, runner.Event{DemoID: "ctl", Instance: "Not Valid!", Control: &stop}); err != nil || reply.Outcome != "not_deployed" {
		t.Fatalf("an instance id that cannot exist: %+v, %v", reply, err)
	}
	f.launchAndRun(t, "plain") // no hook: launched by a release before the control hook
	if reply := f.send(t, "plain", stop); reply.Outcome != "no_hook" {
		t.Fatalf("no hook: %+v", reply)
	}
	if n := len(d.requests()); n != 0 {
		t.Fatalf("%d requests", n)
	}
}

func TestACommandIsRefusedWhileARunIsInFlightAndNeverChangesTheStatus(t *testing.T) {
	f := newFixture(t)
	d := f.controlledDemo(t, answer(200, `{"status":"applied","message":"x"}`))
	f.runningWithHook(t, d.URL+"/control")

	// Every status that is not running or update_failed.
	for _, status := range []string{runs.Launching, runs.Updating, runs.TearingDown, runs.LaunchFailed, runs.TeardownFailed} {
		if _, err := f.Table.Update(ctx, "DEMO#ctl", "STATE", dbSet("status", status), nil); err != nil {
			t.Fatal(err)
		}
		before := f.state("ctl")
		if reply := f.send(t, "ctl", stop); reply.Outcome != "not_controllable" {
			t.Errorf("%s: reply %+v", status, reply)
		}
		if after := f.state("ctl"); !reflect.DeepEqual(before, after) {
			t.Errorf("%s: the state changed:\n%+v\n%+v", status, before, after)
		}
	}
	if n := len(d.requests()); n != 0 {
		t.Fatalf("%d requests reached the demo while a run was in flight", n)
	}

	// An update that is really requested puts the instance in updating, and the command is refused.
	if _, err := f.Table.Update(ctx, "DEMO#ctl", "STATE", dbSet("status", runs.Running), nil); err != nil {
		t.Fatal(err)
	}
	f.pushChange(t, "ctl", "# new\n"+strings.Replace(controlTFSource, "x", "y", 0))
	if _, err := runs.RequestUpdate(ctx, f.Services, runs.DefaultOf("ctl"), ann); err != nil {
		t.Fatal(err)
	}
	if got := f.state("ctl").Status; got != runs.Updating {
		t.Fatalf("status %s", got)
	}
	if reply := f.send(t, "ctl", stop); reply.Outcome != "not_controllable" {
		t.Fatalf("during an update: %+v", reply)
	}
}

const controlTFSource = "variable \"aws_region\" { type = string }\nvariable \"launchpad_tags\" { type = map(string) }\noutput \"launchpad_url\" { value = \"x\" }\n"

func TestAFailedUpdateStillTakesACommand(t *testing.T) {
	f := newFixture(t)
	d := f.controlledDemo(t, answer(200, `{"status":"applied","message":"stopped"}`))
	f.runningWithHook(t, d.URL+"/control")
	if _, err := f.Table.Update(ctx, "DEMO#ctl", "STATE", dbSet("status", runs.UpdateFailed), nil); err != nil {
		t.Fatal(err)
	}
	if reply := f.send(t, "ctl", stop); reply.Outcome != "done" {
		t.Fatalf("reply %+v", reply)
	}
}

func TestEachAnswerOfADemoIsReportedAsTheDesignSays(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		outcome string
		message string
	}{
		{"applied", 200, `{"status":"applied","message":"ok"}`, "done", "ok"},
		{"a 200 with a status it does not know", 200, `{"status":"maybe","message":"ok"}`, "rejected", ""},
		{"a 200 that is not JSON", 200, `<html>`, "rejected", ""},
		{"a 200 with no body", 200, ``, "rejected", ""},
		{"a 501 unknown_command", 501, `{"error":"unknown_command"}`, "not_supported", ""},
		{"a 500 with an error", 500, `{"error":"the engine did not stop"}`, "demo_failed", "the engine did not stop"},
		{"a 500 with a long error", 500, `{"error":"` + strings.Repeat("e", 500) + `"}`, "demo_failed", strings.Repeat("e", 200)},
		{"a 500 with nothing", 500, ``, "demo_failed", ""},
		{"a 400 invalid_body", 400, `{"error":"invalid_body"}`, "rejected", ""},
		{"a 401", 401, ``, "rejected", ""},
		{"a 404", 404, ``, "rejected", ""},
		{"a 413", 413, ``, "rejected", ""},
		{"a 502", 502, ``, "unreachable", ""},
		{"a 503", 503, ``, "unreachable", ""},
		{"a 504", 504, ``, "unreachable", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			d := f.controlledDemo(t, answer(c.status, c.body))
			f.runningWithHook(t, d.URL+"/control")
			reply := f.send(t, "ctl", stop)
			if reply.Outcome != c.outcome || reply.Message != c.message {
				t.Fatalf("reply %+v", reply)
			}
			if n := len(d.requests()); n != 1 {
				t.Fatalf("%d requests: a command is not retried", n)
			}
		})
	}
}

func TestADemoThatDoesNotAnswerInTimeOrAtAllIsUnreachable(t *testing.T) {
	f := newFixture(t)
	release := make(chan struct{})
	d := f.controlledDemo(t, func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
	})
	defer close(release)
	f.runningWithHook(t, d.URL+"/control")
	f.runner.ControlTimeout = 100 * time.Millisecond
	began := time.Now()
	if reply := f.send(t, "ctl", stop); reply.Outcome != "unreachable" {
		t.Fatalf("a slow demo: %+v", reply)
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("took %s with a 100ms limit", took)
	}

	f2 := newFixture(t)
	gone := f2.controlledDemo(t, answer(200, `{"status":"applied","message":"x"}`))
	url := gone.URL + "/control"
	f2.runningWithHook(t, url)
	gone.Close() // nobody is listening any more
	if reply := f2.send(t, "ctl", stop); reply.Outcome != "unreachable" {
		t.Fatalf("a demo that is gone: %+v", reply)
	}
}

func TestTheDefaultControlTimeoutIsTenSeconds(t *testing.T) {
	if runner.DefaultControlTimeout != 10*time.Second {
		t.Fatalf("the default is %s", runner.DefaultControlTimeout)
	}
	if f := newFixture(t); f.runner.ControlTimeout != 0 {
		t.Fatalf("New sets %s: zero means the default", f.runner.ControlTimeout)
	}
}

func TestAHookThatRedirectsIsNotFollowedAndTheTokenGoesNowhereElse(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			f := newFixture(t)
			// Both servers use the test certificate, which the runner's client trusts, so a redirect that was
			// followed would arrive at the second one and show in its requests.
			other := f.controlledDemo(t, answer(200, `{"status":"applied","message":"x"}`))
			otherURL := other.URL + "/elsewhere"
			first := f.controlledDemo(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", otherURL)
				w.WriteHeader(status)
			})
			f.runningWithHook(t, first.URL+"/control")
			reply := f.send(t, "ctl", stop)
			if reply.Outcome != "rejected" {
				t.Errorf("reply %+v", reply)
			}
			if n := len(first.requests()); n != 1 {
				t.Errorf("%d requests to the hook", n)
			}
			if n := len(other.requests()); n != 0 {
				t.Fatalf("the redirect was followed, and the token went to the other address (%d requests)", n)
			}
		})
	}
}

func TestAPlainHTTPHookIsRefusedAtSendTimeToo(t *testing.T) {
	f := newFixture(t)
	// A hook that somehow got stored with an http address: put it there as the runner would have encrypted it.
	d := f.controlledDemo(t, answer(200, `{"status":"applied","message":"x"}`))
	f.runningWithHook(t, d.URL+"/control")
	plain := strings.Replace(d.URL, "https://", "http://", 1) + "/control"
	f.storeHook(t, "ctl", controlJSON(plain, controlToken))
	reply := f.send(t, "ctl", stop)
	if reply.Outcome != "could_not_be_sent" {
		t.Fatalf("reply %+v", reply)
	}
	if n := len(d.requests()); n != 0 {
		t.Fatalf("the token was sent to a plain HTTP address: %d requests", n)
	}
}

func TestAHookCopiedFromAnotherInstanceDoesNotDecryptAndIsNeverSent(t *testing.T) {
	f := newFixture(t)
	d := f.controlledDemo(t, answer(200, `{"status":"applied","message":"x"}`))
	f.runningWithHook(t, d.URL+"/control")
	stolen := f.cipherOf(t, "ctl")
	f.setControl("", "")
	f.launchAndRun(t, "both") // another demo, with no hook
	if _, err := f.Table.Update(ctx, "DEMO#both", "STATE", dbSet("controlCipher", stolen), nil); err != nil {
		t.Fatal(err)
	}
	if reply := f.send(t, "both", stop); reply.Outcome != "could_not_be_sent" {
		t.Fatalf("reply %+v", reply)
	}
	if n := len(d.requests()); n != 0 {
		t.Fatalf("%d requests: a hook copied to another instance was used", n)
	}
}

func TestTheTokenAndTheAddressAreInNoLogAndNoReplyWhateverTheDemoSays(t *testing.T) {
	cases := map[string]func(w http.ResponseWriter, r *http.Request){
		"it quotes the token in an error":   answer(500, `{"error":"bad token `+controlToken+` for the engine"}`),
		"it quotes the token in a message":  answer(200, `{"status":"applied","message":"token `+controlToken+` accepted"}`),
		"it answers with the token as text": answer(401, controlToken),
		"it answers 400 with the token":     answer(400, `{"error":"`+controlToken+`"}`),
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			d := f.controlledDemo(t, reply)
			f.runningWithHook(t, d.URL+"/control")
			got := f.send(t, "ctl", stop)
			encoded, _ := json.Marshal(got)
			if strings.Contains(string(encoded), controlToken) {
				t.Fatalf("the token is in the reply: %s", encoded)
			}
			if err := got.Err(); err != nil && strings.Contains(err.Error(), controlToken) {
				t.Fatalf("the token is in the answer: %v", err)
			}
			if strings.Contains(f.Logs(), controlToken) || strings.Contains(f.Logs(), d.URL) {
				t.Fatalf("the token or the address is in the log: %s", f.Logs())
			}
		})
	}
}

func TestADemoCannotPutALineBreakInTheMessageTheAdminReads(t *testing.T) {
	f := newFixture(t)
	d := f.controlledDemo(t, answer(500, `{"error":"line one\nline two\u001b[31m red"}`))
	f.runningWithHook(t, d.URL+"/control")
	got := f.send(t, "ctl", stop)
	if strings.ContainsAny(got.Message, "\n\r\x1b") {
		t.Fatalf("message %q", got.Message)
	}
}

func TestControlTouchesNothingInTheTable(t *testing.T) {
	f := newFixture(t)
	d := f.controlledDemo(t, answer(200, `{"status":"applied","message":"x"}`))
	f.runningWithHook(t, d.URL+"/control")
	rec := &recordingDB{DB: f.Table}
	f.DB = rec
	f.send(t, "ctl", stop)
	f.send(t, "ctl", control.Command{Code: "Nope", Body: ""})
	if len(rec.updates) != 0 {
		t.Fatalf("the table was written: %+v", rec.updates)
	}
}

func TestHandleSendsAControlEventToControlAndAnythingElseToARun(t *testing.T) {
	f := newFixture(t)
	d := f.controlledDemo(t, answer(200, `{"status":"applied","message":"stopped"}`))
	f.runningWithHook(t, d.URL+"/control")
	resp, err := f.runner.Handle(ctx, runner.Event{DemoID: "ctl", Control: &stop}, func() time.Duration { return 0 })
	if err != nil || resp.Result != "control" || resp.Control == nil || resp.Control.Outcome != "done" {
		t.Fatalf("%+v, %v", resp, err)
	}
	encoded, _ := json.Marshal(resp)
	if !strings.Contains(string(encoded), `"control":{"outcome":"done"`) || strings.Contains(string(encoded), controlToken) {
		t.Fatalf("response %s", encoded)
	}
	// An event with no control is a slice of a run, as before.
	ev := f.launch(t, "plain")
	if resp, err := f.runner.Handle(ctx, ev, func() time.Duration { return bigRun }); err != nil || resp.Result != "running" || resp.Control != nil {
		t.Fatalf("%+v, %v", resp, err)
	}
}

func TestAnInstanceOtherThanTheDefaultGetsItsOwnHookAndItsOwnCommands(t *testing.T) {
	f := newFixture(t)
	d1 := f.controlledDemo(t, answer(200, `{"status":"applied","message":"default"}`))
	f.runningWithHook(t, d1.URL+"/control")
	d2 := f.controlledDemo(t, answer(200, `{"status":"applied","message":"second"}`))
	f.setControl(controlJSON(d2.URL+"/control", "tok-second-0123456789abcdef"), "")
	ev := f.launchInstance(t, "ctl")
	f.run(t, ev, bigRun)

	reply, err := f.runner.Control(ctx, runner.Event{DemoID: "ctl", Instance: ev.Instance, Control: &stop})
	if err != nil || reply.Message != "second" {
		t.Fatalf("%+v, %v", reply, err)
	}
	if n := len(d2.requests()); n < 1 || d2.requests()[0].Auth != "Bearer tok-second-0123456789abcdef" {
		t.Fatalf("second demo requests %+v", d2.requests())
	}
}
