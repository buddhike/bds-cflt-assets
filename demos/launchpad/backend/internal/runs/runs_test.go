package runs_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"launchpad/internal/apperr"
	"launchpad/internal/catalog"
	"launchpad/internal/credentials"
	"launchpad/internal/db"
	"launchpad/internal/runs"
	"launchpad/internal/testenv"
	"launchpad/internal/users"
)

var ctx = context.Background()

var (
	ann  = &users.User{Email: "ann@example.test", Role: users.Admin} // the one who launches, so the admin
	bob  = &users.User{Email: "bob@example.test", Role: "user"}
	boss = &users.User{Email: "boss@example.test", Role: users.Admin}
)

func fixture(t *testing.T) *testenv.Env {
	env := testenv.New(t)
	env.GitHub.AddRepo(map[string]string{
		"demos/pims/tf/main.tf": testenv.CloudTF, "demos/plain/tf/main.tf": testenv.GoodTF, "demos/bad/tf/main.tf": "",
	})
	if _, err := catalog.Refresh(ctx, env.Services); err != nil {
		t.Fatal(err)
	}
	return env
}

func withCreds(t *testing.T, env *testenv.Env, email string) {
	t.Helper()
	if _, err := credentials.Save(ctx, env.Services, email, "KEY12345", "secretsecret"); err != nil {
		t.Fatal(err)
	}
}

func wantAPIError(t *testing.T, err error, status int, code string) {
	t.Helper()
	appErr, ok := apperr.As(err)
	if !ok || appErr.Status != status || (code != "" && appErr.Code != code) {
		t.Fatalf("got %v, want %d %s", err, status, code)
	}
}

func raw(t *testing.T, env *testenv.Env, demo string) *runs.State {
	t.Helper()
	state, err := runs.GetRaw(ctx, env.Services, runs.DefaultOf(demo))
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func launched(t *testing.T, env *testenv.Env, demo, email string) string {
	t.Helper()
	if _, err := runs.RequestLaunch(ctx, env.Services, runs.DefaultOf(demo), email); err != nil {
		t.Fatal(err)
	}
	run := raw(t, env, demo).RunID
	if ok, err := runs.Finish(ctx, env.Services, runs.DefaultOf(demo), run, runs.Running, runs.Outcome{URL: "http://x"}); !ok || err != nil {
		t.Fatalf("finish: %v, %v", ok, err)
	}
	return run
}

func TestLaunchRecordsStateAndStartsTheRunner(t *testing.T) {
	env := fixture(t)
	withCreds(t, env, ann.Email)
	out, err := runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("pims"), ann.Email)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != "launching" || out.LaunchedBy != ann.Email || out.Ref != testenv.SHA {
		t.Fatalf("state %+v", out)
	}
	calls := env.Lambda.Calls()
	if len(calls) != 1 {
		t.Fatalf("%d invocations", len(calls))
	}
	c := calls[0]
	if c.Type != "Event" || c.Function != "launchpad-runner" || c.Payload["demoId"] != "pims" || c.Payload["runId"] != raw(t, env, "pims").RunID {
		t.Fatalf("invocation %+v", c)
	}
}

func TestLaunchNeedsCredentialsOnlyWhenTheDemoDoes(t *testing.T) {
	env := fixture(t)
	_, err := runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("pims"), ann.Email)
	wantAPIError(t, err, 409, "credentials_required")
	if len(env.Lambda.Calls()) != 0 {
		t.Fatal("the runner was started")
	}
	if out, err := runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), ann.Email); err != nil || out.Status != "launching" {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestUnknownAndInvalidDemos(t *testing.T) {
	env := fixture(t)
	_, err := runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("nope"), ann.Email)
	wantAPIError(t, err, 404, "")
	_, err = runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("bad"), ann.Email)
	wantAPIError(t, err, 409, "invalid_demo")
}

func TestASecondLaunchIsRefusedWhileRunning(t *testing.T) {
	env := fixture(t)
	mustRequest(t)(runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), ann.Email))
	_, err := runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), bob.Email)
	wantAPIError(t, err, 409, "not_launchable")
	if n := len(env.Lambda.Calls()); n != 1 {
		t.Fatalf("%d invocations, want 1", n)
	}
}

