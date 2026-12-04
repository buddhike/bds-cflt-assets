package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// logBuffer collects what the service logs.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// recordLogs makes the service log into a buffer. Call it before Start.
func recordLogs(svc *Service) *logBuffer {
	l := &logBuffer{}
	svc.log = slog.New(slog.NewTextHandler(l, nil))
	return l
}

// control posts to /control. It sends no cookie and no CSRF header: the route takes only the
// bearer token.
func control(t *testing.T, ts *httptest.Server, auth, body string) (*http.Response, map[string]string) {
	t.Helper()
	req, _ := http.NewRequest("POST", ts.URL+"/control", strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := noRedirect().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]string
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res, out
}

func stopBody(body string) string { return `{"code":"SetSimulatorState","body":"` + body + `"}` }

func bearer(svc *Service) string { return "Bearer " + svc.cfg.ControlToken }

func TestControlStopsARunningSimulationAndASecondStopIsANoop(t *testing.T) {
	svc, ts, f := newServer(t)
	start(t, svc)

	res, out := control(t, ts, bearer(svc), stopBody("Stopped"))
	if res.StatusCode != 200 || out["status"] != "applied" || out["message"] == "" {
		t.Fatalf("first stop: %d %v", res.StatusCode, out)
	}
	if svc.State().Running || f.state.Running() {
		t.Fatalf("not stopped: engine=%v table=%v", svc.State().Running, f.state.Running())
	}
	for i := 0; i < 2; i++ { // idempotent
		res, out = control(t, ts, bearer(svc), stopBody("Stopped"))
		if res.StatusCode != 200 || out["status"] != "noop" || out["message"] == "" {
			t.Fatalf("stop %d after it was stopped: %d %v", i+2, res.StatusCode, out)
		}
	}
}

func TestControlNeedsItsOwnBearerToken(t *testing.T) {
	svc, ts, _ := newServer(t)
	start(t, svc)
	for name, auth := range map[string]string{
		"no header":               "",
		"a wrong token":           "Bearer " + strings.Repeat("x", len(svc.cfg.ControlToken)),
		"a token one short":       "Bearer " + svc.cfg.ControlToken[1:],
		"a token with more":       "Bearer " + svc.cfg.ControlToken + "x",
		"no Bearer word":          svc.cfg.ControlToken,
		"another scheme":          "Basic " + svc.cfg.ControlToken,
		"lower case bearer":       "bearer " + svc.cfg.ControlToken,
		"empty token":             "Bearer ",
		"the access token":        "Bearer " + svc.cfg.AccessToken,
		"the token in the middle": "Bearer x" + svc.cfg.ControlToken,
	} {
		res, out := control(t, ts, auth, stopBody("Stopped"))
		if res.StatusCode != http.StatusUnauthorized || out["error"] != "unauthorized" {
			t.Errorf("%s: %d %v, want 401", name, res.StatusCode, out)
		}
		if res.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("%s: no WWW-Authenticate header", name)
		}
		if res.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: the route lost the security headers", name)
		}
	}
	if !svc.State().Running {
		t.Fatal("a request with a wrong token stopped the simulation")
	}

	// The cookie that opens the UI does not open the hook either.
	c := signedIn(t, ts, svc.cfg.AccessToken)
	req, _ := http.NewRequest("POST", ts.URL+"/control", strings.NewReader(stopBody("Stopped")))
	req.Header.Set(CSRFHeader, "1")
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized || !svc.State().Running {
		t.Errorf("the UI's cookie answered %d on the control route", res.StatusCode)
	}
}

func TestControlWorksOutsideTheCookieGate(t *testing.T) {
	svc, ts, _ := newServer(t)
	res, _ := control(t, ts, bearer(svc), stopBody("Stopped"))
	if res.StatusCode != 200 {
		t.Fatalf("%d with the token and no cookie", res.StatusCode)
	}
	if sessionCookie(res) != nil {
		t.Error("the control route handed out a session cookie")
	}
}

