package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"launchpad/internal/access"
	"launchpad/internal/api"
	"launchpad/internal/auth"
	"launchpad/internal/db"
	"launchpad/internal/mail"
	"launchpad/internal/runs"
	"launchpad/internal/testenv"
)

const (
	ana = "ana@example.test"
	bob = "bob@example.test"
)

// userToken approves an address, signs it in by email through the API, and returns its session token.
func (a *app) userToken(addr string) string {
	a.t.Helper()
	if _, _, err := access.Ensure(ctx, a.Services, addr); err != nil {
		a.t.Fatal(err)
	}
	if _, err := access.Approve(ctx, a.Services, addr); err != nil {
		a.t.Fatal(err)
	}
	a.Advance((auth.ResendSeconds + 1) * time.Second)
	if r := a.call("POST", "/auth/email/start", map[string]string{"email": addr}, ""); r.Status != 200 || r.body["state"] != "code_sent" {
		a.t.Fatalf("email start: %d %v", r.Status, r.body)
	}
	r := a.call("POST", "/auth/email/verify", map[string]string{"email": addr, "otp": a.Mail.LastCode()}, "")
	if r.Status != 200 || len(r.Cookies) != 1 {
		a.t.Fatalf("email verify: %d %v", r.Status, r.body)
	}
	return tokenOf(r.Cookies[0])
}

// --- who may call what -----------------------------------------------------------------------

func TestTheRoutesAndWhoMayCallEachAreTheDesigns(t *testing.T) {
	want := []string{
		"POST /auth/start anyone", "POST /auth/verify anyone", "POST /auth/logout anyone",
		"POST /auth/email/start anyone", "POST /auth/email/verify anyone",
		"GET /me session",
		"GET /credentials admin", "PUT /credentials admin", "DELETE /credentials admin",
		"GET /admin/requests admin", "POST /admin/requests/{email}/approve admin", "POST /admin/requests/{email}/deny admin",
		"GET /demos session", "POST /demos/refresh admin", "GET /demos/{id} session", "GET /demos/{id}/open session",
		"POST /demos/{id}/launch admin", "POST /demos/{id}/update admin", "POST /demos/{id}/teardown admin", "POST /demos/{id}/instances admin",
		"GET /demos/{id}/instances/{instance} session", "GET /demos/{id}/instances/{instance}/open session",
		"POST /demos/{id}/instances/{instance}/launch admin", "POST /demos/{id}/instances/{instance}/update admin",
		"POST /demos/{id}/instances/{instance}/teardown admin", "POST /demos/{id}/instances/{instance}/control admin",
		"POST /demos/{id}/instances/{instance}/publish admin", "POST /demos/{id}/instances/{instance}/unpublish admin",
	}
	var got []string
	for _, r := range api.Routes() {
		got = append(got, r.Method+" "+r.Pattern+" "+r.Who)
	}
	sort.Strings(want)
	sort.Strings(got)
	if strings.Join(want, "\n") != strings.Join(got, "\n") {
		t.Fatalf("routes differ from the design.\nwant:\n%s\ngot:\n%s", strings.Join(want, "\n"), strings.Join(got, "\n"))
	}
}

func TestEveryRouteChecksItsRoleForNoSessionAUserAndTheAdmin(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	user := a.userToken(ana)
	fill := strings.NewReplacer("{id}", "plain", "{instance}", "default", "{email}", url.PathEscape(bob))
	if _, _, err := access.Ensure(ctx, a.Services, bob); err != nil {
		t.Fatal(err)
	}
	body := func(method string) any {
		if method == "GET" {
			return nil
		}
		return map[string]string{"code": "SetSimulatorState", "body": "Stopped"}
	}
	for _, route := range api.Routes() {
		path := fill.Replace(route.Pattern)
		name := route.Method + " " + route.Pattern
		call := func(token string) int { return a.call(route.Method, path, body(route.Method), token).Status }
		switch route.Who {
		case "anyone":
			if got := call(""); got == 401 || got == 403 {
				t.Errorf("%s: no session answered %d", name, got)
			}
		case "session":
			if got := call(""); got != 401 {
				t.Errorf("%s: no session answered %d, want 401", name, got)
			}
			if got := call(user); got == 401 || got == 403 {
				t.Errorf("%s: a user answered %d", name, got)
			}
			if got := call(admin); got == 401 || got == 403 {
				t.Errorf("%s: the admin answered %d", name, got)
			}
		case "admin":
			if got := call(""); got != 401 {
				t.Errorf("%s: no session answered %d, want 401", name, got)
			}
			if got := call(user); got != 403 {
				t.Errorf("%s: a user answered %d, want 403", name, got)
			}
			if got := call(admin); got == 401 || got == 403 {
				t.Errorf("%s: the admin answered %d", name, got)
			}
		default:
			t.Errorf("%s has the role %q", name, route.Who)
		}
	}
}