func TestAFailedLaunchCanBeRetried(t *testing.T) {
	env := fixture(t)
	mustRequest(t)(runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), ann.Email))
	run := raw(t, env, "plain").RunID
	if ok, _ := runs.Finish(ctx, env.Services, runs.DefaultOf("plain"), run, runs.LaunchFailed, runs.Outcome{Error: "boom"}); !ok {
		t.Fatal("finish did not apply")
	}
	if got := raw(t, env, "plain").Public().Error; got != "boom" {
		t.Fatalf("error %q", got)
	}
	if _, err := runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), bob.Email); err != nil {
		t.Fatal(err)
	}
	if got := raw(t, env, "plain").LaunchedBy; got != bob.Email {
		t.Fatalf("launched by %q", got)
	}
}

func TestARunnerThatCannotStartLeavesAFailedLaunch(t *testing.T) {
	env := fixture(t)
	env.Lambda.Err = errors.New("no")
	_, err := runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), ann.Email)
	wantAPIError(t, err, 502, "runner_unavailable")
	if got := raw(t, env, "plain").Status; got != runs.LaunchFailed {
		t.Fatalf("status %q", got)
	}
}

func TestOnlyAnAdminCanTearDownAndBeingNamedAsTheLauncherIsNotEnough(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	_, err := runs.RequestTeardown(ctx, env.Services, runs.DefaultOf("plain"), bob)
	wantAPIError(t, err, 403, "")
	// An item that names a member as its launcher, as a bug or an old record might, gives that member nothing.
	if _, err := env.Table.Update(ctx, "DEMO#plain", "STATE", db.Update{Set: map[string]any{"launchedBy": bob.Email}}, nil); err != nil {
		t.Fatal(err)
	}
	_, err = runs.RequestTeardown(ctx, env.Services, runs.DefaultOf("plain"), bob)
	wantAPIError(t, err, 403, "")
	out, err := runs.RequestTeardown(ctx, env.Services, runs.DefaultOf("plain"), boss)
	if err != nil || out.Status != "tearing_down" {
		t.Fatalf("%+v, %v", out, err)
	}
	calls := env.Lambda.Calls()
	if got := calls[len(calls)-1].Payload["runId"]; got != raw(t, env, "plain").RunID {
		t.Fatalf("invoked with run %v", got)
	}
}

func TestTeardownConditions(t *testing.T) {
	env := fixture(t)
	_, err := runs.RequestTeardown(ctx, env.Services, runs.DefaultOf("plain"), ann)
	wantAPIError(t, err, 404, "")
	mustRequest(t)(runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), ann.Email)) // still launching
	_, err = runs.RequestTeardown(ctx, env.Services, runs.DefaultOf("plain"), ann)
	wantAPIError(t, err, 409, "not_tearable")
}

func TestTeardownUsesTheLaunchersCredentialsOrFallsBackToTheRequester(t *testing.T) {
	env := fixture(t)
	withCreds(t, env, ann.Email)
	launched(t, env, "pims", ann.Email)
	if _, err := runs.RequestTeardown(ctx, env.Services, runs.DefaultOf("pims"), boss); err != nil { // boss has none, ann still does
		t.Fatal(err)
	}
	if got := raw(t, env, "pims").CredsOwner; got != ann.Email {
		t.Fatalf("credentials of %q", got)
	}
	run := raw(t, env, "pims").RunID
	mustFinishRaw(t)(runs.Finish(ctx, env.Services, runs.DefaultOf("pims"), run, runs.TeardownFailed, runs.Outcome{Error: "x"}))
	_ = credentials.Delete(ctx, env.Services, ann.Email)
	_, err := runs.RequestTeardown(ctx, env.Services, runs.DefaultOf("pims"), boss)
	wantAPIError(t, err, 409, "credentials_required")
	withCreds(t, env, boss.Email)
	if _, err := runs.RequestTeardown(ctx, env.Services, runs.DefaultOf("pims"), boss); err != nil {
		t.Fatal(err)
	}
	if got := raw(t, env, "pims").CredsOwner; got != boss.Email {
		t.Fatalf("credentials of %q", got)
	}
}

