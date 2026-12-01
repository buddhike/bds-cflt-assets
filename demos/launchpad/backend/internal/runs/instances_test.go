package runs_test

import (
	"strings"
	"testing"
	"time"

	"launchpad/internal/db"
	"launchpad/internal/runs"
	"launchpad/internal/testenv"
)

func rawOf(t *testing.T, env *testenv.Env, target runs.Target) *runs.State {
	t.Helper()
	state, err := runs.GetRaw(ctx, env.Services, target)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// newInstance launches a new instance and finishes the launch.
func newInstance(t *testing.T, env *testenv.Env, demo, label string) runs.Target {
	t.Helper()
	out, err := runs.RequestNewInstance(ctx, env.Services, demo, label, ann.Email)
	if err != nil {
		t.Fatal(err)
	}
	target := runs.Target{Demo: demo, Instance: out.Instance}
	run := rawOf(t, env, target).RunID
	if ok, err := runs.Finish(ctx, env.Services, target, run, runs.Running, runs.Outcome{URL: "http://x"}); !ok || err != nil {
		t.Fatalf("finish: %v, %v", ok, err)
	}
	return target
}

func TestANewInstanceGetsAnIdOfItsOwnAndTheRunnerIsToldWhich(t *testing.T) {
	env := fixture(t)
	out, err := runs.RequestNewInstance(ctx, env.Services, "plain", "  for Acme  ", ann.Email)
	if err != nil {
		t.Fatal(err)
	}
	if !runs.ValidInstance(out.Instance) || out.Instance == runs.Default || len(out.Instance) != 6 {
		t.Fatalf("instance %q", out.Instance)
	}
	if out.Label != "for Acme" || out.Status != runs.Launching || out.CreatedAt != env.Now() {
		t.Fatalf("state %+v", out)
	}
	target := runs.Target{Demo: "plain", Instance: out.Instance}
	state := rawOf(t, env, target)
	if state.PK != "DEMO#plain" || state.SK != "STATE#"+out.Instance || state.Instance() != out.Instance {
		t.Fatalf("keys %q %q", state.PK, state.SK)
	}
	calls := env.Lambda.Calls()
	if len(calls) != 1 || calls[0].Payload["demoId"] != "plain" || calls[0].Payload["instance"] != out.Instance || calls[0].Payload["runId"] != state.RunID {
		t.Fatalf("invocation %+v", calls)
	}
	if raw(t, env, "plain") != nil {
		t.Fatal("a new instance must not touch the default one")
	}
}

func TestTheDefaultInstanceKeepsTheKeysItHadBeforeInstancesExisted(t *testing.T) {
	env := fixture(t)
	// An item as the code from before instances wrote it: no label, no createdAt.
	old := map[string]any{
		"pk": "DEMO#plain", "sk": "STATE", "status": runs.Running, "action": runs.Apply, "runId": "r1", "ref": testenv.SHA,
		"path": "demos/plain", "launchedBy": ann.Email, "credsOwner": ann.Email, "url": "http://old", "resumes": int64(0), "updatedAt": int64(5),
	}
	item, err := db.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.Services.DB.Put(ctx, item, nil); err != nil {
		t.Fatal(err)
	}

	got := raw(t, env, "plain")
	if got == nil || got.Instance() != runs.Default || got.Label != "" || got.CreatedAt != 0 || got.URL != "http://old" {
		t.Fatalf("state %+v", got)
	}
	if runs.DefaultOf("plain").StateKey() != "demos/plain/terraform.tfstate" || (runs.Target{Demo: "plain"}).StateKey() != "demos/plain/terraform.tfstate" {
		t.Fatal("the default instance must keep its Terraform state key")
	}
	if _, err := runs.RequestTeardown(ctx, env.Services, runs.DefaultOf("plain"), ann); err != nil {
		t.Fatal(err)
	}
	if ok, err := runs.FinishGone(ctx, env.Services, runs.DefaultOf("plain"), raw(t, env, "plain").RunID); !ok || err != nil {
		t.Fatalf("%v, %v", ok, err)
	}
}

func TestInstancesAreIndependent(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	env.Advance(time.Minute)
	first := newInstance(t, env, "plain", "one")
	env.Advance(time.Minute)
	second := newInstance(t, env, "plain", "two")

	// Tearing one down leaves the others as they are.
	if _, err := runs.RequestTeardown(ctx, env.Services, first, ann); err != nil {
		t.Fatal(err)
	}
	if got := rawOf(t, env, first); got.Status != runs.TearingDown {
		t.Fatalf("first %+v", got)
	}
	if got := rawOf(t, env, second); got.Status != runs.Running {
		t.Fatalf("second %+v", got)
	}
	if got := raw(t, env, "plain"); got.Status != runs.Running {
		t.Fatalf("default %+v", got)
	}

	// A run of one cannot be finished by the run id of another.
	if ok, err := runs.Finish(ctx, env.Services, second, rawOf(t, env, first).RunID, runs.Running, runs.Outcome{}); ok || err != nil {
		t.Fatalf("the run of another instance finished it: %v, %v", ok, err)
	}
	if ok, err := runs.FinishGone(ctx, env.Services, first, rawOf(t, env, first).RunID); !ok || err != nil {
		t.Fatalf("%v, %v", ok, err)
	}

	// Each can be updated on its own.
	push(env, pushed)
	if _, err := runs.RequestUpdate(ctx, env.Services, second, ann); err != nil {
		t.Fatal(err)
	}
	if got := rawOf(t, env, second); got.Status != runs.Updating || got.Ref != newSHA {
		t.Fatalf("second %+v", got)
	}
	if got := raw(t, env, "plain"); got.Status != runs.Running || got.Ref != testenv.SHA {
		t.Fatalf("default %+v", got)
	}
}

func TestInstancesAreListedOldestFirst(t *testing.T) {
	env := fixture(t)
	env.Advance(time.Minute)
	a := newInstance(t, env, "plain", "a")
	env.Advance(time.Minute)
	b := newInstance(t, env, "plain", "b")
	env.Advance(time.Minute)
	launched(t, env, "plain", ann.Email) // the default, launched last

	all, err := runs.InstancesFor(ctx, env.Services, []string{"plain", "pims"})
	if err != nil {
		t.Fatal(err)
	}
	if len(all["pims"]) != 0 {
		t.Fatalf("pims %+v", all["pims"])
	}
	var got []string
	for _, p := range all["plain"] {
		got = append(got, p.Instance)
	}
	if want := []string{a.Instance, b.Instance, runs.Default}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order %v, want %v", got, want)
	}
}

