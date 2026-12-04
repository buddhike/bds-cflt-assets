package runner_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"launchpad/internal/credentials"
	"launchpad/internal/runner"
	"launchpad/internal/runs"
)

func (f *fixture) stateOf(t runs.Target) *runs.State {
	state, err := runs.GetRaw(ctx, f.Services, t)
	if err != nil {
		panic(err)
	}
	return state
}

// launchInstance launches a new instance of a demo and returns the event the runner would get.
func (f *fixture) launchInstance(t *testing.T, demo string) runner.Event {
	t.Helper()
	const email = "ann@example.test"
	if demo == "pims" {
		if _, err := credentials.Save(ctx, f.Services, email, "KEY12345", "hunter2hunter2"); err != nil {
			t.Fatal(err)
		}
	}
	out, err := runs.RequestNewInstance(ctx, f.Services, demo, "", email)
	if err != nil {
		t.Fatal(err)
	}
	f.Lambda.Clear()
	target := runs.Target{Demo: demo, Instance: out.Instance}
	return runner.Event{DemoID: demo, Instance: out.Instance, RunID: f.stateOf(target).RunID}
}

func TestAnInstanceHasItsOwnTerraformStateAndItsOwnItem(t *testing.T) {
	f := newFixture(t)
	f.run(t, f.launch(t, "plain"), 900*time.Second)
	ev := f.launchInstance(t, "plain")
	target := ev.Target()

	if got := f.run(t, ev, 900*time.Second); got != "running" {
		t.Fatalf("result %q", got)
	}
	if st := f.stateOf(target); st.Status != runs.Running || st.URL != "http://demo.example" || st.Instance() != ev.Instance {
		t.Fatalf("state %+v", st)
	}
	if st := f.state("plain"); st.Status != runs.Running || st.Instance() != runs.Default {
		t.Fatalf("the default instance changed: %+v", st)
	}

	var inits []string
	for _, c := range f.calls() {
		if strings.HasPrefix(c, "terraform init") {
			inits = append(inits, c)
		}
	}
	if len(inits) != 2 ||
		!strings.Contains(inits[0], "-backend-config=key=demos/plain/terraform.tfstate") ||
		!strings.Contains(inits[1], "-backend-config=key=demos/plain/instances/"+ev.Instance+"/terraform.tfstate") {
		t.Fatalf("init calls %v", inits)
	}
	for _, c := range inits {
		if strings.Count(c, "-backend-config=key=") != 1 {
			t.Fatalf("init call %q", c)
		}
	}
}

func TestInstancesDoNotShareScratchDirectories(t *testing.T) {
	f := newFixture(t)
	f.run(t, f.launch(t, "plain"), 900*time.Second)
	ev := f.launchInstance(t, "plain")
	f.run(t, ev, 900*time.Second)

	for _, slug := range []string{"plain.default", "plain." + ev.Instance} {
		for _, dir := range []string{"src", "data"} {
			if info, err := os.Stat(filepath.Join(f.runner.Work, dir, slug)); err != nil || !info.IsDir() {
				t.Errorf("%s/%s: %v", dir, slug, err)
			}
		}
	}
	// The backend file of one is not in the source of the other.
	for _, slug := range []string{"plain.default", "plain." + ev.Instance} {
		if _, err := os.Stat(filepath.Join(f.runner.Work, "src", slug, "tf", "zz_launchpad_backend.tf")); err != nil {
			t.Errorf("%s: %v", slug, err)
		}
	}
}

func TestAnInstanceIsTaggedAndToldItsIdAndTheDefaultIsNot(t *testing.T) {
	f := newFixture(t)
	other := runs.Target{Demo: "pims", Instance: "abc123"}
	env, err := f.runner.BuildEnv(other, "0123abc", nil)
	if err != nil {
		t.Fatal(err)
	}
	if env["TF_VAR_launchpad_tags"] != `{"launchpad:demo":"pims","launchpad:instance":"abc123","launchpad:managed":"true"}` {
		t.Errorf("tags %s", env["TF_VAR_launchpad_tags"])
	}
	if env["TF_VAR_launchpad_instance_id"] != "abc123" || env["TF_VAR_launchpad_demo_id"] != "pims" {
		t.Errorf("env %v", env)
	}

	// The default keeps the tags it always had, so an update does not retag a running demo.
	def, err := f.runner.BuildEnv(runs.DefaultOf("pims"), "0123abc", nil)
	if err != nil {
		t.Fatal(err)
	}
	if def["TF_VAR_launchpad_tags"] != `{"launchpad:demo":"pims","launchpad:managed":"true"}` || def["TF_VAR_launchpad_instance_id"] != "default" {
		t.Errorf("env %v", def)
	}
	if def["TF_DATA_DIR"] == env["TF_DATA_DIR"] {
		t.Errorf("both use %s", def["TF_DATA_DIR"])
	}
}