func TestAStaleRunnerCannotChangeANewerRun(t *testing.T) {
	env := fixture(t)
	mustRequest(t)(runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), ann.Email))
	old := raw(t, env, "plain").RunID
	mustFinishRaw(t)(runs.Finish(ctx, env.Services, runs.DefaultOf("plain"), old, runs.LaunchFailed, runs.Outcome{Error: "x"}))
	mustRequest(t)(runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), ann.Email))
	if ok, err := runs.Finish(ctx, env.Services, runs.DefaultOf("plain"), old, runs.Running, runs.Outcome{URL: "http://stale"}); ok || err != nil {
		t.Fatalf("a stale finish applied: %v, %v", ok, err)
	}
	if ok, err := runs.UpdateLog(ctx, env.Services, runs.DefaultOf("plain"), old, "stale log"); ok || err != nil {
		t.Fatalf("a stale log applied: %v, %v", ok, err)
	}
	if ok, err := runs.FinishGone(ctx, env.Services, runs.DefaultOf("plain"), old); ok || err != nil {
		t.Fatalf("a stale delete applied: %v, %v", ok, err)
	}
	if got := raw(t, env, "plain"); got.Status != runs.Launching || got.LogTail != "" {
		t.Fatalf("state %+v", got)
	}
}

func TestFinishingATeardownRemovesTheState(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	mustRequest(t)(runs.RequestTeardown(ctx, env.Services, runs.DefaultOf("plain"), ann))
	run := raw(t, env, "plain").RunID
	if ok, err := runs.FinishGone(ctx, env.Services, runs.DefaultOf("plain"), run); !ok || err != nil {
		t.Fatalf("%v, %v", ok, err)
	}
	if raw(t, env, "plain") != nil {
		t.Fatal("the state is still there")
	}
	states, err := runs.InstancesFor(ctx, env.Services, []string{"plain", "pims"})
	if err != nil || len(states) != 0 {
		t.Fatalf("%v, %v", states, err)
	}
}

func TestResumesAndLogAreRecorded(t *testing.T) {
	env := fixture(t)
	mustRequest(t)(runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), ann.Email))
	run := raw(t, env, "plain").RunID
	if ok, err := runs.UpdateLogAndResumes(ctx, env.Services, runs.DefaultOf("plain"), run, "tail", 3); !ok || err != nil {
		t.Fatalf("%v, %v", ok, err)
	}
	if got := raw(t, env, "plain"); got.LogTail != "tail" || got.Resumes != 3 || got.Status != runs.Launching {
		t.Fatalf("state %+v", got)
	}
}

func TestTheTeardownClearsTheLastError(t *testing.T) {
	env := fixture(t)
	run := launched(t, env, "plain", ann.Email)
	mustFinishRaw(t)(runs.Finish(ctx, env.Services, runs.DefaultOf("plain"), run, runs.Running, runs.Outcome{Error: "old trouble"}))
	if _, err := runs.RequestTeardown(ctx, env.Services, runs.DefaultOf("plain"), ann); err != nil {
		t.Fatal(err)
	}
	if got := raw(t, env, "plain"); got.Error != "" || got.Action != runs.Destroy || got.Resumes != 0 {
		t.Fatalf("state %+v", got)
	}
}

func TestThePublicViewHidesInternals(t *testing.T) {
	env := fixture(t)
	mustRequest(t)(runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), ann.Email))
	pub := raw(t, env, "plain").Public()
	if pub.Status != "launching" || pub.LaunchedBy != ann.Email || pub.Ref != testenv.SHA {
		t.Fatalf("%+v", pub)
	}
	var none *runs.State
	if none.Public() != nil {
		t.Fatal("a missing state must have no public view")
	}
}

const newSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

// push makes a new commit the tip of main. The catalog does not know until it is read again.
func push(env *testenv.Env, files map[string]string) {
	env.GitHub.AddRepoAt("owner/repo", newSHA, files)
}

var pushed = map[string]string{
	"demos/pims/tf/main.tf": testenv.CloudTF + "# changed\n", "demos/plain/tf/main.tf": testenv.GoodTF + "# changed\n",
}

func TestUpdateAppliesTheNewCommitToARunningDemo(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	before := raw(t, env, "plain")
	push(env, pushed)
	env.Lambda.Clear()

	out, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann)
	if err != nil {
		t.Fatal(err)
	}
	// The catalog was cached before the push, and the update still finds the new commit.
	after := raw(t, env, "plain")
	if out.Status != "updating" || after.Ref != newSHA || after.Action != runs.Apply || after.RunID == before.RunID {
		t.Fatalf("state %+v", after)
	}
	if after.LaunchedBy != ann.Email || after.URL != "http://x" || after.Error != "" || after.Resumes != 0 {
		t.Fatalf("state %+v", after)
	}
	calls := env.Lambda.Calls()
	if len(calls) != 1 || calls[0].Payload["runId"] != after.RunID || calls[0].Payload["demoId"] != "plain" {
		t.Fatalf("invocations %+v", calls)
	}
	if !strings.Contains(env.Emitted(), `"DemoUpdateRequested":1`) {
		t.Fatalf("metrics %s", env.Emitted())
	}
}