func TestAUserCannotLaunchUpdateOrTearDownAndTheServerStaysUntouched(t *testing.T) {
	a := newApp(t)
	user := a.userToken(ana)
	admin := a.token()
	a.call("POST", "/demos/plain/launch", nil, admin)
	a.Lambda.Clear()
	for _, c := range [][2]string{
		{"POST", "/demos/plain/launch"}, {"POST", "/demos/plain/update"}, {"POST", "/demos/plain/teardown"},
		{"POST", "/demos/plain/instances"}, {"POST", "/demos/plain/instances/default/launch"},
		{"POST", "/demos/plain/instances/default/update"}, {"POST", "/demos/plain/instances/default/teardown"},
		{"POST", "/demos/refresh"}, {"GET", "/credentials"}, {"PUT", "/credentials"}, {"DELETE", "/credentials"},
		{"POST", "/demos/plain/instances/default/control"}, {"GET", "/admin/requests"},
	} {
		r := a.call(c[0], c[1], map[string]string{"apiKey": "KEY12345", "apiSecret": "secretsecret"}, user)
		if r.Status != 403 || errorCode(r) != "forbidden" {
			t.Errorf("%s %s: %d %v", c[0], c[1], r.Status, r.body)
		}
	}
	if n := len(a.Lambda.Calls()) + len(a.Lambda.SyncCalls()); n != 0 {
		t.Fatalf("%d invocations by a user's requests", n)
	}
	if got := a.call("GET", "/credentials", nil, admin).body; got["configured"] != false {
		t.Fatalf("a user's request saved credentials: %v", got)
	}
}

func TestAUserCanListViewAndSeeWhoTheyAre(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	user := a.userToken(ana)
	a.call("POST", "/demos/plain/launch", nil, admin)
	a.publish(runs.DefaultOf("plain"))
	for _, path := range []string{"/demos", "/demos/plain", "/demos/plain/instances/default"} {
		if r := a.call("GET", path, nil, user); r.Status != 200 {
			t.Errorf("%s: %d %v", path, r.Status, r.body)
		}
	}
	me := a.call("GET", "/me", nil, user)
	if me.Status != 200 || me.body["email"] != ana || me.body["role"] != "user" {
		t.Fatalf("/me: %d %v", me.Status, me.body)
	}
	if creds, _ := me.body["credentials"].(map[string]any); creds["configured"] != false {
		t.Fatalf("/me credentials %v", me.body["credentials"])
	}
}

