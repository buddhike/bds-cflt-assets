package api_test

import (
	"strings"
	"testing"

	"launchpad/internal/runs"
)

const publishBase = "/demos/plain/instances/"

// hide is an instance as the runner leaves it before an admin publishes it.
func (a *app) hide(t *testing.T, token string, target runs.Target) {
	t.Helper()
	if r := a.call("POST", publishBase+target.ID()+"/unpublish", nil, token); r.Status != 200 {
		t.Fatalf("unpublish: %d %v", r.Status, r.body)
	}
}

func TestAMemberSeesNoUnpublishedInstanceAnywhere(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	user := a.userToken(ana)
	target := a.deployed("default", runs.Running, "https://x.example/", &runs.ApplyResult{SignedLinks: true})
	a.hide(t, admin, target)

	// The list, the demo and the instance routes.
	if got := instancesOf(t, a.call("GET", "/demos/plain", nil, user)); len(got) != 0 {
		t.Fatalf("a member sees %v", got)
	}
	if r := a.call("GET", "/demos/plain", nil, user); r.Status != 200 || r.body["state"] != nil {
		t.Fatalf("state %v", r.body)
	}
	if got := a.demoInList(user, "plain"); got["state"] != nil || len(got["instances"].([]any)) != 0 {
		t.Fatalf("list %v", got)
	}
	if r := a.call("GET", "/demos/plain/instances/default", nil, user); r.Status != 404 {
		t.Fatalf("instance route: %d %v", r.Status, r.body)
	}
	// The admin still sees it, and what it is.
	view := instanceOf(t, a.call("GET", "/demos/plain", nil, admin))
	if view["published"] != false || view["canPublish"] != true {
		t.Fatalf("admin view %v", view)
	}

	if r := a.call("POST", publishBase+"default/publish", nil, admin); r.Status != 200 {
		t.Fatalf("publish: %d %v", r.Status, r.body)
	}
	if got := instanceOf(t, a.call("GET", "/demos/plain", nil, user)); got["published"] != true || got["canPublish"] != false {
		t.Fatalf("member view %v", got)
	}
	if got := instanceOf(t, a.call("GET", "/demos/plain", nil, admin)); got["published"] != true || got["canPublish"] != false {
		t.Fatalf("admin view %v", got)
	}
}

func TestAMemberCannotOpenAnUnpublishedInstanceAndNoLinkIsMade(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	user := a.userToken(ana)
	target := a.deployed("default", runs.Running, "https://x.example/", &runs.ApplyResult{SignedLinks: true})
	a.hide(t, admin, target)

	for _, path := range []string{"/demos/plain/open", "/demos/plain/instances/default/open"} {
		if r := a.call("GET", path, nil, user); r.Status != 404 {
			t.Errorf("%s: %d %v", path, r.Status, r.body)
		}
	}
	if n := len(a.Signer.Calls()); n != 0 {
		t.Fatalf("%d links were made", n)
	}
	if strings.Contains(a.Emitted(), "DemoOpened") {
		t.Fatalf("an open was counted: %s", a.Emitted())
	}
	// The admin may open it to prepare it.
	if r, headers := a.open("/demos/plain/open", admin); r.Status != 303 || headers["location"] == "" {
		t.Fatalf("admin: %d %v", r.Status, r.body)
	}
	a.publish(target)
	if r, _ := a.open("/demos/plain/open", user); r.Status != 303 {
		t.Fatalf("member after publish: %d %v", r.Status, r.body)
	}
}

func TestInstancesMixPublishedAndUnpublishedAndAMemberSeesTheFormer(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	user := a.userToken(ana)
	a.deployed("default", runs.Running, "https://one.example/", &runs.ApplyResult{SignedLinks: true})
	second := a.deployed("a1b2c3", runs.Running, "https://two.example/", &runs.ApplyResult{SignedLinks: true})
	a.hide(t, admin, second)

	if got := instancesOf(t, a.call("GET", "/demos/plain", nil, user)); len(got) != 1 || got[0]["instance"] != "default" {
		t.Fatalf("a member sees %v", got)
	}
	if got := instancesOf(t, a.call("GET", "/demos/plain", nil, admin)); len(got) != 2 {
		t.Fatalf("the admin sees %v", got)
	}
	if r := a.call("GET", "/demos/plain/instances/a1b2c3", nil, user); r.Status != 404 {
		t.Fatalf("hidden instance: %d", r.Status)
	}
	if r := a.call("GET", "/demos/plain/instances/default", nil, user); r.Status != 200 {
		t.Fatalf("published instance: %d", r.Status)
	}
}

func TestPublishRefusesAnInstanceThatIsNotRunning(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	a.deployed("default", runs.Launching, "", nil)
	r := a.call("POST", publishBase+"default/publish", nil, admin)
	if r.Status != 409 || errorCode(r) != "not_publishable" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if r := a.call("POST", publishBase+"nope00/publish", nil, admin); r.Status != 404 {
		t.Fatalf("not deployed: %d", r.Status)
	}
}

func TestTheTeardownRequestHidesTheInstanceFromMembersAtOnce(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	user := a.userToken(ana)
	a.deployed("default", runs.Running, "https://x.example/", &runs.ApplyResult{SignedLinks: true})
	withKey := a.call("PUT", "/credentials", map[string]string{"apiKey": "KEY12345", "apiSecret": "secretsecret"}, admin)
	if withKey.Status != 200 {
		t.Fatal(withKey.Status, withKey.body)
	}
	if r := a.call("POST", "/demos/plain/teardown", nil, admin); r.Status != 200 {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if r := a.call("GET", "/demos/plain/instances/default", nil, user); r.Status != 404 {
		t.Fatalf("%d %v", r.Status, r.body)
	}
}