func TestUpdateIsRefusedWhenThereIsNothingNew(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	env.Lambda.Clear()
	_, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann)
	wantAPIError(t, err, 409, "up_to_date")
	if len(env.Lambda.Calls()) != 0 || raw(t, env, "plain").Status != runs.Running {
		t.Fatal("something was started")
	}
}

func TestUpdateConditions(t *testing.T) {
	env := fixture(t)
	_, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann)
	wantAPIError(t, err, 404, "")

	mustRequest(t)(runs.RequestLaunch(ctx, env.Services, runs.DefaultOf("plain"), ann.Email)) // still launching
	push(env, pushed)
	_, err = runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann)
	wantAPIError(t, err, 409, "not_updatable")

	run := raw(t, env, "plain").RunID
	mustFinishRaw(t)(runs.Finish(ctx, env.Services, runs.DefaultOf("plain"), run, runs.LaunchFailed, runs.Outcome{Error: "x"}))
	_, err = runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann)
	wantAPIError(t, err, 409, "not_updatable")
}

func TestOnlyAnAdminCanUpdateAndBeingNamedAsTheLauncherIsNotEnough(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	push(env, pushed)
	_, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), bob)
	wantAPIError(t, err, 403, "")
	if got := raw(t, env, "plain").Status; got != runs.Running {
		t.Fatalf("status %q", got)
	}
	if out, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), boss); err != nil || out.Status != "updating" {
		t.Fatalf("%+v, %v", out, err)
	}
	// The demo is still the launcher's.
	if got := raw(t, env, "plain").LaunchedBy; got != ann.Email {
		t.Fatalf("launched by %q", got)
	}
}

func TestASecondUpdateIsRefusedWhileOneRuns(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	push(env, pushed)
	mustRequest(t)(runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann))
	env.Lambda.Clear()
	_, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann)
	wantAPIError(t, err, 409, "not_updatable")
	if len(env.Lambda.Calls()) != 0 {
		t.Fatal("the runner was started again")
	}
}

func TestAFailedUpdateKeepsTheAddressAndCanBeRetriedAtTheSameCommit(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	push(env, pushed)
	mustRequest(t)(runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann))
	run := raw(t, env, "plain").RunID
	if ok, _ := runs.Finish(ctx, env.Services, runs.DefaultOf("plain"), run, runs.UpdateFailed, runs.Outcome{URL: "http://x", Error: "boom"}); !ok {
		t.Fatal("finish did not apply")
	}
	if st := raw(t, env, "plain"); st.Status != runs.UpdateFailed || st.URL != "http://x" || st.Error != "boom" {
		t.Fatalf("state %+v", st)
	}
	// Nothing new, but a failed update is retried all the same.
	out, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann)
	if err != nil || out.Status != "updating" {
		t.Fatalf("%+v, %v", out, err)
	}
	if st := raw(t, env, "plain"); st.RunID == run || st.Error != "" || st.Ref != newSHA {
		t.Fatalf("state %+v", st)
	}
}

func TestAFailedUpdateCanBeTornDown(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	push(env, pushed)
	mustRequest(t)(runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann))
	mustFinishRaw(t)(runs.Finish(ctx, env.Services, runs.DefaultOf("plain"), raw(t, env, "plain").RunID, runs.UpdateFailed, runs.Outcome{Error: "boom"}))
	out, err := runs.RequestTeardown(ctx, env.Services, runs.DefaultOf("plain"), ann)
	if err != nil || out.Status != "tearing_down" {
		t.Fatalf("%+v, %v", out, err)
	}
	// The destroy uses the code that the update applied, in whole or in part.
	if got := raw(t, env, "plain").Ref; got != newSHA {
		t.Fatalf("ref %q", got)
	}
}

func TestUpdateLeavesTheDemoAloneWhenTheRepositoryCannotBeRead(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	before := raw(t, env, "plain")
	env.GitHub.Clear()
	env.Lambda.Clear()
	_, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann)
	wantAPIError(t, err, 502, "github_not_found") // what GitHub said, not a vaguer word of ours
	if after := raw(t, env, "plain"); !reflect.DeepEqual(after, before) || len(env.Lambda.Calls()) != 0 {
		t.Fatalf("state %+v", after)
	}
}