func TestTheLogTailAndTheAdminFlagsAreTheAdminsOnly(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	user := a.userToken(ana)
	a.call("POST", "/demos/plain/launch", nil, admin)
	run, _ := runs.GetRaw(ctx, a.Services, runs.DefaultOf("plain"))
	text := "terraform output that only the admin reads"
	if ok, err := runs.Finish(ctx, a.Services, runs.DefaultOf("plain"), run.RunID, runs.Running, runs.Outcome{URL: "https://x.example/", Tail: &text}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	a.publish(runs.DefaultOf("plain"))
	stateOf := func(r reply) map[string]any {
		t.Helper()
		m, _ := r.body["state"].(map[string]any)
		if m == nil {
			t.Fatalf("%d %v", r.Status, r.body)
		}
		return m
	}
	for _, path := range []string{"/demos/plain", "/demos/plain/instances/default"} {
		adminView, userView := a.call("GET", path, nil, admin), a.call("GET", path, nil, user)
		if got := stateOf(adminView)["logTail"]; got != text {
			t.Errorf("%s: the admin's log %v", path, got)
		}
		u := stateOf(userView)
		if _, has := u["logTail"]; has {
			t.Errorf("%s: a user's view has the log: %v", path, u)
		}
		if strings.Contains(fmt.Sprint(userView.body), text) {
			t.Errorf("%s: the log is somewhere in a user's view", path)
		}
		if u["canUpdate"] != false || u["canTearDown"] != false || u["canControl"] != false {
			t.Errorf("%s: a user's flags %v", path, u)
		}
		if a := stateOf(adminView); a["canUpdate"] != true || a["canTearDown"] != true {
			t.Errorf("%s: the admin's flags %v", path, a)
		}
	}
	// The list carries no log for anyone, and the instances of the list never do.
	for _, token := range []string{admin, user} {
		encoded, _ := json.Marshal(a.call("GET", "/demos", nil, token).body)
		if strings.Contains(string(encoded), text) {
			t.Error("the log is in the list")
		}
	}
	for _, view := range []reply{a.call("GET", "/demos/plain", nil, admin), a.call("GET", "/demos/plain", nil, user)} {
		for _, inst := range view.body["instances"].([]any) {
			if _, has := inst.(map[string]any)["logTail"]; has {
				t.Error("an instance in a list has a log")
			}
		}
	}
}

func TestADenyEndsAUsersAccessAtOnceThroughTheAPI(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	user := a.userToken(ana)
	if got := a.call("GET", "/demos", nil, user).Status; got != 200 {
		t.Fatalf("%d", got)
	}
	if r := a.call("POST", "/admin/requests/"+url.PathEscape(ana)+"/deny", nil, admin); r.Status != 200 {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	for _, path := range []string{"/demos", "/me", "/demos/plain"} {
		if got := a.call("GET", path, nil, user).Status; got != 401 {
			t.Errorf("%s answered %d after the deny", path, got)
		}
	}
	if got := a.call("GET", "/demos", nil, admin).Status; got != 200 {
		t.Fatalf("the admin lost access: %d", got)
	}
}

// --- email sign in ---------------------------------------------------------------------------

func TestTheEmailStepAnswersTheStateAndNothingElse(t *testing.T) {
	a := newApp(t)
	for _, c := range []struct {
		email string
		want  string
	}{{ana, "pending"}, {testenv.OwnerEmail, "admin"}} {
		r := a.call("POST", "/auth/email/start", map[string]string{"email": c.email}, "")
		if r.Status != 200 || r.body["state"] != c.want || len(r.body) != 1 || len(r.Cookies) != 0 {
			t.Fatalf("%s: %d %v %v", c.email, r.Status, r.body, r.Cookies)
		}
	}
	a.call("POST", "/admin/requests/"+url.PathEscape(ana)+"/deny", nil, a.token())
	if r := a.call("POST", "/auth/email/start", map[string]string{"email": ana}, ""); r.body["state"] != "denied" {
		t.Fatalf("%v", r.body)
	}
	if _, err := access.Approve(ctx, a.Services, ana); err != nil {
		t.Fatal(err)
	}
	a.Advance(time.Minute)
	if r := a.call("POST", "/auth/email/start", map[string]string{"email": ana}, ""); r.body["state"] != "code_sent" {
		t.Fatalf("%v", r.body)
	}
}

func TestTheEmailStepsRefusalsAreTheDesignsCodes(t *testing.T) {
	a := newApp(t)
	for _, c := range []struct {
		body   any
		status int
		code   string
	}{
		{map[string]any{}, 400, "invalid_email"},
		{map[string]any{"email": 5}, 400, "invalid_email"},
		{map[string]any{"email": "Ana <ana@example.test>"}, 400, "invalid_email"},
		{map[string]any{"email": "ana@example.test\r\nBcc: x@example.test"}, 400, "invalid_email"},
		{map[string]any{"email": "ana@other.test"}, 400, "domain_not_allowed"},
		{map[string]any{"email": "ana@example.test.evil.test"}, 400, "domain_not_allowed"},
		{map[string]any{"phone": testenv.OwnerPhone}, 400, "invalid_email"},
	} {
		r := a.call("POST", "/auth/email/start", c.body, "")
		if r.Status != c.status || errorCode(r) != c.code {
			t.Errorf("%v: %d %v", c.body, r.Status, r.body)
		}
		if msg, _ := r.body["error"].(map[string]any)["message"].(string); strings.Contains(msg, "example.test") {
			t.Errorf("%v: the message names a domain: %q", c.body, msg)
		}
	}
	if list, _, _ := access.List(ctx, a.Services); len(list) != 0 {
		t.Fatalf("a refused address left a request: %+v", list)
	}
	// And a malformed body.
	post := func(body string) reply {
		return a.send(&api.Request{Method: "POST", Path: "/auth/email/start", Headers: map[string]string{"x-launchpad": "1"}, Body: []byte(body)})
	}
	if r := post("{not json"); r.Status != 400 || errorCode(r) != "invalid_json" {
		t.Errorf("%d %v", r.Status, r.body)
	}
}

func TestAnApprovedPersonsCodeFlowOverHTTPHas429And502Answers(t *testing.T) {
	a := newApp(t)
	if _, _, err := access.Ensure(ctx, a.Services, ana); err != nil {
		t.Fatal(err)
	}
	if _, err := access.Approve(ctx, a.Services, ana); err != nil {
		t.Fatal(err)
	}
	start := func() reply { return a.call("POST", "/auth/email/start", map[string]string{"email": ana}, "") }
	if r := start(); r.Status != 200 {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if r := start(); r.Status != 429 || errorCode(r) != "too_soon" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	for range auth.MaxSendsPerHour - 1 {
		a.Advance(auth.ResendSeconds * time.Second)
		start()
	}
	a.Advance(auth.ResendSeconds * time.Second)
	if r := start(); r.Status != 429 || errorCode(r) != "too_many" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	a.Advance(time.Hour)
	a.Mail.Err = mail.ErrNotConfigured
	r := start()
	if r.Status != 502 || errorCode(r) != "mail_failed" || r.body["error"].(map[string]any)["message"] != "We could not send the code" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
}

func TestVerifyingByEmailSetsTheSameHardenedCookieAndGivesTheUser(t *testing.T) {
	a := newApp(t)
	if _, _, err := access.Ensure(ctx, a.Services, ana); err != nil {
		t.Fatal(err)
	}
	access.Approve(ctx, a.Services, ana)
	a.call("POST", "/auth/email/start", map[string]string{"email": ana}, "")
	r := a.call("POST", "/auth/email/verify", map[string]string{"email": ana, "otp": a.Mail.LastCode()}, "")
	user, _ := r.body["user"].(map[string]any)
	if r.Status != 200 || user["role"] != "user" || user["email"] != ana || len(r.body) != 1 {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if _, leaked := user["pk"]; leaked {
		t.Fatal("storage keys are in the body")
	}
	for _, flag := range []string{"HttpOnly", "Secure", "SameSite=Strict", "Path=/api", "Max-Age=43200", "lp_session="} {
		if !strings.Contains(r.Cookies[0], flag) {
			t.Errorf("cookie %q lacks %s", r.Cookies[0], flag)
		}
	}
	if strings.Contains(fmt.Sprint(r.body), tokenOf(r.Cookies[0])) {
		t.Fatal("the token is in the body")
	}
	for _, bad := range []map[string]string{
		{"email": ana, "otp": "000000"}, {"email": bob, "otp": a.Mail.LastCode()}, {"email": testenv.OwnerEmail, "otp": a.Mail.LastCode()}, {"email": ana},
	} {
		if r := a.call("POST", "/auth/email/verify", bad, ""); r.Status != 400 || errorCode(r) != "invalid_code" {
			t.Errorf("%v: %d %v", bad, r.Status, r.body)
		}
	}
}

func TestTheAdminsPhoneFlowIsUnchangedOverHTTP(t *testing.T) {
	a := newApp(t)
	r := a.signIn()
	user, _ := r.body["user"].(map[string]any)
	if r.Status != 200 || user["role"] != "admin" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if got := a.call("POST", "/auth/start", map[string]string{"phone": testenv.OwnerPhone}, "").Status; got != 202 {
		t.Fatalf("answered %d", got)
	}
}

// --- the admin's list of requests --------------------------------------------------------------

func TestTheListOfRequestsIsNewestFirstWithNullForAPendingDecision(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	a.call("POST", "/auth/email/start", map[string]string{"email": ana}, "")
	a.Advance(10 * time.Second)
	a.call("POST", "/auth/email/start", map[string]string{"email": bob}, "")
	a.Advance(10 * time.Second)
	a.call("POST", "/admin/requests/"+url.PathEscape(ana)+"/approve", nil, admin)

	r := a.call("GET", "/admin/requests", nil, admin)
	list, _ := r.body["requests"].([]any)
	if r.Status != 200 || len(r.body) != 2 || r.body["truncated"] != false || len(list) != 2 {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	first, second := list[0].(map[string]any), list[1].(map[string]any)
	if first["email"] != bob || first["status"] != "pending" || first["decidedAt"] != nil || first["requestedAt"] == nil {
		t.Errorf("first %v", first)
	}
	if _, has := first["decidedAt"]; !has {
		t.Errorf("a pending request has no decidedAt field: %v", first)
	}
	if second["email"] != ana || second["status"] != "approved" || second["decidedAt"] != float64(a.Now()) {
		t.Errorf("second %v", second)
	}
	if len(first) != 4 || len(second) != 4 {
		t.Errorf("fields %v %v", first, second)
	}
	// With nothing, an empty list and not null.
	b := newApp(t)
	if r := b.call("GET", "/admin/requests", nil, b.token()); fmt.Sprint(r.body["requests"]) != "[]" {
		t.Errorf("%v", r.body)
	}
}

func TestApprovingEmailsTheNoteAndDecidingTwiceChangesNothing(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	a.call("POST", "/auth/email/start", map[string]string{"email": ana}, "")
	path := "/admin/requests/" + url.PathEscape(ana) + "/approve"
	r := a.call("POST", path, nil, admin)
	if r.Status != 200 || r.body["email"] != ana || r.body["status"] != "approved" || r.body["emailed"] != true || len(r.body) != 3 {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	sent := a.Mail.Sent()
	if len(sent) != 1 || sent[0].To != ana || sent[0].Subject != mail.SubjectApproved || strings.Contains(sent[0].Body, "http") {
		t.Fatalf("sent %+v", sent)
	}
	again := a.call("POST", path, nil, admin)
	if again.Status != 200 || again.body["status"] != "approved" || again.body["emailed"] != false {
		t.Fatalf("%d %v", again.Status, again.body)
	}
	if len(a.Mail.Sent()) != 1 {
		t.Fatal("a repeated approval sent a second mail")
	}
	if got := strings.Count(a.Emitted(), `"AccessApproved":1`); got != 1 {
		t.Fatalf("AccessApproved counted %d times", got)
	}
}

func TestAFailedApprovalNoteDoesNotUndoTheApproval(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	a.call("POST", "/auth/email/start", map[string]string{"email": ana}, "")
	a.Mail.Err = mail.ErrNotConfigured
	r := a.call("POST", "/admin/requests/"+url.PathEscape(ana)+"/approve", nil, admin)
	if r.Status != 200 || r.body["status"] != "approved" || r.body["emailed"] != false {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if req, _ := access.Get(ctx, a.Services, ana); req.Status != "approved" {
		t.Fatalf("%+v", req)
	}
	if !strings.Contains(a.Emitted(), `"EmailNotSent":1`) || !strings.Contains(a.Emitted(), `"reason":"not_configured"`) {
		t.Fatalf("metrics %s", a.Emitted())
	}
	if strings.Contains(a.Logs(), ana) {
		t.Fatalf("the address is in the log: %s", a.Logs())
	}
}

func TestDenyAndApproveFollowTheTransitionsAndAnUnknownAddressIsA404(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	decide := func(addr, verb string) reply {
		return a.call("POST", "/admin/requests/"+url.PathEscape(addr)+"/"+verb, nil, admin)
	}
	if r := decide(ana, "approve"); r.Status != 404 {
		t.Fatalf("approving an address that never asked: %d %v", r.Status, r.body)
	}
	if r := decide(ana, "deny"); r.Status != 404 {
		t.Fatalf("denying one: %d %v", r.Status, r.body)
	}
	for _, bad := range []string{"not an address", "ana@example.test%0d%0aBcc:x", "%ZZ", "a%2540b"} {
		if r := a.call("POST", "/admin/requests/"+bad+"/deny", nil, admin); r.Status != 404 {
			t.Errorf("%q answered %d", bad, r.Status)
		}
	}
	a.call("POST", "/auth/email/start", map[string]string{"email": ana}, "")
	if r := decide(ana, "deny"); r.Status != 200 || r.body["status"] != "denied" || len(r.body) != 2 {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if r := decide(ana, "deny"); r.Status != 200 || r.body["status"] != "denied" {
		t.Fatalf("a repeated deny: %d %v", r.Status, r.body)
	}
	if r := decide(ana, "approve"); r.Status != 200 || r.body["status"] != "approved" || r.body["emailed"] != true {
		t.Fatalf("approving a denied request: %d %v", r.Status, r.body)
	}
	if r := decide(ana, "deny"); r.Status != 200 || r.body["status"] != "denied" {
		t.Fatalf("denying an approved one: %d %v", r.Status, r.body)
	}
	if got := strings.Count(a.Emitted(), `"AccessDenied":1`); got != 2 {
		t.Fatalf("AccessDenied counted %d times, want 2", got)
	}
	// The address may be sent in the path with its at sign as it is, upper case, or percent-encoded.
	for _, form := range []string{ana, "ANA@EXAMPLE.TEST", "ana%40example.test", "Ana%40Example.Test"} {
		if r := a.call("POST", "/admin/requests/"+form+"/approve", nil, admin); r.Status != 200 {
			t.Errorf("%q answered %d %v", form, r.Status, r.body)
		}
		decide(ana, "deny")
	}
}

func TestTheDecisionRoutesNeedTheCSRFHeaderAndTheAdmin(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	a.call("POST", "/auth/email/start", map[string]string{"email": ana}, "")
	path := "/admin/requests/" + url.PathEscape(ana) + "/approve"
	if r := a.call("POST", path, nil, admin, "x-launchpad", "0"); r.Status != 403 {
		t.Fatalf("answered %d with the wrong header", r.Status)
	}
	if req, _ := access.Get(ctx, a.Services, ana); req.Status != "pending" {
		t.Fatalf("the request changed: %+v", req)
	}
	if r := a.call("POST", path, nil, ""); r.Status != 401 {
		t.Fatalf("answered %d with no session", r.Status)
	}
}

func TestEmailsInThePathOfALambdaEventAreDecodedByTheHandler(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	a.call("POST", "/auth/email/start", map[string]string{"email": ana}, "")
	req, err := api.FromEvent(eventFor("POST", "/api/admin/requests/ana%40example.test/approve", admin))
	if err != nil {
		t.Fatal(err)
	}
	r := a.send(req)
	if r.Status != 200 || r.body["email"] != ana {
		t.Fatalf("%d %v", r.Status, r.body)
	}
}

type approvalsFail struct{ db.DB }

func (approvalsFail) Update(context.Context, string, string, db.Update, db.Cond) (db.Item, error) {
	return nil, errors.New("table is gone")
}

func TestAnUnhandledErrorOnADecisionRouteDoesNotLogTheAddress(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	a.call("POST", "/auth/email/start", map[string]string{"email": ana}, "")
	a.DB = approvalsFail{a.Table}
	r := a.call("POST", "/admin/requests/"+url.PathEscape(ana)+"/approve", nil, admin)
	if r.Status != 500 {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if !strings.Contains(a.Logs(), "table is gone") || !strings.Contains(a.Logs(), "/admin/requests/[address]/approve") {
		t.Fatalf("the failure is not logged: %s", a.Logs())
	}
	if strings.Contains(a.Logs(), "example.test") || strings.Contains(a.Logs(), "ana") && strings.Contains(a.Logs(), "ana@") {
		t.Fatalf("the address is in the log: %s", a.Logs())
	}
}

// pendingPeople makes n pending requests, one a second.
func (a *app) pendingPeople(n int) {
	a.t.Helper()
	for i := range n {
		a.Advance(time.Second)
		if _, _, err := access.Ensure(ctx, a.Services, fmt.Sprintf("p%04d@example.test", i)); err != nil {
			a.t.Fatal(err)
		}
	}
}

func TestTheListOfRequestsIsCutAtTwoHundredAndSaysSo(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	a.pendingPeople(access.ListLimit + 50)
	r := a.call("GET", "/admin/requests", nil, admin)
	list, _ := r.body["requests"].([]any)
	if r.Status != 200 || len(list) != 200 || r.body["truncated"] != true {
		t.Fatalf("%d, %d requests, truncated %v", r.Status, len(list), r.body["truncated"])
	}
	if list[0].(map[string]any)["email"] != "p0249@example.test" {
		t.Fatalf("the newest is not first: %v", list[0])
	}
	// Under the limit it says it was not cut.
	b := newApp(t)
	b.pendingPeople(access.ListLimit)
	if r := b.call("GET", "/admin/requests", nil, b.token()); r.body["truncated"] != false || len(r.body["requests"].([]any)) != 200 {
		t.Fatalf("%v", r.body["truncated"])
	}
}

func TestTheCapOnPendingRequestsAnswers429AndSavesNothingOverHTTP(t *testing.T) {
	a := newApp(t)
	a.pendingPeople(access.MaxPending)
	r := a.call("POST", "/auth/email/start", map[string]string{"email": ana}, "")
	if r.Status != 429 || errorCode(r) != "too_many_requests" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if item, _ := a.Table.Get(ctx, "ACCESS", ana); item != nil {
		t.Fatal("a refused address was saved")
	}
	if len(a.SNS.Sent()) != 0 {
		t.Fatal("a refused request texted the admin")
	}
	// An address that is already waiting still hears that it is.
	if r := a.call("POST", "/auth/email/start", map[string]string{"email": "p0003@example.test"}, ""); r.Status != 200 || r.body["state"] != "pending" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
}