func TestTearingDownOneInstanceLeavesTheOthersAlone(t *testing.T) {
	f := newFixture(t)
	f.run(t, f.launch(t, "plain"), 900*time.Second)
	ev := f.launchInstance(t, "plain")
	f.run(t, ev, 900*time.Second)

	if _, err := runs.RequestTeardown(ctx, f.Services, ev.Target(), ann); err != nil {
		t.Fatal(err)
	}
	f.Lambda.Clear()
	f.install("ok", "http://demo.example")
	destroy := runner.Event{DemoID: "plain", Instance: ev.Instance, RunID: f.stateOf(ev.Target()).RunID}
	if got := f.run(t, destroy, 900*time.Second); got != "destroyed" {
		t.Fatalf("result %q", got)
	}
	if f.stateOf(ev.Target()) != nil {
		t.Fatal("the instance is still there")
	}
	if st := f.state("plain"); st == nil || st.Status != runs.Running {
		t.Fatalf("the default instance was affected: %+v", st)
	}
	last := f.calls()
	var destroys []string
	for _, c := range last {
		if strings.HasPrefix(c, "terraform destroy") {
			destroys = append(destroys, c)
		}
	}
	if len(destroys) != 1 {
		t.Fatalf("calls %v", last)
	}
}

func TestAnInvocationOfAnInstanceResumesTheSameInstance(t *testing.T) {
	f := newFixture(t)
	f.install("slow", "")
	f.runner.Reserve, f.runner.MinUseful, f.runner.Grace = 0, 0, 5*time.Second
	ev := f.launchInstance(t, "plain")
	if got := f.run(t, ev, 100*time.Millisecond); got != "resumed" {
		t.Fatalf("result %q", got)
	}
	calls := f.Lambda.Calls()
	if len(calls) != 1 || calls[0].Payload["instance"] != ev.Instance || calls[0].Payload["demoId"] != "plain" || calls[0].Payload["resumes"] != float64(1) {
		t.Fatalf("resume %+v", calls)
	}
}

func TestAnEventWithoutAnInstanceIsForTheDefault(t *testing.T) {
	f := newFixture(t)
	ev := f.launch(t, "plain")
	if ev.Instance != "" || ev.Target().ID() != runs.Default {
		t.Fatalf("event %+v", ev)
	}
	if got := f.run(t, ev, 900*time.Second); got != "running" {
		t.Fatalf("result %q", got)
	}
}

func TestAnEventForAnInstanceThatIsNotThereOrNotValidDoesNothing(t *testing.T) {
	f := newFixture(t)
	// The default instance is launching, and the run id below is its own. If an event for another
	// instance were read as an event for the default, the runner would run it.
	ev := f.launch(t, "plain")
	for _, instance := range []string{"abc123", "../x", "a#b", "A"} {
		if got := f.run(t, runner.Event{DemoID: "plain", Instance: instance, RunID: ev.RunID}, time.Hour); got != "stale" {
			t.Errorf("%q: %q", instance, got)
		}
	}
	if len(f.calls()) != 0 {
		t.Fatalf("Terraform was run: %v", f.calls())
	}
	if st := f.state("plain"); st.Status != runs.Launching || st.RunID != ev.RunID {
		t.Fatalf("the default instance changed: %+v", st)
	}
}

func TestTheLogNamesTheInstance(t *testing.T) {
	f := newFixture(t)
	ev := f.launchInstance(t, "plain")
	f.run(t, ev, 900*time.Second)
	if tail := f.stateOf(ev.Target()).LogTail; !strings.Contains(tail, "applying plain instance "+ev.Instance+" at") {
		t.Fatalf("log tail %q", tail)
	}
	f.run(t, f.launch(t, "pims"), 900*time.Second)
	if tail := f.state("pims").LogTail; !strings.Contains(tail, "applying pims at") {
		t.Fatalf("log tail %q", tail)
	}
}