func TestUpdateIsRefusedForADemoThatNoLongerFollowsTheInterface(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	push(env, map[string]string{"demos/pims/tf/main.tf": testenv.CloudTF, "demos/plain/tf/main.tf": ""})
	_, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann)
	wantAPIError(t, err, 409, "invalid_demo")
	if got := raw(t, env, "plain"); got.Status != runs.Running || got.Ref != testenv.SHA {
		t.Fatalf("state %+v", got)
	}
}

func TestUpdateIsRefusedForADemoThatLeftTheRepository(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	push(env, map[string]string{"demos/pims/tf/main.tf": testenv.CloudTF})
	_, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann)
	wantAPIError(t, err, 409, "demo_removed")
}

func TestARunnerThatCannotStartLeavesAFailedUpdateAtTheOldCode(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	before := raw(t, env, "plain")
	push(env, pushed)
	env.Lambda.Err = errors.New("no")
	_, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann)
	wantAPIError(t, err, 502, "runner_unavailable")
	// Nothing was applied, so the demo, and a teardown of it, are still at the code that was.
	st := raw(t, env, "plain")
	if st.Status != runs.UpdateFailed || st.URL != "http://x" || st.Ref != before.Ref || st.Version != before.Version || st.Path != before.Path {
		t.Fatalf("state %+v, before %+v", st, before)
	}
}

func TestAnUpdateRecordsWhatWasAppliedBefore(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	before := raw(t, env, "plain")
	push(env, pushed)
	if _, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann); err != nil {
		t.Fatal(err)
	}
	st := raw(t, env, "plain")
	prev := st.Previous()
	if prev == nil || prev.Ref != before.Ref || prev.Version != before.Version || prev.Path != before.Path || prev.NeedsConfluent {
		t.Fatalf("previous %+v, before %+v", prev, before)
	}
	if st.Ref == before.Ref || st.Version == before.Version {
		t.Fatalf("state %+v", st)
	}
	if raw(t, env, "plain").Public().Ref == before.Ref {
		t.Fatal("the demo shows the old commit while it is being updated to the new one")
	}
}

// racing is a database that, once, changes a demo's state just before an update of it is written,
// as a second request that arrives between the update's read and its write would.
type racing struct {
	db.DB
	before func()
}

func (r *racing) Update(ctx context.Context, pk, sk string, u db.Update, cond db.Cond) (db.Item, error) {
	if r.before != nil {
		f := r.before
		r.before = nil
		f()
	}
	return r.DB.Update(ctx, pk, sk, u, cond)
}

func TestAnUpdateCannotOverwriteARequestThatWonTheRace(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	push(env, pushed)
	inner := env.Services.DB
	env.Services.DB = &racing{DB: inner, before: func() {
		// The teardown is requested after the update read the state, and its write goes first.
		if _, err := runs.RequestTeardown(ctx, env.Services, runs.DefaultOf("plain"), ann); err != nil {
			t.Error(err)
		}
	}}
	env.Lambda.Clear()
	_, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann)
	wantAPIError(t, err, 409, "not_updatable")
	if st := raw(t, env, "plain"); st.Status != runs.TearingDown || st.Ref != testenv.SHA {
		t.Fatalf("state %+v", st)
	}
	if n := len(env.Lambda.Calls()); n != 1 { // the teardown's runner, and not the update's
		t.Fatalf("%d invocations", n)
	}
}

func TestUpdateUsesTheLaunchersCredentialsAndNoOnesElse(t *testing.T) {
	env := fixture(t)
	withCreds(t, env, ann.Email)
	withCreds(t, env, boss.Email)
	launched(t, env, "pims", ann.Email)
	push(env, pushed)
	// Both have a key, and the admin asks: the key is still the launcher's.
	if _, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("pims"), boss); err != nil {
		t.Fatal(err)
	}
	if got := raw(t, env, "pims").CredsOwner; got != ann.Email {
		t.Fatalf("credentials of %q", got)
	}
	mustFinishRaw(t)(runs.Finish(ctx, env.Services, runs.DefaultOf("pims"), raw(t, env, "pims").RunID, runs.UpdateFailed, runs.Outcome{Error: "x"}))

	// The launcher's key is gone. The admin's would run against resources in the launcher's account.
	_ = credentials.Delete(ctx, env.Services, ann.Email)
	_, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("pims"), boss)
	wantAPIError(t, err, 409, "credentials_required")
	if got := raw(t, env, "pims"); got.Status != runs.UpdateFailed || got.CredsOwner != ann.Email {
		t.Fatalf("state %+v", got)
	}
	withCreds(t, env, ann.Email)
	if _, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("pims"), boss); err != nil {
		t.Fatal(err)
	}
}

