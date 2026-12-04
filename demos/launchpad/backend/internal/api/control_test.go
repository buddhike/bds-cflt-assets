package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/kms"

	"launchpad/internal/runner"
	"launchpad/internal/runs"
	"launchpad/internal/services"
	"launchpad/internal/testenv"
)

const hookToken = "tok-control-0123456789abcdef"

var stopBody = map[string]string{"code": "SetSimulatorState", "body": "Stopped"}

// demo stands in for a running demo's control route.
type demo struct {
	*httptest.Server
	mu   sync.Mutex
	hits []string // the body of each request
	auth []string
	// reply answers a request.
	reply func(w http.ResponseWriter, r *http.Request)
}

func (a *app) demo(reply func(w http.ResponseWriter, r *http.Request)) *demo {
	a.t.Helper()
	d := &demo{reply: reply}
	d.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		d.hits = append(d.hits, string(body))
		d.auth = append(d.auth, r.Header.Get("Authorization"))
		d.mu.Unlock()
		d.reply(w, r)
	}))
	a.t.Cleanup(d.Close)
	return d
}

func (d *demo) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.hits)
}

func answer(status int, body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// withRunner makes the synchronous invoke of the API call a real runner, as Lambda would, which reaches the demo.
func (a *app) withRunner(d *demo) *runner.Runner {
	a.t.Helper()
	r := runner.New(a.Services, a.t.TempDir())
	if d != nil {
		r.HTTP = d.Client()
	}
	a.Lambda.Sync = func(ctx context.Context, _ string, payload []byte) ([]byte, error) {
		var ev runner.Event
		if err := json.Unmarshal(payload, &ev); err != nil {
			return nil, err
		}
		resp, err := r.Handle(ctx, ev, func() time.Duration { return 0 })
		if err != nil {
			return nil, services.ErrFunction
		}
		return json.Marshal(resp)
	}
	return r
}

// controlled deploys the plain demo, running, with a hook stored as the runner would have stored it: for the instance
// it has, whose id is generated unless it is the default.
func (a *app) controlled(instance, hookURL string) runs.Target {
	a.t.Helper()
	if instance == "" {
		instance = runs.Default
	}
	target := a.deployed(instance, runs.Running, "https://x.example/", nil)
	hook, _ := json.Marshal(map[string]string{"url": hookURL, "token": hookToken})
	enc, err := a.KMS.Encrypt(ctx, &kms.EncryptInput{
		KeyId: &a.Settings.KMSKeyID, Plaintext: hook,
		EncryptionContext: map[string]string{"launchpad:demo": "plain", "launchpad:instance": target.ID()},
	})
	if err != nil {
		a.t.Fatal(err)
	}
	if _, err := a.Table.Update(ctx, "DEMO#plain", targetSK(target), dbSet("controlCipher", enc.CiphertextBlob), nil); err != nil {
		a.t.Fatal(err)
	}
	return target
}

func targetSK(t runs.Target) string {
	if t.IsDefault() {
		return "STATE"
	}
	return "STATE#" + t.Instance
}

func controlPath(instance string) string { return "/demos/plain/instances/" + instance + "/control" }

func TestTheAdminStopsSimulationsAndTheDemosAnswerIsReturned(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	d := a.demo(answer(200, `{"status":"applied","message":"Stopped 2 simulations"}`))
	a.withRunner(d)
	a.controlled("", d.URL+"/control")

	view := a.call("GET", "/demos/plain", nil, admin).body["state"].(map[string]any)
	if view["canControl"] != true {
		t.Fatalf("canControl %v", view)
	}
	r := a.call("POST", controlPath("default"), stopBody, admin)
	if r.Status != 200 || r.body["status"] != "applied" || r.body["message"] != "Stopped 2 simulations" || len(r.body) != 2 {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if d.count() != 1 || d.auth[0] != "Bearer "+hookToken {
		t.Fatalf("%d requests, auth %v", d.count(), d.auth)
	}
	if !strings.Contains(a.Emitted(), `"ControlSent":1`) || strings.Contains(a.Emitted(), "ControlFailed") {
		t.Fatalf("metrics %s", a.Emitted())
	}
	// The call was synchronous.
	if calls := a.Lambda.SyncCalls(); len(calls) != 1 || calls[0].Function != "launchpad-runner" {
		t.Fatalf("sync calls %+v", calls)
	}
}

func TestAnInstanceThatIsNotTheDefaultTakesACommandToo(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	d := a.demo(answer(200, `{"status":"noop","message":"Nothing was running"}`))
	a.withRunner(d)
	second := a.controlled("a1b2c3", d.URL+"/control")
	r := a.call("POST", controlPath(second.Instance), stopBody, admin)
	if r.Status != 200 || r.body["status"] != "noop" || r.body["message"] != "Nothing was running" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
}

func TestOnlyTheStopCommandIsAcceptedAndNothingElseReachesTheRunner(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	d := a.demo(answer(200, `{"status":"applied","message":"x"}`))
	a.withRunner(d)
	a.controlled("", d.URL+"/control")
	for name, body := range map[string]any{
		"Started":          map[string]any{"code": "SetSimulatorState", "body": "Started"},
		"another code":     map[string]any{"code": "Reboot", "body": "Stopped"},
		"no body":          map[string]any{"code": "SetSimulatorState"},
		"an empty body":    map[string]any{"code": "SetSimulatorState", "body": ""},
		"no code":          map[string]any{"body": "Stopped"},
		"a body in JSON":   map[string]any{"code": "SetSimulatorState", "body": `{"state":"Stopped"}`},
		"a number as code": map[string]any{"code": 5, "body": "Stopped"},
		"an object body":   map[string]any{"code": "SetSimulatorState", "body": map[string]any{"a": 1}},
		"a lower case":     map[string]any{"code": "SetSimulatorState", "body": "stopped"},
		"nothing":          map[string]any{},
	} {
		r := a.call("POST", controlPath("default"), body, admin)
		if r.Status != 400 || errorCode(r) != "invalid_command" {
			t.Errorf("%s: %d %v", name, r.Status, r.body)
		}
	}
	if n := len(a.Lambda.SyncCalls()) + d.count(); n != 0 {
		t.Fatalf("%d calls got past the check", n)
	}
	if strings.Contains(a.Emitted(), "ControlSent") {
		t.Fatal("a refused command was counted as sent")
	}
}

func TestACommandNeedsTheAdminAndTheCSRFHeader(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	user := a.userToken(ana)
	d := a.demo(answer(200, `{"status":"applied","message":"x"}`))
	a.withRunner(d)
	a.controlled("", d.URL+"/control")
	if r := a.call("POST", controlPath("default"), stopBody, user); r.Status != 403 || errorCode(r) != "forbidden" {
		t.Fatalf("a user: %d %v", r.Status, r.body)
	}
	if r := a.call("POST", controlPath("default"), stopBody, ""); r.Status != 401 {
		t.Fatalf("no session: %d", r.Status)
	}
	if r := a.call("POST", controlPath("default"), stopBody, admin, "x-launchpad", "0"); r.Status != 403 {
		t.Fatalf("no CSRF header: %d", r.Status)
	}
	if d.count() != 0 {
		t.Fatalf("%d requests reached the demo", d.count())
	}
	// A user is also told they cannot, on the state.
	if view := a.call("GET", "/demos/plain", nil, user).body["state"].(map[string]any); view["canControl"] != false {
		t.Fatalf("canControl for a user: %v", view)
	}
}

func TestEachRefusalOfTheInstanceIsTheDesignsAnswerAndTheRunnerIsNotCalledForThem(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	d := a.demo(answer(200, `{"status":"applied","message":"x"}`))
	a.withRunner(d)

	if r := a.call("POST", controlPath("default"), stopBody, admin); r.Status != 404 {
		t.Fatalf("not deployed: %d %v", r.Status, r.body)
	}
	if r := a.call("POST", controlPath("NOT-VALID"), stopBody, admin); r.Status != 404 {
		t.Fatalf("an instance id that cannot exist: %d", r.Status)
	}
	a.deployed("default", runs.Running, "https://x.example/", nil) // launched before the hook
	if r := a.call("POST", controlPath("default"), stopBody, admin); r.Status != 409 || errorCode(r) != "control_not_supported" {
		t.Fatalf("no hook: %d %v", r.Status, r.body)
	}
	for _, status := range []string{runs.Launching, runs.Updating, runs.TearingDown, runs.LaunchFailed, runs.TeardownFailed} {
		if _, err := a.Table.Update(ctx, "DEMO#plain", "STATE", dbSet("status", status), nil); err != nil {
			t.Fatal(err)
		}
		r := a.call("POST", controlPath("default"), stopBody, admin)
		if r.Status != 409 || errorCode(r) != "not_controllable" {
			t.Errorf("%s: %d %v", status, r.Status, r.body)
		}
	}
	if n := len(a.Lambda.SyncCalls()) + d.count(); n != 0 {
		t.Fatalf("%d calls to the runner or the demo", n)
	}
	if !strings.Contains(a.Emitted(), `"ControlFailed":1`) {
		t.Fatalf("metrics %s", a.Emitted())
	}
}

func TestAControlCommandIsRefusedWhileARunIsInFlight(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	d := a.demo(answer(200, `{"status":"applied","message":"x"}`))
	a.withRunner(d)
	target := a.controlled("", d.URL+"/control")
	// The runner is asked to look again, as it would be if the status changed after the API read it.
	if _, err := a.Table.Update(ctx, "DEMO#plain", "STATE", dbSet("status", runs.Updating), nil); err != nil {
		t.Fatal(err)
	}
	_ = target
	r := a.call("POST", controlPath("default"), stopBody, admin)
	if r.Status != 409 || errorCode(r) != "not_controllable" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if d.count() != 0 {
		t.Fatal("the demo was called during a run")
	}
	// canControl is false while it is in flight, and true again when it is over.
	if view := a.call("GET", "/demos/plain", nil, admin).body["state"].(map[string]any); view["canControl"] != false {
		t.Fatalf("canControl during an update: %v", view)
	}
	if _, err := a.Table.Update(ctx, "DEMO#plain", "STATE", dbSet("status", runs.UpdateFailed), nil); err != nil {
		t.Fatal(err)
	}
	if view := a.call("GET", "/demos/plain", nil, admin).body["state"].(map[string]any); view["canControl"] != true {
		t.Fatalf("canControl after a failed update: %v", view)
	}
	if r := a.call("POST", controlPath("default"), stopBody, admin); r.Status != 200 {
		t.Fatalf("%d %v", r.Status, r.body)
	}
}

func TestADemosAnswersMapToTheDesignsStatusesAndCodes(t *testing.T) {
	cases := []struct {
		name   string
		reply  func(http.ResponseWriter, *http.Request)
		status int
		code   string
	}{
		{"a 501", answer(501, `{"error":"unknown_command"}`), 409, "control_not_supported"},
		{"a 500", answer(500, `{"error":"the engine did not stop"}`), 502, "control_failed"},
		{"a 400", answer(400, `{"error":"invalid_body"}`), 502, "control_failed"},
		{"a 401", answer(401, ``), 502, "control_failed"},
		{"a redirect", answer(307, ``), 502, "control_failed"},
		{"a 404", answer(404, ``), 502, "control_failed"},
		{"a 200 that is nonsense", answer(200, `<html>`), 502, "control_failed"},
		{"a 502", answer(502, ``), 502, "control_unreachable"},
		{"a 503", answer(503, ``), 502, "control_unreachable"},
		{"a 504", answer(504, ``), 502, "control_unreachable"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newApp(t)
			admin := a.token()
			d := a.demo(c.reply)
			a.withRunner(d)
			a.controlled("", d.URL+"/control")
			r := a.call("POST", controlPath("default"), stopBody, admin)
			if r.Status != c.status || errorCode(r) != c.code {
				t.Fatalf("%d %v", r.Status, r.body)
			}
			if !strings.Contains(a.Emitted(), `"ControlFailed":1`) {
				t.Errorf("metrics %s", a.Emitted())
			}
		})
	}
}

func TestADemoThatIsGoneOrSlowIsControlUnreachable(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	d := a.demo(answer(200, `{"status":"applied","message":"x"}`))
	url := d.URL + "/control"
	a.withRunner(d)
	a.controlled("", url)
	d.Close()
	if r := a.call("POST", controlPath("default"), stopBody, admin); r.Status != 502 || errorCode(r) != "control_unreachable" {
		t.Fatalf("a demo that is gone: %d %v", r.Status, r.body)
	}

	// The runner does not answer within the budget.
	b := newApp(t)
	bAdmin := b.token()
	b.controlled("", "https://demo.example/control")
	b.Lambda.SyncErr = context.DeadlineExceeded
	if r := b.call("POST", controlPath("default"), stopBody, bAdmin); r.Status != 502 || errorCode(r) != "control_unreachable" {
		t.Fatalf("no reply from the runner in time: %d %v", r.Status, r.body)
	}
	// The runner fails.
	b.Lambda.SyncErr = nil
	b.Lambda.Sync = func(context.Context, string, []byte) ([]byte, error) { return nil, services.ErrFunction }
	if r := b.call("POST", controlPath("default"), stopBody, bAdmin); r.Status != 502 || errorCode(r) != "control_failed" {
		t.Fatalf("a runner that fails: %d %v", r.Status, r.body)
	}
	b.Lambda.Sync = func(context.Context, string, []byte) ([]byte, error) { return nil, errors.New("x") }
	if r := b.call("POST", controlPath("default"), stopBody, bAdmin); r.Status != 502 {
		t.Fatalf("%d %v", r.Status, r.body)
	}
}

func TestTheDemosErrorIsPassedOnCutToTwoHundredCharacters(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	d := a.demo(answer(500, `{"error":"`+strings.Repeat("e", 500)+`"}`))
	a.withRunner(d)
	a.controlled("", d.URL+"/control")
	r := a.call("POST", controlPath("default"), stopBody, admin)
	msg, _ := r.body["error"].(map[string]any)["message"].(string)
	if r.Status != 502 || !strings.Contains(msg, strings.Repeat("e", 200)) || strings.Contains(msg, strings.Repeat("e", 201)) {
		t.Fatalf("%d, %d characters: %q", r.Status, len(msg), msg)
	}
}

func TestTheTokenAndTheHooksAddressAreInNoAnswerAndNoLog(t *testing.T) {
	cases := map[string]func(http.ResponseWriter, *http.Request){
		"a demo that quotes the token in its error":   answer(500, `{"error":"bad token `+hookToken+`"}`),
		"a demo that quotes the token in its message": answer(200, `{"status":"applied","message":"`+hookToken+`"}`),
		"a demo that answers 400 with the token":      answer(400, hookToken),
		"a demo that succeeds":                        answer(200, `{"status":"applied","message":"ok"}`),
	}
	for name, handler := range cases {
		t.Run(name, func(t *testing.T) {
			a := newApp(t)
			admin := a.token()
			d := a.demo(handler)
			a.withRunner(d)
			a.controlled("", d.URL+"/control")
			r := a.call("POST", controlPath("default"), stopBody, admin)
			encoded, _ := json.Marshal(r.Response.Body)
			if strings.Contains(string(encoded), hookToken) || strings.Contains(string(encoded), d.URL) {
				t.Fatalf("the answer holds the token or the address: %s", encoded)
			}
			for _, text := range []string{a.Logs(), a.Emitted()} {
				if strings.Contains(text, hookToken) || strings.Contains(text, d.URL) {
					t.Fatalf("the token or the address is in the logs or metrics: %s", text)
				}
			}
			// And no read of the demo, or the list, ever shows the stored hook.
			for _, path := range []string{"/demos", "/demos/plain", "/demos/plain/instances/default"} {
				view, _ := json.Marshal(a.call("GET", path, nil, admin).body)
				if strings.Contains(string(view), hookToken) || strings.Contains(string(view), "controlCipher") || strings.Contains(string(view), "/control") {
					t.Fatalf("%s shows the hook: %s", path, view)
				}
			}
		})
	}
}

func TestAHookStoredForAnotherInstanceDoesNotWorkForThisOne(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	d := a.demo(answer(200, `{"status":"applied","message":"x"}`))
	a.withRunner(d)
	first := a.controlled("", d.URL+"/control")
	// Copy the first instance's stored hook onto a second instance.
	stolen, _ := runs.GetRaw(ctx, a.Services, first)
	second := a.deployed("a1b2c3", runs.Running, "https://y.example/", &runs.ApplyResult{ControlCipher: stolen.ControlCipher})
	r := a.call("POST", controlPath(second.Instance), stopBody, admin)
	if r.Status != 502 || errorCode(r) != "control_failed" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if d.count() != 0 {
		t.Fatal("a hook copied to another instance was used")
	}
}

func TestAnInstanceListedBeforeTheHookHasCanControlFalseAndAnUpdatedOneHasItTrue(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	a.deployed("default", runs.Running, "https://x.example/", nil)
	hooked := a.controlled("a1b2c3", "https://demo.example/control")
	list := a.call("GET", "/demos", nil, admin).body["demos"].([]any)
	var plain map[string]any
	for _, d := range list {
		if d.(map[string]any)["id"] == "plain" {
			plain = d.(map[string]any)
		}
	}
	flags := map[string]any{}
	for _, inst := range plain["instances"].([]any) {
		m := inst.(map[string]any)
		flags[m["instance"].(string)] = m["canControl"]
	}
	if flags["default"] != false || flags[hooked.Instance] != true {
		t.Fatalf("flags %v", flags)
	}
}

var _ = testenv.OwnerEmail

func TestACommandBodyOverTheLimitsIsRefusedBeforeItGoesAnywhere(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	d := a.demo(answer(200, `{"status":"applied","message":"x"}`))
	a.withRunner(d)
	a.controlled("", d.URL+"/control")
	// Over the 4096 bytes that a demo accepts for a body, and under the API's own limit: not the command.
	r := a.call("POST", controlPath("default"), map[string]string{"code": "SetSimulatorState", "body": "Stopped" + strings.Repeat(" ", 5000)}, admin)
	if r.Status != 400 || errorCode(r) != "invalid_command" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	// Over the API's limit for any request.
	r = a.call("POST", controlPath("default"), map[string]string{"code": "SetSimulatorState", "body": strings.Repeat("x", 20000)}, admin)
	if r.Status != 413 {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if n := len(a.Lambda.SyncCalls()) + d.count(); n != 0 {
		t.Fatalf("%d calls got past", n)
	}
}
