package runs_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"launchpad/internal/apperr"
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
	// The limit is the demo's own. Another demo that is valid still launches, and an invalid one is
	// refused for its own reason.
	withCreds(t, env, ann.Email)
	if _, err := runs.RequestNewInstance(ctx, env.Services, "pims", "", ann.Email); err != nil {
		t.Fatalf("another demo was refused: %v", err)
	}
	_, err = runs.RequestNewInstance(ctx, env.Services, "bad", "", ann.Email)
	wantAPIError(t, err, 409, "invalid_demo")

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

func TestInstancesInEveryStatusCountTowardTheLimit(t *testing.T) {
	env := fixture(t)
	failed := newInstance(t, env, "plain", "")
	tearing := newInstance(t, env, "plain", "")
	launching, err := runs.RequestNewInstance(ctx, env.Services, "plain", "", ann.Email)
	if err != nil {
		t.Fatal(err)
	}
	newInstance(t, env, "plain", "")
	newInstance(t, env, "plain", "")
	if ok, err := runs.Finish(ctx, env.Services, failed, rawOf(t, env, failed).RunID, runs.LaunchFailed, runs.Outcome{Error: "x"}); !ok || err != nil {
		t.Fatalf("%v, %v", ok, err)
	}
	if _, err := runs.RequestTeardown(ctx, env.Services, tearing, ann); err != nil {
		t.Fatal(err)
	}
	if rawOf(t, env, runs.Target{Demo: "plain", Instance: launching.Instance}).Status != runs.Launching {
		t.Fatal("one instance should still be launching")
	}
	_, err = runs.RequestNewInstance(ctx, env.Services, "plain", "", ann.Email)
	wantAPIError(t, err, 409, "too_many_instances")
}

// hooked wraps the table so that a test can act at the moment of a call, as another request would.
type hooked struct {
	db.DB
	beforeGet  func(pk, sk string)
	beforePut  func(item db.Item)
	afterPut   func()
	onQuery    func()
	deleteFail error
	puts       atomic.Int32
}

func (h *hooked) Get(c context.Context, pk, sk string) (db.Item, error) {
	if h.beforeGet != nil {
		h.beforeGet(pk, sk)
	}
	return h.DB.Get(c, pk, sk)
}

func (h *hooked) Put(c context.Context, item db.Item, cond db.Cond) error {
	h.puts.Add(1)
	if h.beforePut != nil {
		h.beforePut(item)
	}
	err := h.DB.Put(c, item, cond)
	if err == nil && h.afterPut != nil {
		h.afterPut()
	}
	return err
}

// Query reads first and then runs onQuery, so a test can hold a caller back after it has read.
func (h *hooked) Query(c context.Context, pk, skPrefix string) ([]db.Item, error) {
	items, err := h.DB.Query(c, pk, skPrefix)
	if h.onQuery != nil {
		h.onQuery()
	}
	return items, err
}

func (h *hooked) Delete(c context.Context, pk, sk string, cond db.Cond) error {
	if h.deleteFail != nil {
		return h.deleteFail
	}
	return h.DB.Delete(c, pk, sk, cond)
}

// install puts the wrapper in front of the table and returns the table itself.
func (h *hooked) install(env *testenv.Env) db.DB {
	h.DB = env.Services.DB
	env.Services.DB = h
	return h.DB
}

func putState(t *testing.T, inner db.DB, st runs.State) {
	t.Helper()
	item, err := db.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := inner.Put(ctx, item, nil); err != nil {
		t.Fatal(err)
	}
}

// fillAllButOne makes a demo that has room for one more instance.
func fillAllButOne(t *testing.T, env *testenv.Env) {
	t.Helper()
	for i := 0; i < runs.MaxInstances-1; i++ {
		newInstance(t, env, "plain", "")
	}
}

func TestAFullDemoIsRefusedBeforeAnythingIsWritten(t *testing.T) {
	env := fixture(t)
	for i := 0; i < runs.MaxInstances; i++ {
		newInstance(t, env, "plain", "")
	}
	h := &hooked{}
	h.install(env)
	_, err := runs.RequestNewInstance(ctx, env.Services, "plain", "", ann.Email)
	wantAPIError(t, err, 409, "too_many_instances")
	if h.puts.Load() != 0 {
		t.Fatalf("%d writes before a full demo was refused", h.puts.Load())
	}
}

func TestALaunchThatFindsTheDemoFullAfterItWritesTakesItselfBack(t *testing.T) {
	env := fixture(t)
	fillAllButOne(t, env)
	h := &hooked{}
	inner := h.install(env)
	// Another launch writes its item just after ours, so the demo is over the limit when ours counts.
	h.afterPut = func() {
		putState(t, inner, runs.State{PK: "DEMO#plain", SK: "STATE#aaaaaa", Status: runs.Launching, RunID: "rival", LaunchedBy: bob.Email})
	}
	env.Lambda.Clear()

	_, err := runs.RequestNewInstance(ctx, env.Services, "plain", "late", ann.Email)
	wantAPIError(t, err, 409, "too_many_instances")

	all, err := runs.Instances(ctx, env.Services, "plain")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != runs.MaxInstances {
		t.Fatalf("%d instances, want %d", len(all), runs.MaxInstances)
	}
	for _, st := range all {
		if st.Label == "late" {
			t.Fatalf("the instance that did not fit is still there: %+v", st)
		}
	}
	if len(env.Lambda.Calls()) != 0 {
		t.Fatal("a runner was started for an instance that was taken back")
	}
	if got := strings.Count(env.Emitted(), `"DemoLaunchRequested":1`); got != runs.MaxInstances-1 {
		t.Fatalf("%d launches were counted, want %d: %s", got, runs.MaxInstances-1, env.Emitted())
	}
}

