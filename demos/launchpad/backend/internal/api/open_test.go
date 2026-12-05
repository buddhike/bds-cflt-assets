package api_test

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/kms"

	"launchpad/internal/accesslink"
	"launchpad/internal/api"
	"launchpad/internal/db"
	"launchpad/internal/runs"
	"launchpad/internal/testenv"
	"launchpad/internal/users"
)

// deployed makes an instance of the plain demo that is in the status given, as the runner would have left it,
// and publishes it, so that members see it whatever its status. A test that is about publishing hides it again.
func (a *app) deployed(instance, status, link string, applied *runs.ApplyResult) runs.Target {
	a.t.Helper()
	var t runs.Target
	if instance == runs.Default {
		if _, err := runs.RequestLaunch(ctx, a.Services, runs.DefaultOf("plain"), testenv.OwnerEmail); err != nil {
			a.t.Fatal(err)
		}
		t = runs.DefaultOf("plain")
	} else {
		started, err := runs.RequestNewInstance(ctx, a.Services, "plain", "", testenv.OwnerEmail)
		if err != nil {
			a.t.Fatal(err)
		}
		t = runs.Target{Demo: "plain", Instance: started.Instance}
	}
	run, err := runs.GetRaw(ctx, a.Services, t)
	if err != nil || run == nil {
		a.t.Fatal(run, err)
	}
	if status != runs.Launching {
		if ok, err := runs.Finish(ctx, a.Services, t, run.RunID, status, runs.Outcome{URL: link, Applied: applied}); !ok || err != nil {
			a.t.Fatal(ok, err)
		}
	}
	a.publish(t)
	return t
}

// publish makes an instance visible to members. A running instance is published as an admin would, through
// runs.SetPublished. Any other status cannot be published that way, so the state is read and written back with
// its publishedAt set, which is how a test gets a published instance that is updating or has failed.
func (a *app) publish(t runs.Target) {
	a.t.Helper()
	state, err := runs.GetRaw(ctx, a.Services, t)
	if err != nil || state == nil {
		a.t.Fatal(state, err)
	}
	if state.Status == runs.Running {
		admin := &users.User{Email: testenv.OwnerEmail, Role: users.Admin}
		if _, err := runs.SetPublished(ctx, a.Services, t, admin, true); err != nil {
			a.t.Fatal(err)
		}
		return
	}
	state.PublishedAt = a.Now()
	if err := db.PutAs(ctx, a.DB, *state, db.Equal("runId", state.RunID)); err != nil {
		a.t.Fatal(err)
	}
}

func (a *app) open(path, token string) (reply, map[string]string) {
	a.t.Helper()
	r := a.call("GET", path, nil, token)
	return r, api.ToEvent(r.Response).Headers
}

func TestOpeningASignedInstanceAnswersA303ToAFreshLinkTheDemoCanVerify(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	user := a.userToken(ana)
	a.deployed("default", runs.Running, "https://d1234.cloudfront.example/", &runs.ApplyResult{SignedLinks: true})

	for name, token := range map[string]string{"the admin": admin, "a user": user} {
		r, headers := a.open("/demos/plain/open", token)
		if r.Status != 303 {
			t.Fatalf("%s: %d %v", name, r.Status, r.body)
		}
		loc, err := url.Parse(headers["location"])
		if err != nil || loc.Scheme != "https" || loc.Host != "d1234.cloudfront.example" || loc.Path != "/" {
			t.Fatalf("%s: location %q, %v", name, headers["location"], err)
		}
		token := loc.Query().Get("access")
		exp, err := testenv.VerifyAccessToken(token, "plain/default", a.Now(), a.Signer.PublicKey())
		if err != nil || exp != a.Now()+86400 {
			t.Fatalf("%s: exp %d, %v", name, exp, err)
		}
		if headers["cache-control"] != "no-store" || headers["referrer-policy"] != "no-referrer" {
			t.Errorf("%s: headers %v", name, headers)
		}
		if len(loc.Query()) != 1 {
			t.Errorf("%s: query %v", name, loc.Query())
		}
	}
	if got := strings.Count(a.Emitted(), `"DemoOpened":1`); got != 2 {
		t.Fatalf("DemoOpened counted %d times, want 2", got)
	}
	// Every call makes a new link.
	r1, h1 := a.open("/demos/plain/open", admin)
	r2, h2 := a.open("/demos/plain/instances/default/open", admin)
	if r1.Status != 303 || r2.Status != 303 || h1["location"] == h2["location"] {
		t.Fatalf("the two links are %q and %q", h1["location"], h2["location"])
	}
	calls := a.Signer.Calls()
	if last := calls[len(calls)-1]; last.KeyID != testenv.SigningKeyID {
		t.Fatalf("signed with %q", last.KeyID)
	}
}