func TestAnUpdateThatNeedsConfluentCloudNeedsAKeyEvenIfTheLaunchDidNot(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email) // needs no key
	push(env, map[string]string{"demos/pims/tf/main.tf": testenv.CloudTF, "demos/plain/tf/main.tf": testenv.CloudTF})
	_, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann)
	wantAPIError(t, err, 409, "credentials_required")
	withCreds(t, env, ann.Email)
	if _, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann); err != nil {
		t.Fatal(err)
	}
	if st := raw(t, env, "plain"); !st.NeedsConfluent || st.CredsOwner != ann.Email {
		t.Fatalf("state %+v", st)
	}
}

func TestAnUpdateThatNoLongerNeedsConfluentCloudStillUsesTheKeyOfTheOldVersion(t *testing.T) {
	env := fixture(t)
	withCreds(t, env, ann.Email)
	launched(t, env, "pims", ann.Email)
	push(env, map[string]string{"demos/pims/tf/main.tf": testenv.GoodTF + "# no key now\n", "demos/plain/tf/main.tf": testenv.GoodTF})
	if _, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("pims"), ann); err != nil {
		t.Fatal(err)
	}
	// The resources the old version made may have to be destroyed by this apply.
	if st := raw(t, env, "pims"); !st.NeedsConfluent || st.CredsOwner != ann.Email {
		t.Fatalf("state %+v", st)
	}
}

func TestACommitThatChangesOnlyOtherDemosIsNotAnUpdate(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	// A new commit, in which only pims changed.
	push(env, map[string]string{"demos/pims/tf/main.tf": testenv.CloudTF + "# changed\n", "demos/plain/tf/main.tf": testenv.GoodTF})
	env.Lambda.Clear()
	_, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann)
	wantAPIError(t, err, 409, "up_to_date")
	if len(env.Lambda.Calls()) != 0 {
		t.Fatal("the runner was started")
	}
	// The catalog knows the new commit all the same, and plain is still at its own version.
	demo, err := catalog.Get(ctx, env.Services, "plain")
	if err != nil || demo.Ref != newSHA || demo.Version != raw(t, env, "plain").Version {
		t.Fatalf("%+v, %v", demo, err)
	}
}

func TestADemoLaunchedBeforeVersionsWereKeptIsComparedByCommit(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	push(env, map[string]string{"demos/pims/tf/main.tf": testenv.CloudTF, "demos/plain/tf/main.tf": testenv.GoodTF})
	state := raw(t, env, "plain")
	state.Version = ""
	if err := db.PutAs(ctx, env.Services.DB, *state, nil); err != nil {
		t.Fatal(err)
	}
	if out, err := runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann); err != nil || out.Status != "updating" {
		t.Fatalf("%+v, %v", out, err)
	}
	if got := raw(t, env, "plain").Version; got == "" {
		t.Fatal("the update did not record the version")
	}
}

// mustFinish ends the current run of the default instance of a demo in a status, and fails the test if it does not.
func mustFinish(t *testing.T, env *testenv.Env, demo, status string, out runs.Outcome) {
	t.Helper()
	target := runs.DefaultOf(demo)
	if ok, err := runs.Finish(ctx, env.Services, target, raw(t, env, demo).RunID, status, out); !ok || err != nil {
		t.Fatalf("finish as %s: %v, %v", status, ok, err)
	}
}

// mustFinishRaw fails the test if Finish failed or did not apply.
func mustFinishRaw(t *testing.T) func(bool, error) {
	return func(ok bool, err error) {
		t.Helper()
		if !ok || err != nil {
			t.Fatalf("finish: %v, %v", ok, err)
		}
	}
}