func TestAnInstanceThatCannotBeTakenBackEndsFailedAndNothingRunsAgainUntilThereIsRoom(t *testing.T) {
	env := fixture(t)
	fillAllButOne(t, env)
	h := &hooked{deleteFail: errors.New("the table is down")}
	inner := h.install(env)
	h.afterPut = func() {
		putState(t, inner, runs.State{PK: "DEMO#plain", SK: "STATE#aaaaaa", Status: runs.Running, RunID: "rival", LaunchedBy: bob.Email})
	}
	env.Lambda.Clear()

	_, err := runs.RequestNewInstance(ctx, env.Services, "plain", "stuck", ann.Email)
	wantAPIError(t, err, 409, "too_many_instances")
	if len(env.Lambda.Calls()) != 0 {
		t.Fatal("a runner was started")
	}
	all, err := runs.Instances(ctx, env.Services, "plain")
	if err != nil || len(all) != runs.MaxInstances+1 {
		t.Fatalf("%d instances, %v", len(all), err)
	}
	var stuck runs.State
	for _, st := range all {
		if st.Label == "stuck" {
			stuck = st
		}
	}
	// It is not left launching, which nothing can tear down.
	if stuck.Status != runs.LaunchFailed || !strings.Contains(stuck.Error, "no room") {
		t.Fatalf("state %+v", stuck)
	}

	// With the demo over the limit, no instance of it is run again. It can be torn down.
	h.deleteFail = nil
	target := runs.Target{Demo: "plain", Instance: stuck.Instance()}
	_, err = runs.RequestLaunch(ctx, env.Services, target, ann.Email)
	wantAPIError(t, err, 409, "too_many_instances")
	if _, err := runs.RequestTeardown(ctx, env.Services, target, ann); err != nil {
		t.Fatal(err)
	}
	if ok, err := runs.FinishGone(ctx, env.Services, target, rawOf(t, env, target).RunID); !ok || err != nil {
		t.Fatalf("%v, %v", ok, err)
	}
	if _, err := runs.RequestNewInstance(ctx, env.Services, "plain", "", ann.Email); err == nil {
		t.Fatal("one instance too many is still there, so the demo is still full")
	}
}

func TestLaunchesAtTheSameMomentNeverLeaveMoreThanTheLimit(t *testing.T) {
	env := fixture(t)
	const racers = 12
	// Each launch is held after its first look at the instances until all of them have looked, so
	// every one of them has seen an empty demo and goes on to write.
	var arrived atomic.Int32
	release := make(chan struct{})
	h := &hooked{onQuery: func() {
		switch n := arrived.Add(1); {
		case n < racers:
			<-release
		case n == racers:
			close(release)
		}
	}}
	h.install(env)

	var wg sync.WaitGroup
	var mu sync.Mutex
	succeeded := 0
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := runs.RequestNewInstance(ctx, env.Services, "plain", "", ann.Email); err == nil {
				mu.Lock()
				succeeded++
				mu.Unlock()
			} else if appErr, ok := apperr.As(err); !ok || appErr.Code != "too_many_instances" {
				t.Errorf("unexpected error %v", err)
			}
		}()
	}
	wg.Wait()
	if h.puts.Load() != racers {
		t.Fatalf("%d of %d launches wrote, so they did not race", h.puts.Load(), racers)
	}

	all, err := runs.Instances(ctx, env.Services, "plain")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) > runs.MaxInstances {
		t.Fatalf("%d instances, the limit is %d", len(all), runs.MaxInstances)
	}
	// Every launch that was accepted is there, and has a runner. Every other left nothing behind.
	if len(all) != succeeded || len(env.Lambda.Calls()) != succeeded {
		t.Fatalf("%d accepted, %d instances, %d runners", succeeded, len(all), len(env.Lambda.Calls()))
	}
}