func TestADemoHasAtMostFiveInstances(t *testing.T) {
	env := fixture(t)
	var targets []runs.Target
	for i := 0; i < runs.MaxInstances; i++ {
		targets = append(targets, newInstance(t, env, "plain", ""))
	}
	_, err := runs.RequestNewInstance(ctx, env.Services, "plain", "", ann.Email)
	wantAPIError(t, err, 409, "too_many_instances")
	// The default instance counts too.
	_, err = runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), ann.Email)
	wantAPIError(t, err, 409, "too_many_instances")
	// Other demos are not affected.
	if _, err := runs.RequestNewInstance(ctx, env.Services, "bad", "", ann.Email); err == nil {
		t.Fatal("an invalid demo must still be refused")
	}

	// A torn down instance makes room.
	if _, err := runs.RequestTeardown(ctx, env.Services, targets[0], ann); err != nil {
		t.Fatal(err)
	}
	if ok, err := runs.FinishGone(ctx, env.Services, targets[0], rawOf(t, env, targets[0]).RunID); !ok || err != nil {
		t.Fatalf("%v, %v", ok, err)
	}
	if _, err := runs.RequestNewInstance(ctx, env.Services, "plain", "", ann.Email); err != nil {
		t.Fatal(err)
	}
}

func TestOnlyTheDefaultInstanceCanBeCreatedByName(t *testing.T) {
	env := fixture(t)
	_, err := runs.RequestLaunch(ctx, env.Services, runs.Target{Demo: "plain", Instance: "abc123"}, ann.Email)
	wantAPIError(t, err, 404, "")
	if state := rawOf(t, env, runs.Target{Demo: "plain", Instance: "abc123"}); state != nil {
		t.Fatalf("created %+v", state)
	}
	if _, err := runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), ann.Email); err != nil {
		t.Fatal(err)
	}
}