func TestControlRefusesBadRequests(t *testing.T) {
	svc, ts, _ := newServer(t)
	start(t, svc)
	cases := []struct {
		name string
		body string
		want int
		err  string
	}{
		{"not JSON", `Stopped`, 400, "malformed_request"},
		{"empty", ``, 400, "malformed_request"},
		{"truncated", `{"code":"SetSimulatorState","body":"Stop`, 400, "malformed_request"},
		{"a list", `["SetSimulatorState","Stopped"]`, 400, "malformed_request"},
		{"two requests", stopBody("Stopped") + stopBody("Stopped"), 400, "malformed_request"},
		{"garbage after the request", stopBody("Stopped") + `x`, 400, "malformed_request"},
		{"code of the wrong type", `{"code":7,"body":"Stopped"}`, 400, "malformed_request"},
		{"body of the wrong type", `{"code":"SetSimulatorState","body":{"a":1}}`, 400, "malformed_request"},
		{"no code", `{"body":"Stopped"}`, 400, "malformed_request"},
		{"a code that starts with a digit", `{"code":"1Set","body":""}`, 400, "malformed_request"},
		{"a code with a dash", `{"code":"Set-Simulator","body":""}`, 400, "malformed_request"},
		{"a code of 65 characters", `{"code":"A` + strings.Repeat("b", 64) + `","body":""}`, 400, "malformed_request"},
		{"an unknown command", `{"code":"RestartTheWorld","body":"now"}`, 501, "unknown_command"},
		{"a code of 64 characters that is unknown", `{"code":"A` + strings.Repeat("b", 63) + `","body":""}`, 501, "unknown_command"},
		{"Started is the user's action", stopBody("Started"), 400, "invalid_body"},
		{"an empty body", stopBody(""), 400, "invalid_body"},
		{"another case", stopBody("stopped"), 400, "invalid_body"},
		{"with spaces", stopBody("Stopped "), 400, "invalid_body"},
		{"a made up state", stopBody("Paused"), 400, "invalid_body"},
	}
	for _, c := range cases {
		res, out := control(t, ts, bearer(svc), c.body)
		if res.StatusCode != c.want || out["error"] != c.err {
			t.Errorf("%s: %d %v, want %d %s", c.name, res.StatusCode, out, c.want, c.err)
		}
	}
	if !svc.State().Running {
		t.Fatal("a refused command stopped the simulation")
	}
}

func TestControlRefusesStartedAndDoesNotStartAnything(t *testing.T) {
	svc, ts, f := newServer(t)
	res, out := control(t, ts, bearer(svc), stopBody("Started"))
	if res.StatusCode != 400 || out["error"] != "invalid_body" {
		t.Fatalf("%d %v", res.StatusCode, out)
	}
	if svc.State().Running || f.state.Running() {
		t.Fatal("Launchpad started a simulation, which is the user's action")
	}
}

// The whole request is read through a 16 KiB limit, and refused with 413 before anything is
// decoded. The cap on what a command may carry is on the body field, below.
func TestControlReadsAtMost16KiBOfRequest(t *testing.T) {
	svc, ts, _ := newServer(t)
	start(t, svc)
	pad := func(total int) string {
		const head = `{"code":"Nothing","body":""}`
		return head + strings.Repeat(" ", total-len(head))
	}
	if res, out := control(t, ts, bearer(svc), pad(16<<10)); res.StatusCode != 501 || out["error"] != "unknown_command" {
		t.Errorf("16384 bytes: %d %v, want it read and refused as an unknown command", res.StatusCode, out)
	}
	for _, size := range []int{16<<10 + 1, 20 << 10, 1 << 20} {
		if res, out := control(t, ts, bearer(svc), pad(size)); res.StatusCode != http.StatusRequestEntityTooLarge || out["error"] != "request_too_large" {
			t.Errorf("%d bytes: %d %v, want 413", size, res.StatusCode, out)
		}
	}
	// Refused before it is decoded: garbage that is too large is a 413, not a 400 for being garbage.
	if res, out := control(t, ts, bearer(svc), strings.Repeat("x", 17<<10)); res.StatusCode != http.StatusRequestEntityTooLarge || out["error"] != "request_too_large" {
		t.Errorf("17 KiB of garbage: %d %v, want 413", res.StatusCode, out)
	}
	// A valid command with white space around it, well past 4 KiB, is still a command.
	if res, out := control(t, ts, bearer(svc), stopBody("Stopped")+strings.Repeat(" ", 5000)); res.StatusCode != 200 || out["status"] != "applied" {
		t.Errorf("a stop padded with 5000 bytes of white space: %d %v", res.StatusCode, out)
	}
	if svc.State().Running {
		t.Error("the padded stop did not stop the simulation")
	}
}

func controlWithBody(body string) string {
	return `{"code":"Nothing","body":"` + body + `"}`
}