func TestANewInstanceNeverTakesTheItemOfAnotherThatAppearedFirst(t *testing.T) {
	env := fixture(t)
	h := &hooked{}
	inner := h.install(env)
	// Between the look and the write, something else is written at the key the new instance chose.
	h.beforePut = func(item db.Item) {
		var st runs.State
		if err := db.Unmarshal(item, &st); err != nil {
			t.Error(err)
			return
		}
		putState(t, inner, runs.State{PK: st.PK, SK: st.SK, Status: runs.LaunchFailed, RunID: "other", LaunchedBy: bob.Email, Label: "theirs", CreatedAt: 7})
	}
	_, err := runs.RequestNewInstance(ctx, env.Services, "plain", "mine", ann.Email)
	wantAPIError(t, err, 409, "not_launchable")
	all, err := runs.Instances(ctx, env.Services, "plain")
	if err != nil || len(all) != 1 || all[0].Label != "theirs" || all[0].LaunchedBy != bob.Email || all[0].Status != runs.LaunchFailed || all[0].RunID != "other" {
		t.Fatalf("%+v, %v", all, err)
	}
	if len(env.Lambda.Calls()) != 0 {
		t.Fatal("a runner was started")
	}
}

func TestANewInstanceNeverRetriesAFailedOneThatHasItsId(t *testing.T) {
	env := fixture(t)
	h := &hooked{}
	inner := h.install(env)
	// The id is free when it is chosen. By the time the launch reads it, a failed instance has it.
	var reads atomic.Int32
	h.beforeGet = func(pk, sk string) {
		if pk == "DEMO#plain" && strings.HasPrefix(sk, "STATE#") && reads.Add(1) == 2 {
			putState(t, inner, runs.State{PK: pk, SK: sk, Status: runs.LaunchFailed, RunID: "other", LaunchedBy: bob.Email, Label: "theirs"})
		}
	}
	_, err := runs.RequestNewInstance(ctx, env.Services, "plain", "mine", ann.Email)
	wantAPIError(t, err, 409, "not_launchable")
	all, err := runs.Instances(ctx, env.Services, "plain")
	if err != nil || len(all) != 1 || all[0].Label != "theirs" || all[0].RunID != "other" || all[0].LaunchedBy != bob.Email {
		t.Fatalf("%+v, %v", all, err)
	}
	if len(env.Lambda.Calls()) != 0 {
		t.Fatal("a runner was started")
	}
}

func TestARetryOfAnItemThatWasRemovedInBetweenDoesNotCreateIt(t *testing.T) {
	env := fixture(t)
	if _, err := runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), ann.Email); err != nil {
		t.Fatal(err)
	}
	if ok, err := runs.Finish(ctx, env.Services, runs.DefaultOf("plain"), raw(t, env, "plain").RunID, runs.LaunchFailed, runs.Outcome{Error: "x"}); !ok || err != nil {
		t.Fatalf("%v, %v", ok, err)
	}
	for i := 0; i < runs.MaxInstances-1; i++ {
		newInstance(t, env, "plain", "")
	}
	h := &hooked{}
	inner := h.install(env)
	// A teardown of the failed default finishes, and another instance takes its place, after the
	// retry read it and before it writes.
	h.beforePut = func(db.Item) {
		if err := inner.Delete(ctx, "DEMO#plain", "STATE", nil); err != nil {
			t.Error(err)
		}
		putState(t, inner, runs.State{PK: "DEMO#plain", SK: "STATE#bbbbbb", Status: runs.Running, RunID: "x", LaunchedBy: bob.Email})
	}
	env.Lambda.Clear()
	_, err := runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), ann.Email)
	wantAPIError(t, err, 409, "not_launchable")
	if raw(t, env, "plain") != nil {
		t.Fatal("the retry created an instance, past the check of the limit")
	}
	if len(env.Lambda.Calls()) != 0 {
		t.Fatal("a runner was started")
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
		"bidi override":   "a\u202eb",
		"zero width":      "\u200b",
		"line separator":  "a\u2028b",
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

func TestAKeyThatIsNotAnInstancesDoesNotCountAsOne(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	item, err := db.Marshal(map[string]any{"pk": "DEMO#plain", "sk": "STATEMENT", "status": runs.Running})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.Services.DB.Put(ctx, item, nil); err != nil {
		t.Fatal(err)
	}
	all, err := runs.Instances(ctx, env.Services, "plain")
	if err != nil || len(all) != 1 || all[0].Instance() != runs.Default {
		t.Fatalf("%+v, %v", all, err)
	}
}

func TestARetriedLegacyDefaultStillComesFirst(t *testing.T) {
	env := fixture(t)
	// A failed launch as the code from before instances wrote it: no createdAt.
	item, err := db.Marshal(map[string]any{
		"pk": "DEMO#plain", "sk": "STATE", "status": runs.LaunchFailed, "action": runs.Apply, "runId": "r1", "ref": testenv.SHA,
		"path": "demos/plain", "launchedBy": ann.Email, "credsOwner": ann.Email, "resumes": int64(0), "updatedAt": int64(5),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.Services.DB.Put(ctx, item, nil); err != nil {
		t.Fatal(err)
	}
	env.Advance(time.Hour)
	newInstance(t, env, "plain", "later")
	if _, err := runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), ann.Email); err != nil {
		t.Fatal(err)
	}
	all, err := runs.Instances(ctx, env.Services, "plain")
	if err != nil || len(all) != 2 || all[0].Instance() != runs.Default || all[0].CreatedAt != 0 || all[0].Status != runs.Launching {
		t.Fatalf("%+v, %v", all, err)
	}
}