func TestAFailedInstanceCanBeRetriedAndKeepsItsLabelAndPlace(t *testing.T) {
	env := fixture(t)
	out, err := runs.RequestNewInstance(ctx, env.Services, "plain", "keep me", ann.Email)
	if err != nil {
		t.Fatal(err)
	}
	target := runs.Target{Demo: "plain", Instance: out.Instance}
	first := rawOf(t, env, target)
	if ok, _ := runs.Finish(ctx, env.Services, target, first.RunID, runs.LaunchFailed, runs.Outcome{Error: "boom"}); !ok {
		t.Fatal("finish")
	}
	env.Advance(time.Hour)
	if _, err := runs.RequestLaunch(ctx, env.Services, target, bob.Email); err != nil {
		t.Fatal(err)
	}
	again := rawOf(t, env, target)
	if again.RunID == first.RunID || again.Status != runs.Launching || again.Label != "keep me" || again.CreatedAt != first.CreatedAt || again.LaunchedBy != bob.Email {
		t.Fatalf("retry %+v, first %+v", again, first)
	}
	// An instance that is not failed cannot be launched again.
	_, err = runs.RequestLaunch(ctx, env.Services, target, bob.Email)
	wantAPIError(t, err, 409, "not_launchable")
}

func TestALabelIsTrimmedAndBounded(t *testing.T) {
	env := fixture(t)
	for name, label := range map[string]string{
		"too long":        strings.Repeat("x", 41),
		"control":         "a\x00b",
		"newline":         "a\nb",
		"multibyte count": strings.Repeat("é", 41),
	} {
		_, err := runs.RequestNewInstance(ctx, env.Services, "plain", label, ann.Email)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		wantAPIError(t, err, 400, "invalid_label")
	}
	if len(env.Lambda.Calls()) != 0 {
		t.Fatal("a refused label must not start a run")
	}
	if out, err := runs.RequestNewInstance(ctx, env.Services, "plain", strings.Repeat("é", 40), ann.Email); err != nil || out.Label != strings.Repeat("é", 40) {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestAnInstanceIdThatLaunchpadCouldNotHaveMadeFindsNothing(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	for _, id := range []string{"a#b", "../x", "A", "-a", strings.Repeat("a", 16), "a b"} {
		target := runs.Target{Demo: "plain", Instance: id}
		if state := rawOf(t, env, target); state != nil {
			t.Errorf("%q found %+v", id, state)
		}
		_, err := runs.RequestTeardown(ctx, env.Services, target, ann)
		wantAPIError(t, err, 404, "")
		_, err = runs.RequestUpdate(ctx, env.Services, target, ann)
		wantAPIError(t, err, 404, "")
		_, err = runs.RequestLaunch(ctx, env.Services, target, ann.Email)
		wantAPIError(t, err, 404, "")
	}
}

func TestTheTerraformStateAndTheScratchNameOfEachInstanceDiffer(t *testing.T) {
	a, b := runs.Target{Demo: "pims", Instance: "abc123"}, runs.Target{Demo: "pims", Instance: "def456"}
	if a.StateKey() != "demos/pims/instances/abc123/terraform.tfstate" || a.StateKey() == b.StateKey() || a.StateKey() == runs.DefaultOf("pims").StateKey() {
		t.Fatalf("%q %q", a.StateKey(), b.StateKey())
	}
	if a.Slug() == b.Slug() || a.Slug() == runs.DefaultOf("pims").Slug() || runs.DefaultOf("pims").Slug() != (runs.Target{Demo: "pims"}).Slug() {
		t.Fatalf("%q %q %q", a.Slug(), b.Slug(), runs.DefaultOf("pims").Slug())
	}
}