// The body field of a command is capped at 4096 bytes, as it is decoded: what the JSON spent on
// escapes does not count, and a multi-byte character counts every byte.
func TestControlBodyFieldIsCappedAt4096Bytes(t *testing.T) {
	svc, ts, _ := newServer(t)
	start(t, svc)
	cases := []struct {
		name string
		body string // as it goes into the JSON string
		want int
		err  string
	}{
		{"4096 plain bytes", strings.Repeat("x", 4096), 501, "unknown_command"},
		{"4097 plain bytes", strings.Repeat("x", 4097), 400, "invalid_body"},
		{"4096 bytes written as \\n escapes", strings.Repeat(`\n`, 4096), 501, "unknown_command"},
		{"4097 bytes written as \\n escapes", strings.Repeat(`\n`, 4097), 400, "invalid_body"},
		{"4096 bytes written as \\\" escapes", strings.Repeat(`\"`, 4096), 501, "unknown_command"},
		{"4097 bytes written as \\\" escapes", strings.Repeat(`\"`, 4097), 400, "invalid_body"},
		{"4096 bytes of two-byte characters", strings.Repeat("é", 2048), 501, "unknown_command"},
		{"4098 bytes of two-byte characters", strings.Repeat("é", 2049), 400, "invalid_body"},
		{"a mix of escapes and text up to 4096", strings.Repeat(`a\t`, 2048), 501, "unknown_command"},
	}
	for _, c := range cases {
		res, out := control(t, ts, bearer(svc), controlWithBody(c.body))
		if res.StatusCode != c.want || out["error"] != c.err {
			t.Errorf("%s: %d %v, want %d %s", c.name, res.StatusCode, out, c.want, c.err)
		}
	}
	// \uXXXX spends six bytes of request on one: 4096 of them cannot fit in 16 KiB, and are refused as too large.
	if res, out := control(t, ts, bearer(svc), controlWithBody(strings.Repeat(`\u0041`, 4096))); res.StatusCode != http.StatusRequestEntityTooLarge || out["error"] != "request_too_large" {
		t.Errorf("4096 bytes as \\u escapes: %d %v, want 413", res.StatusCode, out)
	}
	// The cap applies to every code, so SetSimulatorState with a huge body is refused as such.
	if res, out := control(t, ts, bearer(svc), `{"code":"SetSimulatorState","body":"`+strings.Repeat("x", 4097)+`"}`); res.StatusCode != 400 || out["error"] != "invalid_body" {
		t.Errorf("SetSimulatorState with 4097 bytes: %d %v", res.StatusCode, out)
	}
	if !svc.State().Running {
		t.Fatal("a refused command stopped the simulation")
	}
}

// A newer Launchpad may add fields to the request. They are ignored, and the command runs.
func TestControlIgnoresFieldsItDoesNotKnow(t *testing.T) {
	svc, ts, _ := newServer(t)
	start(t, svc)
	res, out := control(t, ts, bearer(svc), `{"code":"SetSimulatorState","body":"Stopped","version":2,"extra":{"a":[1,2]},"body2":"x"}`)
	if res.StatusCode != 200 || out["status"] != "applied" {
		t.Fatalf("%d %v", res.StatusCode, out)
	}
	if svc.State().Running {
		t.Error("not stopped")
	}
}

func TestOnlyPOSTReachesControl(t *testing.T) {
	svc, ts, _ := newServer(t)
	for _, m := range []string{"GET", "PUT", "DELETE", "PATCH"} {
		req, _ := http.NewRequest(m, ts.URL+"/control", strings.NewReader(stopBody("Stopped")))
		req.Header.Set("Authorization", bearer(svc))
		res, err := noRedirect().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s /control answered %d: it is not a route, so the cookie gate answers", m, res.StatusCode)
		}
	}
}

// If the engine stopped but the table could not be told, Launchpad is told the demo tried and
// failed (500, never 502 to 504 which mean nobody answered). The message is the demo's own and the
// same every time: nothing from AWS reaches it.
func TestControlReports500WhenTheTableCannotBeUpdated(t *testing.T) {
	svc, ts, f := newServer(t)
	start(t, svc)
	f.state.FailWith(errors.New("AccessDenied on arn:aws:dynamodb:us-east-1:123456789012:table/secret"))

	res, out := control(t, ts, bearer(svc), stopBody("Stopped"))
	if res.StatusCode != http.StatusInternalServerError || out["error"] != "The simulation stopped, but the table that records it could not be updated. Send the command again." {
		t.Fatalf("%d %v", res.StatusCode, out)
	}
	if svc.State().Running {
		t.Error("the engine still runs: the cluster is billed")
	}

	f.state.FailWith(nil)
	if res, out = control(t, ts, bearer(svc), stopBody("Stopped")); res.StatusCode != 200 || out["status"] != "applied" {
		t.Errorf("the retry: %d %v", res.StatusCode, out)
	}
	if f.state.Running() {
		t.Error("the table still says running")
	}
}

