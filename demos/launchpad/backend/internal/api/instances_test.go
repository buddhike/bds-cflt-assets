package api_test

import (
	"strings"
	"testing"
	"time"

	"launchpad/internal/runs"
)

func instanceOf(t *testing.T, r reply) map[string]any {
	t.Helper()
	m, _ := r.body["state"].(map[string]any)
	if r.Status != 200 || m == nil {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	return m
}

func instancesOf(t *testing.T, r reply) []map[string]any {
	t.Helper()
	list, ok := r.body["instances"].([]any)
	if !ok {
		t.Fatalf("no instances: %v", r.body)
	}
	var out []map[string]any
	for _, v := range list {
		out = append(out, v.(map[string]any))
	}
	return out
}

func (a *app) demoInList(token, id string) map[string]any {
	a.t.Helper()
	for _, d := range a.call("GET", "/demos", nil, token).body["demos"].([]any) {
		if m := d.(map[string]any); m["id"] == id {
			return m
		}
	}
	a.t.Fatalf("no demo %q", id)
	return nil
}

// running finishes the launch of an instance, as the runner would.
func (a *app) running(demo, instance string) {
	a.t.Helper()
	target := runs.Target{Demo: demo, Instance: instance}
	run, err := runs.GetRaw(ctx, a.Services, target)
	if err != nil || run == nil {
		a.t.Fatalf("%v, %v", run, err)
	}
	if ok, err := runs.Finish(ctx, a.Services, target, run.RunID, runs.Running, runs.Outcome{URL: "http://x"}); !ok || err != nil {
		a.t.Fatalf("%v, %v", ok, err)
	}
	a.publish(target)
}

func TestInstancesAreLaunchedAndListedBesideTheDefault(t *testing.T) {
	a := newApp(t)
	token := a.token()

	r := a.call("POST", "/demos/plain/instances", map[string]any{"label": " for Acme "}, token)
	created := instanceOf(t, r)
	id, _ := created["instance"].(string)
	if !runs.ValidInstance(id) || id == runs.Default || created["label"] != "for Acme" || created["status"] != "launching" || created["canTearDown"] != true {
		t.Fatalf("state %v", created)
	}
	if _, ok := created["logTail"]; !ok {
		t.Error("the new instance's own view must carry the log")
	}
	if got := instancesOf(t, r); len(got) != 1 || got[0]["instance"] != id {
		t.Fatalf("instances %v", got)
	}

	// No default yet: a page from before instances sees a demo that is not deployed.
	listed := a.demoInList(token, "plain")
	if listed["state"] != nil || len(listed["instances"].([]any)) != 1 {
		t.Fatalf("listed %v", listed)
	}

	a.Advance(time.Minute)
	r = a.call("POST", "/demos/plain/launch", nil, token)
	if def := instanceOf(t, r); def["instance"] != runs.Default || def["status"] != "launching" {
		t.Fatalf("default %v", def)
	}
	// Oldest first: the instance made before the default one comes first.
	if got := instancesOf(t, r); len(got) != 2 || got[0]["instance"] != id || got[1]["instance"] != runs.Default {
		t.Fatalf("instances %v", got)
	}

	listed = a.demoInList(token, "plain")
	if state := listed["state"].(map[string]any); state["instance"] != runs.Default {
		t.Fatalf("the state of a listed demo is the default one: %v", state)
	}
	instances := listed["instances"].([]any)
	if len(instances) != 2 {
		t.Fatalf("listed %v", listed)
	}
	for _, v := range instances {
		if _, ok := v.(map[string]any)["logTail"]; ok {
			t.Error("the list must not carry the log")
		}
	}
	if other := a.demoInList(token, "pims"); other["state"] != nil || len(other["instances"].([]any)) != 0 {
		t.Fatalf("another demo %v", other)
	}
}

func TestOneInstanceIsReadWithItsLog(t *testing.T) {
	a := newApp(t)
	token := a.token()
	id := instanceOf(t, a.call("POST", "/demos/plain/instances", nil, token))["instance"].(string)
	a.call("POST", "/demos/plain/launch", nil, token)

	r := a.call("GET", "/demos/plain/instances/"+id, nil, token)
	if got := instanceOf(t, r); got["instance"] != id || got["logTail"] == nil {
		t.Fatalf("state %v", got)
	}
	if len(instancesOf(t, r)) != 2 {
		t.Fatalf("instances %v", r.body["instances"])
	}
	// Without an instance, the default one.
	if got := instanceOf(t, a.call("GET", "/demos/plain", nil, token)); got["instance"] != runs.Default {
		t.Fatalf("state %v", got)
	}
	if got := instanceOf(t, a.call("GET", "/demos/plain/instances/default", nil, token)); got["instance"] != runs.Default {
		t.Fatalf("state %v", got)
	}
}

func TestTheFieldsAPageFromBeforeInstancesReadsAreStillThere(t *testing.T) {
	a := newApp(t)
	token := a.token()
	state := instanceOf(t, a.call("POST", "/demos/plain/launch", nil, token))
	for _, field := range []string{"status", "url", "error", "logTail", "launchedBy", "updatedAt", "ref", "canTearDown", "canUpdate", "updateAvailable"} {
		if _, ok := state[field]; !ok {
			t.Errorf("the state has no %q", field)
		}
	}
}

func TestAnInstanceThatIsNotDeployedIsA404(t *testing.T) {
	a := newApp(t)
	token := a.token()
	a.call("POST", "/demos/plain/launch", nil, token)
	for _, c := range []struct{ method, path string }{
		{"GET", "/demos/plain/instances/abc123"},
		{"POST", "/demos/plain/instances/abc123/launch"},
		{"POST", "/demos/plain/instances/abc123/update"},
		{"POST", "/demos/plain/instances/abc123/teardown"},
		{"GET", "/demos/plain/instances/A"},
		{"POST", "/demos/plain/instances/a#b/teardown"},
		{"POST", "/demos/plain/instances/-x/update"},
		{"POST", "/demos/nope/instances"},
		{"GET", "/demos/nope/instances/abc123"},
	} {
		if r := a.call(c.method, c.path, nil, token); r.Status != 404 {
			t.Errorf("%s %s answered %d %v", c.method, c.path, r.Status, r.body)
		}
	}
	// Nothing was created by naming it.
	if got := a.demoInList(token, "plain")["instances"].([]any); len(got) != 1 {
		t.Fatalf("instances %v", got)
	}
	// Naming the default instance of a demo that has none is a 404 too. Only the route that names
	// no instance answers 200 with no state.
	if r := a.call("GET", "/demos/pims/instances/default", nil, token); r.Status != 404 {
		t.Fatalf("a default instance that is not deployed answered %d", r.Status)
	}
	if r := a.call("GET", "/demos/pims", nil, token); r.Status != 200 || r.body["state"] != nil {
		t.Fatalf("the demo without a default answered %d %v", r.Status, r.body)
	}
}

func TestAnInstanceIsUpdatedAndTornDownOnItsOwn(t *testing.T) {
	a := newApp(t)
	token := a.token()
	a.call("POST", "/demos/plain/launch", nil, token)
	a.running("plain", runs.Default)
	id := instanceOf(t, a.call("POST", "/demos/plain/instances", nil, token))["instance"].(string)
	a.running("plain", id)

	if r := a.call("POST", "/demos/plain/instances/"+id+"/update", nil, token); r.Status != 409 || errorCode(r) != "up_to_date" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	r := a.call("POST", "/demos/plain/instances/"+id+"/teardown", nil, token)
	if got := instanceOf(t, r); got["instance"] != id || got["status"] != "tearing_down" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	for _, in := range instancesOf(t, r) {
		want := "running"
		if in["instance"] == id {
			want = "tearing_down"
		}
		if in["status"] != want {
			t.Errorf("%v is %v, want %s", in["instance"], in["status"], want)
		}
	}
	// Tearing down again is refused for that instance only.
	if r := a.call("POST", "/demos/plain/instances/"+id+"/teardown", nil, token); r.Status != 409 || errorCode(r) != "not_tearable" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if r := a.call("POST", "/demos/plain/teardown", nil, token); r.Status != 200 {
		t.Fatalf("the default instance answered %d %v", r.Status, r.body)
	}
}

func TestAFailedInstanceIsRetriedByItsOwnRoute(t *testing.T) {
	a := newApp(t)
	token := a.token()
	id := instanceOf(t, a.call("POST", "/demos/plain/instances", map[string]any{"label": "keep"}, token))["instance"].(string)
	target := runs.Target{Demo: "plain", Instance: id}
	run, _ := runs.GetRaw(ctx, a.Services, target)
	if ok, err := runs.Finish(ctx, a.Services, target, run.RunID, runs.LaunchFailed, runs.Outcome{Error: "boom"}); !ok || err != nil {
		t.Fatalf("%v, %v", ok, err)
	}
	r := a.call("POST", "/demos/plain/instances/"+id+"/launch", nil, token)
	if got := instanceOf(t, r); got["instance"] != id || got["status"] != "launching" || got["label"] != "keep" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if r := a.call("POST", "/demos/plain/instances/"+id+"/launch", nil, token); r.Status != 409 || errorCode(r) != "not_launchable" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
}

func TestTheLimitAndTheLabelAreEnforced(t *testing.T) {
	a := newApp(t)
	token := a.token()
	for name, body := range map[string]any{
		"a number":  map[string]any{"label": 7},
		"too long":  map[string]any{"label": strings.Repeat("x", 41)},
		"a control": map[string]any{"label": "a\u0000b"},
	} {
		if r := a.call("POST", "/demos/plain/instances", body, token); r.Status != 400 || errorCode(r) != "invalid_label" {
			t.Errorf("%s: %d %v", name, r.Status, r.body)
		}
	}
	if r := a.call("POST", "/demos/plain/instances", map[string]any{"label": nil}, token); r.Status != 200 {
		t.Fatalf("a null label answered %d %v", r.Status, r.body)
	}
	for i := 1; i < runs.MaxInstances; i++ {
		if r := a.call("POST", "/demos/plain/instances", nil, token); r.Status != 200 {
			t.Fatalf("instance %d answered %d %v", i+1, r.Status, r.body)
		}
	}
	if r := a.call("POST", "/demos/plain/instances", nil, token); r.Status != 409 || errorCode(r) != "too_many_instances" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	if r := a.call("POST", "/demos/plain/launch", nil, token); r.Status != 409 || errorCode(r) != "too_many_instances" {
		t.Fatalf("the default instance got past the limit: %d %v", r.Status, r.body)
	}
}

func TestInstanceRoutesNeedASessionAndTheHeader(t *testing.T) {
	a := newApp(t)
	token := a.token()
	id := instanceOf(t, a.call("POST", "/demos/plain/instances", nil, token))["instance"].(string)
	for _, c := range []struct{ method, path string }{
		{"POST", "/demos/plain/instances"},
		{"GET", "/demos/plain/instances/" + id},
		{"POST", "/demos/plain/instances/" + id + "/launch"},
		{"POST", "/demos/plain/instances/" + id + "/update"},
		{"POST", "/demos/plain/instances/" + id + "/teardown"},
	} {
		if r := a.call(c.method, c.path, nil, ""); r.Status != 401 {
			t.Errorf("%s %s without a session answered %d", c.method, c.path, r.Status)
		}
		if c.method == "POST" {
			if r := a.call(c.method, c.path, nil, token, "x-launchpad", "0"); r.Status != 403 {
				t.Errorf("%s %s without the header answered %d", c.method, c.path, r.Status)
			}
		}
	}
	if r := a.call("DELETE", "/demos/plain/instances/"+id, nil, token); r.Status != 405 {
		t.Errorf("DELETE answered %d", r.Status)
	}
}