func TestALinkIsForItsOwnInstanceOnly(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	a.deployed("default", runs.Running, "https://one.example/", &runs.ApplyResult{SignedLinks: true})
	second := a.deployed("a1b2c3", runs.Running, "https://two.example/", &runs.ApplyResult{SignedLinks: true})
	_, headers := a.open("/demos/plain/instances/"+second.Instance+"/open", admin)
	loc, _ := url.Parse(headers["location"])
	if loc.Host != "two.example" {
		t.Fatalf("location %q", headers["location"])
	}
	token := loc.Query().Get("access")
	if _, err := testenv.VerifyAccessToken(token, "plain/"+second.Instance, a.Now(), a.Signer.PublicKey()); err != nil {
		t.Fatalf("not valid for its own instance: %v", err)
	}
	if _, err := testenv.VerifyAccessToken(token, "plain/default", a.Now(), a.Signer.PublicKey()); err == nil {
		t.Fatal("a link for one instance opens another")
	}
}

func TestOpeningALegacyInstanceGoesToTheStoredAddressAndSignsNothing(t *testing.T) {
	a := newApp(t)
	user := a.userToken(ana)
	stored := "https://legacy.example/?access=0123456789abcdef"
	a.deployed("default", runs.Running, stored, nil)
	r, headers := a.open("/demos/plain/open", user)
	if r.Status != 303 || headers["location"] != stored {
		t.Fatalf("%d %q", r.Status, headers["location"])
	}
	if len(a.Signer.Calls()) != 0 {
		t.Fatal("a legacy link was signed")
	}
	if headers["cache-control"] != "no-store" || headers["referrer-policy"] != "no-referrer" {
		t.Errorf("headers %v", headers)
	}
}

func TestAnInstanceStoredBeforeExpiringLinksOpensAsLegacyAndHasNoControl(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	a.deployed("default", runs.Running, "https://old.example/?access=abc12345", nil)
	// The item as a release before this one wrote it: nothing of what is new.
	item, _ := a.Table.Get(ctx, "DEMO#plain", "STATE")
	delete(item, "accessLinks")
	delete(item, "controlCipher")
	if err := a.Table.Put(ctx, item, nil); err != nil {
		t.Fatal(err)
	}
	if r, headers := a.open("/demos/plain/open", admin); r.Status != 303 || headers["location"] != "https://old.example/?access=abc12345" {
		t.Fatalf("%d %q", r.Status, headers["location"])
	}
	view := a.call("GET", "/demos/plain", nil, admin).body["state"].(map[string]any)
	if view["canControl"] != false || view["status"] != "running" || view["url"] != "https://old.example/?access=abc12345" {
		t.Fatalf("state %v", view)
	}
	r := a.call("POST", "/demos/plain/instances/default/control", map[string]string{"code": "SetSimulatorState", "body": "Stopped"}, admin)
	if r.Status != 409 || errorCode(r) != "control_not_supported" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if list := a.call("GET", "/demos", nil, admin); list.Status != 200 {
		t.Fatalf("the list answered %d", list.Status)
	}
}

func TestADemoThatCannotBeOpenedIsA409OrA404(t *testing.T) {
	cases := []struct {
		name   string
		status string
		url    string
		want   int
		code   string
	}{
		{"launching", runs.Launching, "", 409, "not_openable"},
		{"launch_failed", runs.LaunchFailed, "https://x.example/", 409, "not_openable"},
		{"tearing_down", runs.TearingDown, "https://x.example/", 409, "not_openable"},
		{"teardown_failed", runs.TeardownFailed, "https://x.example/", 409, "not_openable"},
		{"running with no address", runs.Running, "", 409, "not_openable"},
		{"running with a plain http address", runs.Running, "http://x.example/", 409, "not_openable"},
		{"running with an address that is not a URL", runs.Running, "not a url", 409, "not_openable"},
		{"running with a javascript address", runs.Running, "javascript:alert(1)", 409, "not_openable"},
		{"running with an address with a user", runs.Running, "https://user:pw@x.example/", 409, "not_openable"},
		{"running", runs.Running, "https://x.example/", 303, ""},
		{"update_failed", runs.UpdateFailed, "https://x.example/", 303, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newApp(t)
			admin := a.token()
			a.deployed("default", c.status, c.url, &runs.ApplyResult{SignedLinks: true})
			r, headers := a.open("/demos/plain/open", admin)
			if r.Status != c.want || (c.code != "" && errorCode(r) != c.code) {
				t.Fatalf("%d %v", r.Status, r.body)
			}
			if c.want == 409 {
				if _, has := headers["location"]; has {
					t.Fatal("a refused open has a Location")
				}
				if len(a.Signer.Calls()) != 0 {
					t.Fatal("a link was signed for a demo that cannot be opened")
				}
			}
		})
	}
	a := newApp(t)
	admin := a.token()
	if r, _ := a.open("/demos/plain/open", admin); r.Status != 404 {
		t.Fatalf("not deployed: %d", r.Status)
	}
	if r, _ := a.open("/demos/plain/instances/ffffff/open", admin); r.Status != 404 {
		t.Fatalf("an instance that is not deployed: %d", r.Status)
	}
	if r, _ := a.open("/demos/plain/instances/NOT-VALID/open", admin); r.Status != 404 {
		t.Fatalf("an instance id that cannot exist: %d", r.Status)
	}
	if r, _ := a.open("/demos/nope/open", admin); r.Status != 404 {
		t.Fatalf("an unknown demo: %d", r.Status)
	}
}