// mustRequest fails the test if a request to the runs package failed, and is called as
// mustRequest(t)(runs.RequestUpdate(...)).
func mustRequest(t *testing.T) func(*runs.Public, error) {
	return func(_ *runs.Public, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func mustPublish(t *testing.T, env *testenv.Env, user *users.User, visible bool) *runs.Public {
	t.Helper()
	out, err := runs.SetPublished(ctx, env.Services, runs.DefaultOf("plain"), user, visible)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPublishNeedsARunningDemo(t *testing.T) {
	env := fixture(t)
	target := runs.DefaultOf("plain")
	_, err := runs.SetPublished(ctx, env.Services, target, ann, true)
	wantAPIError(t, err, 404, "")

	mustRequest(t)(runs.RequestLaunch(ctx, env.Services, target, ann.Email)) // still launching
	_, err = runs.SetPublished(ctx, env.Services, target, ann, true)
	wantAPIError(t, err, 409, "not_publishable")
	mustFinish(t, env, "plain", runs.LaunchFailed, runs.Outcome{Error: "x"})
	_, err = runs.SetPublished(ctx, env.Services, target, ann, true)
	wantAPIError(t, err, 409, "not_publishable")
}

func TestOnlyAnAdminCanPublishOrUnpublish(t *testing.T) {
	env := fixture(t)
	target := runs.DefaultOf("plain")
	launched(t, env, "plain", ann.Email)
	_, err := runs.SetPublished(ctx, env.Services, target, bob, true)
	wantAPIError(t, err, 403, "")
	mustPublish(t, env, ann, true)
	_, err = runs.SetPublished(ctx, env.Services, target, bob, false)
	wantAPIError(t, err, 403, "")
	if !raw(t, env, "plain").Published() {
		t.Fatal("unpublished by a member")
	}
	mustPublish(t, env, ann, false)
	_, err = runs.SetPublished(ctx, env.Services, target, bob, true)
	wantAPIError(t, err, 403, "")
	if raw(t, env, "plain").Published() {
		t.Fatal("published by a member")
	}
}

func TestUnpublishOfAnInstanceThatIsNotDeployedIsA404(t *testing.T) {
	env := fixture(t)
	_, err := runs.SetPublished(ctx, env.Services, runs.DefaultOf("plain"), ann, false)
	wantAPIError(t, err, 404, "")
}

func TestPublishIsRecordedAndRepeatable(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	if raw(t, env, "plain").Published() {
		t.Fatal("a launched demo is unpublished")
	}
	before := raw(t, env, "plain").UpdatedAt
	env.Advance(time.Minute)
	publishedAt := env.Now()
	out := mustPublish(t, env, ann, true)
	if !out.Published {
		t.Fatalf("%+v", out)
	}
	st := raw(t, env, "plain")
	if st.PublishedAt != publishedAt || st.UpdatedAt != before {
		t.Fatalf("state %+v", st)
	}
	// Published and running: a second publish succeeds and changes nothing.
	env.Advance(time.Minute)
	if out := mustPublish(t, env, ann, true); !out.Published || raw(t, env, "plain").PublishedAt != publishedAt {
		t.Fatalf("a second publish changed the time: %+v", out)
	}
	for range 2 {
		if out := mustPublish(t, env, boss, false); out.Published || raw(t, env, "plain").Published() {
			t.Fatalf("%+v", out)
		}
	}
}

func TestUnpublishOfAnUnpublishedInstanceWritesNothingAndCountsNothing(t *testing.T) {
	env := fixture(t)
	launched(t, env, "plain", ann.Email)
	env.Advance(time.Minute)
	if out := mustPublish(t, env, ann, false); out.Published {
		t.Fatalf("%+v", out)
	}
	if strings.Contains(env.Emitted(), "DemoUnpublished") {
		t.Fatalf("counted: %s", env.Emitted())
	}
	mustPublish(t, env, ann, true)
	mustPublish(t, env, ann, false)
	if n := strings.Count(env.Emitted(), `"DemoUnpublished":1`); n != 1 {
		t.Fatalf("%d counts: %s", n, env.Emitted())
	}
	mustPublish(t, env, ann, false)
	if n := strings.Count(env.Emitted(), `"DemoUnpublished":1`); n != 1 {
		t.Fatalf("%d counts after a repeat", n)
	}
}

func TestPublishIsRefusedWhileTheUpdateHasFailed(t *testing.T) {
	env := fixture(t)
	target := runs.DefaultOf("plain")
	launched(t, env, "plain", ann.Email)
	mustPublish(t, env, ann, true)
	push(env, pushed)
	mustRequest(t)(runs.RequestUpdate(ctx, env.Services, target, ann))
	mustFinish(t, env, "plain", runs.UpdateFailed, runs.Outcome{Error: "boom"})
	// Even though it is published, a publish while the update has failed is refused.
	_, err := runs.SetPublished(ctx, env.Services, target, ann, true)
	wantAPIError(t, err, 409, "not_publishable")
	if !raw(t, env, "plain").Published() {
		t.Fatal("the refused publish changed it")
	}
}

// beforeFirstUpdate runs a function before the first Update reaches the table, which is how a test makes
// another request come between a read and the write that follows it.
type beforeFirstUpdate struct {
	db.DB
	hook func()
}

func (b *beforeFirstUpdate) Update(ctx context.Context, pk, sk string, u db.Update, cond db.Cond) (db.Item, error) {
	if b.hook != nil {
		hook := b.hook
		b.hook = nil
		hook()
	}
	return b.DB.Update(ctx, pk, sk, u, cond)
}

func TestPublishFromAStaleReadIsRefusedWhenARunBeganMeanwhile(t *testing.T) {
	for name, begin := range map[string]func(t *testing.T, env *testenv.Env){
		"update": func(t *testing.T, env *testenv.Env) {
			push(env, pushed)
			mustRequest(t)(runs.RequestUpdate(ctx, env.Services, runs.DefaultOf("plain"), ann))
		},
		"teardown": func(t *testing.T, env *testenv.Env) {
			mustRequest(t)(runs.RequestTeardown(ctx, env.Services, runs.DefaultOf("plain"), ann))
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := fixture(t)
			launched(t, env, "plain", ann.Email)
			slow := *env.Services
			slow.DB = &beforeFirstUpdate{DB: env.Services.DB, hook: func() { begin(t, env) }}

			// SetPublished has read a running instance; the run begins; then its write comes.
			_, err := runs.SetPublished(ctx, &slow, runs.DefaultOf("plain"), ann, true)
			wantAPIError(t, err, 409, "not_publishable")
			got := raw(t, env, "plain")
			if got.Published() || got.Status == runs.Running {
				t.Fatalf("the stale publish went through: %+v", got)
			}
		})
	}
}

func TestPublishIsKeptByUpdatesAndClearedByTeardown(t *testing.T) {
	env := fixture(t)
	target := runs.DefaultOf("plain")
	launched(t, env, "plain", ann.Email)
	mustPublish(t, env, ann, true)
	push(env, pushed)
	mustRequest(t)(runs.RequestUpdate(ctx, env.Services, target, ann))
	if !raw(t, env, "plain").Published() {
		t.Fatal("the update request cleared it")
	}
	mustFinish(t, env, "plain", runs.UpdateFailed, runs.Outcome{Error: "boom"})
	if !raw(t, env, "plain").Published() {
		t.Fatal("a failed update cleared it")
	}
	// Unpublish works whatever the status.
	if out := mustPublish(t, env, ann, false); out.Published {
		t.Fatalf("%+v", out)
	}
	_, err := runs.SetPublished(ctx, env.Services, target, ann, true)
	wantAPIError(t, err, 409, "not_publishable")

	// A finished update goes back to running, and the instance can be published again; the teardown clears it.
	mustRequest(t)(runs.RequestUpdate(ctx, env.Services, target, ann))
	mustFinish(t, env, "plain", runs.Running, runs.Outcome{URL: "http://x"})
	mustPublish(t, env, ann, true)
	mustRequest(t)(runs.RequestTeardown(ctx, env.Services, target, ann))
	if raw(t, env, "plain").Published() {
		t.Fatal("the teardown request kept it")
	}
}

func TestAFailedTeardownLeavesTheInstanceUnpublishedAndItCannotBePublishedAgain(t *testing.T) {
	env := fixture(t)
	target := runs.DefaultOf("plain")
	launched(t, env, "plain", ann.Email)
	mustPublish(t, env, ann, true)
	mustRequest(t)(runs.RequestTeardown(ctx, env.Services, target, ann))
	mustFinish(t, env, "plain", runs.TeardownFailed, runs.Outcome{Error: "x"})
	got := raw(t, env, "plain")
	if got.Status != runs.TeardownFailed || got.Published() {
		t.Fatalf("state %+v", got)
	}
	_, err := runs.SetPublished(ctx, env.Services, target, ann, true)
	wantAPIError(t, err, 409, "not_publishable")
}