// A command that fails in a way nobody planned for is a 500 with one fixed sentence. What the
// error says (an SDK error names the account's resources) goes to the log, never to the caller.
func TestControlNeverEchoesAnErrorItDoesNotKnow(t *testing.T) {
	svc, ts, _ := newServer(t)
	secret := "AccessDeniedException: arn:aws:iam::123456789012:role/very-secret-role"
	controlCommands["Explode"] = func(*Service, string) (controlResult, error) { return controlResult{}, errors.New(secret) }
	t.Cleanup(func() { delete(controlCommands, "Explode") })

	res, out := control(t, ts, bearer(svc), `{"code":"Explode","body":""}`)
	if res.StatusCode != http.StatusInternalServerError || out["error"] != "The command failed." {
		t.Fatalf("%d %v", res.StatusCode, out)
	}
	for k, v := range out {
		if strings.Contains(v, "123456789012") || strings.Contains(v, "Denied") || strings.Contains(v, "secret") {
			t.Errorf("%s carries the error: %q", k, v)
		}
	}
}

// One log line for each call: the code and what came of it, and never the token or the body.
func TestControlLogsEachCallAndNeverASecret(t *testing.T) {
	svc, _, _ := newService(t, testConfig())
	logs := recordLogs(svc)
	svc.Start(context.Background())
	ts := httptest.NewServer(svc.Handler(testAssets))
	t.Cleanup(ts.Close)
	start(t, svc)

	const bodySecret = "body-with-a-secret-in-it-9f3a"
	control(t, ts, bearer(svc), stopBody("Stopped"))                          // applied
	control(t, ts, bearer(svc), stopBody("Stopped"))                          // noop
	control(t, ts, bearer(svc), stopBody(bodySecret))                         // refused: invalid body
	control(t, ts, bearer(svc), `{"code":"Nothing","body":"`+bodySecret+`"}`) // refused: unknown
	control(t, ts, bearer(svc), `not json `+bodySecret)                       // refused: malformed
	control(t, ts, bearer(svc), strings.Repeat("x", 17<<10))                  // refused: too large
	control(t, ts, "Bearer "+strings.Repeat("w", 32), stopBody("Stopped"))    // unauthorized
	control(t, ts, "", stopBody("Stopped"))                                   // unauthorized

	out := logs.String()
	for _, want := range []string{
		"code=SetSimulatorState outcome=applied",
		"code=SetSimulatorState outcome=noop",
		"outcome=refused reason=invalid_body",
		"code=Nothing outcome=refused reason=unknown_command",
		"outcome=refused reason=malformed_request",
		"outcome=refused reason=request_too_large",
		"outcome=unauthorized",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{svc.cfg.ControlToken, svc.cfg.AccessToken, bodySecret, strings.Repeat("w", 32)} {
		if strings.Contains(out, secret) {
			t.Errorf("the log carries %q", secret)
		}
	}
	if n := strings.Count(out, `msg="Control`); n != 8 {
		t.Errorf("%d control lines for 8 calls:\n%s", n, out)
	}
}

func TestControlLogsAFailure(t *testing.T) {
	svc, _, f := newService(t, testConfig())
	logs := recordLogs(svc)
	svc.Start(context.Background())
	ts := httptest.NewServer(svc.Handler(testAssets))
	t.Cleanup(ts.Close)
	start(t, svc)
	f.state.FailWith(errors.New("AccessDenied: arn:aws:iam::123456789012:role/x"))
	control(t, ts, bearer(svc), stopBody("Stopped"))
	out := logs.String()
	if !strings.Contains(out, "code=SetSimulatorState outcome=failed") {
		t.Errorf("no failed outcome:\n%s", out)
	}
}

// Stopping from Launchpad takes the path of the Stop button: what the page is told is the same.
func TestControlStopReachesThePageThroughTheSameEvent(t *testing.T) {
	svc, ts, _ := newServer(t)
	start(t, svc)
	events, cancel := svc.hub.subscribe()
	defer cancel()
	if res, _ := control(t, ts, bearer(svc), stopBody("Stopped")); res.StatusCode != 200 {
		t.Fatalf("%d", res.StatusCode)
	}
	for {
		select {
		case e := <-events:
			if e.name == "simulator:state" && string(e.data) == `{"running":false}` {
				return
			}
		default:
			t.Fatal("no simulator:state event: an open page would keep showing a running simulation")
		}
	}
}