func TestAnUpdatingInstanceStillOpensAtItsOldAddress(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	a.deployed("default", runs.Running, "https://x.example/", &runs.ApplyResult{SignedLinks: true})
	if _, err := a.Table.Update(ctx, "DEMO#plain", "STATE", dbSet("status", runs.Updating), nil); err != nil {
		t.Fatal(err)
	}
	if r, _ := a.open("/demos/plain/open", admin); r.Status != 303 {
		t.Fatalf("%d %v", r.Status, r.body)
	}
}

func TestAKMSFailureIsA502LinkUnavailableAndNeverLeaksTheCause(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	a.deployed("default", runs.Running, "https://x.example/", &runs.ApplyResult{SignedLinks: true})
	a.Signer.Err = errors.New("AccessDeniedException: arn:aws:kms:us-east-1:123456789012:key/secret-id")
	r, headers := a.open("/demos/plain/open", admin)
	if r.Status != 502 || errorCode(r) != "link_unavailable" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if _, has := headers["location"]; has {
		t.Fatal("a failed open has a Location")
	}
	msg, _ := r.body["error"].(map[string]any)["message"].(string)
	if strings.Contains(msg, "123456789012") || strings.Contains(msg, "secret-id") {
		t.Fatalf("the message leaks: %q", msg)
	}
	if !strings.Contains(a.Logs(), "123456789012") {
		t.Error("the cause is not in the log")
	}
}

func TestTheLinkAndTheAddressAreNeverLogged(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	a.deployed("default", runs.Running, "https://private-host.example/", &runs.ApplyResult{SignedLinks: true})
	_, headers := a.open("/demos/plain/open", admin)
	loc, _ := url.Parse(headers["location"])
	token := loc.Query().Get("access")
	for _, text := range []string{a.Logs(), a.Emitted()} {
		if strings.Contains(text, token) || strings.Contains(text, "private-host") || strings.Contains(text, "access=") {
			t.Fatalf("the link is in the logs or metrics:\n%s", text)
		}
	}
	// A failure logs no link either.
	a.Signer.Err = errors.New("boom")
	a.open("/demos/plain/open", admin)
	if strings.Contains(a.Logs(), "private-host") {
		t.Fatalf("the address is in the log: %s", a.Logs())
	}
}

func TestOpenNeedsASessionButNoCSRFHeader(t *testing.T) {
	a := newApp(t)
	a.deployed("default", runs.Running, "https://x.example/", &runs.ApplyResult{SignedLinks: true})
	if r, _ := a.open("/demos/plain/open", ""); r.Status != 401 {
		t.Fatalf("no session: %d", r.Status)
	}
	user := a.userToken(ana)
	// A plain link click carries no X-Launchpad header.
	r := a.send(&api.Request{Method: "GET", Path: "/demos/plain/open", Cookies: map[string]string{api.Cookie: user}})
	if r.Status != 303 {
		t.Fatalf("a click with no custom header answered %d", r.Status)
	}
}

func TestTheOpenAnswerCarriesItsHeadersThroughTheLambdaEvent(t *testing.T) {
	out := api.ToEvent(api.Response{Status: 303, Headers: map[string]string{"Location": "https://x.example/?access=t", "Referrer-Policy": "no-referrer", "cache-control": "no-store"}})
	if out.StatusCode != 303 || out.Headers["location"] != "https://x.example/?access=t" || out.Headers["referrer-policy"] != "no-referrer" || out.Headers["cache-control"] != "no-store" {
		t.Fatalf("%+v", out)
	}
}

func TestALegacyInstanceIsOpenedAtTheParsedAddressAsASignedOneIs(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	a.deployed("default", runs.Running, "https://legacy.example/a b?access=tok0123456789", nil)
	r, headers := a.open("/demos/plain/open", admin)
	if r.Status != 303 || headers["location"] != "https://legacy.example/a%20b?access=tok0123456789" {
		t.Fatalf("%d %q: the Location is not what url.Parse made of the stored address", r.Status, headers["location"])
	}
}

type stalledSigner struct{}

func (stalledSigner) Sign(ctx context.Context, _ *kms.SignInput, _ ...func(*kms.Options)) (*kms.SignOutput, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (stalledSigner) GetPublicKey(context.Context, *kms.GetPublicKeyInput, ...func(*kms.Options)) (*kms.GetPublicKeyOutput, error) {
	return nil, errors.New("not used")
}

func TestAStalledKMSMakesTheOpenAnswerLinkUnavailableAtTheCallTimeout(t *testing.T) {
	old := accesslink.CallTimeout
	accesslink.CallTimeout = 50 * time.Millisecond
	defer func() { accesslink.CallTimeout = old }()
	a := newApp(t)
	admin := a.token()
	a.deployed("default", runs.Running, "https://x.example/", &runs.ApplyResult{SignedLinks: true})
	a.Services.Signer = stalledSigner{}
	began := time.Now()
	r, _ := a.open("/demos/plain/open", admin)
	if r.Status != 502 || errorCode(r) != "link_unavailable" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("took %s with a 50ms limit", took)
	}
}
