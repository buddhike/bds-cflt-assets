package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/kms"

	"launchpad/internal/db"
	"launchpad/internal/runner"
	"launchpad/internal/runs"
	"launchpad/internal/testenv"
)

const (
	bigRun = 900 * time.Second

	// A token that is long enough to be hidden, and one that is not a real secret.
	linkToken    = "tok-link-0123456789abcdef"
	controlToken = "tok-control-0123456789abcdef"
)

func controlJSON(url, token string) string {
	out, _ := json.Marshal(map[string]string{"url": url, "token": token})
	return string(out)
}

// setControl makes the fake Terraform print out for the launchpad_control output, and leak as an extra line of what
// an apply prints. Either may be "". The script is written again, since the settings are baked into it.
func (f *fixture) setControl(out, leak string) {
	f.control, f.leak = out, leak
	f.install("ok", "http://demo.example")
}

func (f *fixture) launchAndRun(t *testing.T, demo string) *runs.State {
	t.Helper()
	if got := f.run(t, f.launch(t, demo), bigRun); got != "running" {
		t.Fatalf("%s: result %q, state %+v", demo, got, f.state(demo))
	}
	return f.state(demo)
}

// --- signed links --------------------------------------------------------------------------

func TestADemoThatOptsInToSignedLinksGetsThePublicKeyAndIsMarkedSigned(t *testing.T) {
	f := newFixture(t)
	st := f.launchAndRun(t, "signed")
	if !st.SignedLinks() || st.AccessLinks != "signed" {
		t.Fatalf("accessLinks %q", st.AccessLinks)
	}
	if !strings.Contains(st.LogTail, "pub="+f.Signer.PublicKey()) {
		t.Fatalf("the demo was not given the public key as TF_VAR_launchpad_access_public_key:\n%s", st.LogTail)
	}
	if got := f.Signer.PublicKeyReads(); got != 1 {
		t.Fatalf("%d reads of the key", got)
	}
}

func TestThePublicKeyIsReadFromKMSOncePerProcess(t *testing.T) {
	f := newFixture(t)
	f.launchAndRun(t, "signed")
	f.run(t, f.launchInstance(t, "signed"), bigRun)
	f.run(t, f.launchInstance(t, "both"), bigRun)
	if got := f.Signer.PublicKeyReads(); got != 1 {
		t.Fatalf("%d reads of the key for three launches", got)
	}
}

func TestADemoThatDoesNotOptInIsLegacyAndIsGivenNoKey(t *testing.T) {
	f := newFixture(t)
	st := f.launchAndRun(t, "plain")
	if st.AccessLinks != "" || st.SignedLinks() || strings.Contains(st.LogTail, "pub=MFkw") {
		t.Fatalf("accessLinks %q\n%s", st.AccessLinks, st.LogTail)
	}
	if f.Signer.PublicKeyReads() != 0 {
		t.Fatal("KMS was asked for a key for a demo that did not ask")
	}
	item, _ := f.Table.Get(ctx, "DEMO#plain", "STATE")
	for _, attr := range []string{"accessLinks", "controlCipher"} {
		if _, there := item[attr]; there {
			t.Errorf("a legacy instance has %s stored", attr)
		}
	}
}

func TestATeardownIsNotGivenTheKeyAndDoesNotReadIt(t *testing.T) {
	f := newFixture(t)
	f.launchAndRun(t, "signed")
	reads := f.Signer.PublicKeyReads()
	// A new Launchpad process: the cache is empty, so a read would show.
	f.runner = runner.New(f.Services, f.runner.Work)
	if _, err := runs.RequestTeardown(ctx, f.Services, runs.DefaultOf("signed"), ann); err != nil {
		t.Fatal(err)
	}
	if got := f.run(t, runner.Event{DemoID: "signed", RunID: f.state("signed").RunID}, bigRun); got != "destroyed" {
		t.Fatalf("result %q", got)
	}
	if f.Signer.PublicKeyReads() != reads {
		t.Fatal("a destroy read the public key")
	}
	if got := f.calls(); !strings.Contains(strings.Join(got, "\n"), "terraform destroy") {
		t.Fatalf("calls %v", got)
	}
}

func TestAccessLinksIsWrittenInTheSameUpdateAsTheURL(t *testing.T) {
	f := newFixture(t)
	rec := &recordingDB{DB: f.Table}
	f.DB = rec
	f.launchAndRun(t, "signed")
	var finals []db.Update
	for _, u := range rec.updates {
		if u.Set["status"] == "running" {
			finals = append(finals, u)
		}
	}
	if len(finals) != 1 {
		t.Fatalf("%d updates ended the run", len(finals))
	}
	if finals[0].Set["accessLinks"] != "signed" || finals[0].Set["url"] != "http://demo.example" {
		t.Fatalf("the update that sets the url does not set accessLinks with it: %+v", finals[0].Set)
	}
	for _, u := range rec.updates {
		if _, has := u.Set["accessLinks"]; has && u.Set["status"] != "running" {
			t.Errorf("accessLinks was written apart from the url: %+v", u.Set)
		}
	}
}

type recordingDB struct {
	db.DB
	updates []db.Update
}

func (r *recordingDB) Update(ctx context.Context, pk, sk string, u db.Update, cond db.Cond) (db.Item, error) {
	r.updates = append(r.updates, u)
	return r.DB.Update(ctx, pk, sk, u, cond)
}

func TestAFailedApplyWritesNeitherTheAccessLinksNorTheControlHook(t *testing.T) {
	f := newFixture(t)
	f.setControl(controlJSON("https://demo.example/control", controlToken), "")
	f.install("fail", "http://demo.example")
	ev := f.launch(t, "both")
	if got := f.run(t, ev, bigRun); got != "failed" {
		t.Fatalf("result %q", got)
	}
	st := f.state("both")
	if st.Status != runs.LaunchFailed || st.AccessLinks != "" || len(st.ControlCipher) != 0 {
		t.Fatalf("state %+v", st)
	}
}

func TestAFailedUpdateKeepsTheLinksAndTheHookOfTheOldRun(t *testing.T) {
	f := newFixture(t)
	f.setControl(controlJSON("https://demo.example/control", controlToken), f.leak)
	before := f.launchAndRun(t, "both")
	if !before.SignedLinks() || len(before.ControlCipher) == 0 {
		t.Fatalf("state %+v", before)
	}
	f.pushChange(t, "both", testenv.SignedTF+"\n"+controlOutputOnly+"# changed\n")
	f.install("fail", "http://demo.example")
	if _, err := runs.RequestUpdate(ctx, f.Services, runs.DefaultOf("both"), ann); err != nil {
		t.Fatal(err)
	}
	f.Lambda.Clear()
	if got := f.run(t, runner.Event{DemoID: "both", RunID: f.state("both").RunID}, bigRun); got != "failed" {
		t.Fatalf("result %q", got)
	}
	after := f.state("both")
	if after.Status != runs.UpdateFailed || after.AccessLinks != "signed" || !reflect.DeepEqual(after.ControlCipher, before.ControlCipher) {
		t.Fatalf("state %+v", after)
	}
}

// pushChange puts a new version of one demo in the repository and has the catalog read it.
func (f *fixture) pushChange(t *testing.T, demo, tf string) {
	t.Helper()
	files := map[string]string{
		"demos/pims/tf/main.tf": testenv.CloudTF, "demos/plain/tf/main.tf": testenv.GoodTF, "demos/signed/tf/main.tf": testenv.SignedTF,
		"demos/ctl/tf/main.tf": testenv.ControlTF, "demos/leaky/tf/main.tf": testenv.LeakyControlTF,
		"demos/both/tf/main.tf": testenv.SignedTF + "\n" + controlOutputOnly,
	}
	files["demos/"+demo+"/tf/main.tf"] = tf
	f.GitHub.AddRepoAt("owner/repo", newSHA, files)
	var members []testenv.Member
	for p, data := range files {
		members = append(members, testenv.Member{Name: "r-" + newSHA + "/" + p, Data: data})
	}
	f.GitHub.TarballAt(newSHA, members)
}

func TestAnUpdateToADemoThatStopsOptingInRemovesTheSignedMarkAndOneThatStartsAddsIt(t *testing.T) {
	f := newFixture(t)
	if st := f.launchAndRun(t, "signed"); !st.SignedLinks() {
		t.Fatalf("state %+v", st)
	}
	f.pushChange(t, "signed", testenv.GoodTF+"# no longer opts in\n")
	if _, err := runs.RequestUpdate(ctx, f.Services, runs.DefaultOf("signed"), ann); err != nil {
		t.Fatal(err)
	}
	f.Lambda.Clear()
	if got := f.run(t, runner.Event{DemoID: "signed", RunID: f.state("signed").RunID}, bigRun); got != "running" {
		t.Fatalf("result %q", got)
	}
	st := f.state("signed")
	if st.AccessLinks != "" {
		t.Fatalf("accessLinks %q after the demo stopped opting in", st.AccessLinks)
	}
	if item, _ := f.Table.Get(ctx, "DEMO#signed", "STATE"); item["accessLinks"] != nil {
		t.Fatal("the attribute is still stored")
	}

	// And a legacy instance of a demo that starts to opt in becomes signed.
	f.launchAndRun(t, "plain")
	f.pushChange(t, "plain", testenv.SignedTF)
	if _, err := runs.RequestUpdate(ctx, f.Services, runs.DefaultOf("plain"), ann); err != nil {
		t.Fatal(err)
	}
	f.Lambda.Clear()
	f.run(t, runner.Event{DemoID: "plain", RunID: f.state("plain").RunID}, bigRun)
	if st := f.state("plain"); !st.SignedLinks() || !strings.Contains(st.LogTail, "pub=MFkw") {
		t.Fatalf("state %+v", st)
	}
}

func TestAKeyThatCannotBeReadFailsTheRunBeforeTerraformAndSaysLittle(t *testing.T) {
	f := newFixture(t)
	f.Signer.Err = errors.New("AccessDeniedException: arn:aws:kms:us-east-1:123456789012:key/x")
	ev := f.launch(t, "signed")
	if got := f.run(t, ev, bigRun); got != "failed" {
		t.Fatalf("result %q", got)
	}
	st := f.state("signed")
	if st.Status != runs.LaunchFailed || !strings.Contains(st.Error, "public key") || strings.Contains(st.Error, "123456789012") {
		t.Fatalf("state %+v", st)
	}
	if f.called("terraform") != 0 {
		t.Fatalf("Terraform ran: %v", f.calls())
	}
	if !strings.Contains(f.Logs(), "123456789012") {
		t.Error("the cause is not in the log")
	}
}

func TestWithNoSigningKeyConfiguredADemoThatOptsInGetsNoKeyAndLegacyLinks(t *testing.T) {
	f := newFixture(t)
	f.Settings.AccessSigningKeyID = ""
	st := f.launchAndRun(t, "signed")
	if st.AccessLinks != "" || !strings.Contains(st.LogTail, "no access signing key is set up") || strings.Contains(st.LogTail, "pub=MFkw") {
		t.Fatalf("state %+v\n%s", st, st.LogTail)
	}
}

// --- what the log holds -----------------------------------------------------------------------

func TestTheAddressIsNotLoggedAndTheAccessTokenInItIsHiddenEvenWhereTerraformPrintedIt(t *testing.T) {
	f := newFixture(t)
	url := "https://demo.example/?access=" + linkToken
	f.leak = "launchpad_url = " + url
	f.install("ok", url)
	st := f.launchAndRun(t, "plain")
	if strings.Contains(st.LogTail, linkToken) {
		t.Fatalf("the access token is in the log:\n%s", st.LogTail)
	}
	if strings.Contains(st.LogTail, url) {
		t.Fatalf("the address is in the log:\n%s", st.LogTail)
	}
	if !strings.Contains(st.LogTail, "***") {
		t.Fatalf("the token Terraform printed was not hidden:\n%s", st.LogTail)
	}
	if st.URL != url {
		t.Fatalf("the stored address is %q", st.URL)
	}
	if strings.Contains(f.Logs(), linkToken) {
		t.Fatal("the token is in the function's log")
	}
}

func TestADemoWithNoTokenInItsAddressStillIsNotLoggingIt(t *testing.T) {
	f := newFixture(t)
	f.install("ok", "https://demo.example/")
	st := f.launchAndRun(t, "signed")
	if strings.Contains(st.LogTail, "https://demo.example/") {
		t.Fatalf("the address is in the log:\n%s", st.LogTail)
	}
}

func TestInterfaceWarningsGoToTheLogAndNeverStopARun(t *testing.T) {
	f := newFixture(t)
	f.setControl(controlJSON("https://demo.example/control", controlToken), "")
	st := f.launchAndRun(t, "leaky")
	if !strings.Contains(st.LogTail, "warning:") || !strings.Contains(st.LogTail, "launchpad_control") || !strings.Contains(st.LogTail, "sensitive") {
		t.Fatalf("the warning is not in the log:\n%s", st.LogTail)
	}
	if st.Status != runs.Running {
		t.Fatalf("state %+v", st)
	}
	// A teardown, which checks the interface too, is not stopped by it either.
	if _, err := runs.RequestTeardown(ctx, f.Services, runs.DefaultOf("leaky"), ann); err != nil {
		t.Fatal(err)
	}
	if got := f.run(t, runner.Event{DemoID: "leaky", RunID: f.state("leaky").RunID}, bigRun); got != "destroyed" {
		t.Fatalf("result %q", got)
	}
}

func TestAnAddressWithNothingWrongWithItHasNoWarningInTheLog(t *testing.T) {
	f := newFixture(t)
	st := f.launchAndRun(t, "signed")
	if strings.Contains(st.LogTail, "warning:") {
		t.Fatalf("a warning for a demo that follows the interface:\n%s", st.LogTail)
	}
}

// --- the stored control hook -------------------------------------------------------------------

func (f *fixture) cipherOf(t *testing.T, demo string) []byte {
	t.Helper()
	st := f.state(demo)
	if st == nil {
		t.Fatalf("no state for %s", demo)
	}
	return st.ControlCipher
}

func TestTheControlHookIsStoredEncryptedAndBoundToItsInstance(t *testing.T) {
	f := newFixture(t)
	f.setControl(controlJSON("https://demo.example/control", controlToken), "")
	st := f.launchAndRun(t, "ctl")
	cipher := st.ControlCipher
	if len(cipher) == 0 {
		t.Fatal("no hook stored")
	}
	for _, secret := range []string{controlToken, "demo.example/control"} {
		if strings.Contains(string(cipher), secret) {
			t.Errorf("the ciphertext holds %q", secret)
		}
	}
	// The runner's own key and context decrypt it.
	dec, err := f.KMS.Decrypt(ctx, &kms.DecryptInput{
		CiphertextBlob: cipher, KeyId: &f.Settings.KMSKeyID,
		EncryptionContext: map[string]string{"launchpad:demo": "ctl", "launchpad:instance": "default"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := json.Unmarshal(dec.Plaintext, &got); err != nil || got["url"] != "https://demo.example/control" || got["token"] != controlToken {
		t.Fatalf("plaintext %s, %v", dec.Plaintext, err)
	}
	// A ciphertext copied to another instance does not decrypt.
	for _, ctxt := range []map[string]string{
		{"launchpad:demo": "ctl", "launchpad:instance": "abc123"},
		{"launchpad:demo": "other", "launchpad:instance": "default"},
		{"launchpad:demo": "ctl"},
	} {
		if _, err := f.KMS.Decrypt(ctx, &kms.DecryptInput{CiphertextBlob: cipher, KeyId: &f.Settings.KMSKeyID, EncryptionContext: ctxt}); err == nil {
			t.Errorf("decrypted under %v", ctxt)
		}
	}
}

func TestTheControlTokenAndAddressAreNeverInTheLogEvenWhenTerraformPrintedThem(t *testing.T) {
	f := newFixture(t)
	// A demo that did not mark the output sensitive has printed the value before the runner reads it.
	hook := controlJSON("https://demo.example/control", controlToken)
	f.setControl(hook, "launchpad_control = "+hook)
	st := f.launchAndRun(t, "leaky")
	if strings.Contains(st.LogTail, controlToken) {
		t.Fatalf("the token is in the log tail:\n%s", st.LogTail)
	}
	if !strings.Contains(st.LogTail, "***") {
		t.Fatalf("the token was not hidden in the lines Terraform wrote:\n%s", st.LogTail)
	}
	if strings.Contains(f.Logs(), controlToken) {
		t.Fatalf("the token is in the function's log: %s", f.Logs())
	}
	for _, line := range strings.Split(f.Logs(), "\n") {
		if strings.Contains(line, "demo.example/control") {
			t.Errorf("the hook's address is in the function's log: %s", line)
		}
	}
	// The token was never put in the table as text: the state item has only the log tail, scrubbed, and the ciphertext.
	item, _ := f.Table.Get(ctx, "DEMO#leaky", "STATE")
	encoded, _ := json.Marshal(item)
	if strings.Contains(string(encoded), controlToken) {
		t.Fatal("the token is in the stored state")
	}
}

func TestAnUnusableControlOutputStoresNoHookAndSaysWhyWithoutQuotingIt(t *testing.T) {
	cases := map[string]string{
		"plain http":           controlJSON("http://demo.example/control", controlToken),
		"no token":             controlJSON("https://demo.example/control", ""),
		"not JSON":             "this is not json " + controlToken,
		"no url":               `{"token":"` + controlToken + `"}`,
		"a user in url":        controlJSON("https://user:pw@demo.example/control", controlToken),
		"empty":                "",
		"a relative url":       controlJSON("/control", controlToken),
		"ftp":                  controlJSON("ftp://demo.example/control", controlToken),
		"a 15 character token": controlJSON("https://demo.example/control", strings.Repeat("t", 15)),
	}
	for name, out := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.setControl(out, "")
			st := f.launchAndRun(t, "ctl")
			if len(st.ControlCipher) != 0 {
				t.Fatal("a hook was stored")
			}
			if st.Status != runs.Running || !strings.Contains(st.LogTail, "Launchpad:") {
				t.Fatalf("state %+v\n%s", st, st.LogTail)
			}
			if strings.Contains(st.LogTail, controlToken) || strings.Contains(f.Logs(), controlToken) {
				t.Fatalf("the output was quoted:\n%s", st.LogTail)
			}
		})
	}
}

func TestAnUpdateWithNoUsableHookRemovesAStoredOneAndOneThatDoesNotDeclareItDoesToo(t *testing.T) {
	f := newFixture(t)
	f.setControl(controlJSON("https://demo.example/control", controlToken), "")
	if st := f.launchAndRun(t, "ctl"); len(st.ControlCipher) == 0 {
		t.Fatal("no hook stored")
	}
	// The next version prints an unusable value.
	f.setControl(controlJSON("http://demo.example/control", controlToken), "")
	f.pushChange(t, "ctl", testenv.ControlTF+"# v2\n")
	if _, err := runs.RequestUpdate(ctx, f.Services, runs.DefaultOf("ctl"), ann); err != nil {
		t.Fatal(err)
	}
	f.Lambda.Clear()
	f.run(t, runner.Event{DemoID: "ctl", RunID: f.state("ctl").RunID}, bigRun)
	if st := f.state("ctl"); len(st.ControlCipher) != 0 {
		t.Fatalf("the old hook is still stored: %+v", st)
	}
	if item, _ := f.Table.Get(ctx, "DEMO#ctl", "STATE"); item["controlCipher"] != nil {
		t.Fatal("the attribute is still stored")
	}

	// A demo that stops declaring the output has no hook after its update.
	f.setControl(controlJSON("https://demo.example/control", controlToken), "")
	f.launchAndRun(t, "both")
	if len(f.cipherOf(t, "both")) == 0 {
		t.Fatal("no hook stored for both")
	}
	f.pushChange(t, "both", testenv.SignedTF)
	if _, err := runs.RequestUpdate(ctx, f.Services, runs.DefaultOf("both"), ann); err != nil {
		t.Fatal(err)
	}
	f.Lambda.Clear()
	f.run(t, runner.Event{DemoID: "both", RunID: f.state("both").RunID}, bigRun)
	if len(f.cipherOf(t, "both")) != 0 {
		t.Fatal("a hook is stored for a demo that no longer declares one")
	}
}

func TestAHookThatCannotBeEncryptedFailsTheRunWithAFixedMessage(t *testing.T) {
	f := newFixture(t)
	f.setControl(controlJSON("https://demo.example/control", controlToken), "")
	f.Settings.KMSKeyID = "no-such-key"
	ev := f.launch(t, "ctl")
	if got := f.run(t, ev, bigRun); got != "failed" {
		t.Fatalf("result %q", got)
	}
	st := f.state("ctl")
	if st.Status != runs.LaunchFailed || !strings.Contains(st.Error, "control hook") || strings.Contains(st.Error, "no-such-key") || strings.Contains(st.LogTail, controlToken) {
		t.Fatalf("state %+v", st)
	}
}

func TestAnOldRunEventAndAnOldStateStillRun(t *testing.T) {
	f := newFixture(t)
	ev := f.launch(t, "plain")
	// The event as it was sent before the control hook: no control field.
	old := `{"demoId":"plain","instance":"","runId":"` + ev.RunID + `","resumes":0}`
	var decoded runner.Event
	if err := json.Unmarshal([]byte(old), &decoded); err != nil || decoded.Control != nil {
		t.Fatalf("%+v, %v", decoded, err)
	}
	resp, err := f.runner.Handle(ctx, decoded, func() time.Duration { return bigRun })
	if err != nil || resp.Result != "running" || resp.Control != nil {
		t.Fatalf("%+v, %v", resp, err)
	}
	// The state item as the previous release wrote it: none of the new attributes.
	item, _ := f.Table.Get(ctx, "DEMO#plain", "STATE")
	for _, attr := range []string{"accessLinks", "controlCipher"} {
		delete(item, attr)
	}
	if err := f.Table.Put(ctx, item, nil); err != nil {
		t.Fatal(err)
	}
	st := f.state("plain")
	if st == nil || st.Status != runs.Running || st.SignedLinks() || len(st.ControlCipher) != 0 || st.Controllable() != true {
		t.Fatalf("state %+v", st)
	}
	if pub := st.Public(); pub.HasControl {
		t.Fatal("an old instance claims a hook")
	}
}

// dbSet is an update that sets one attribute.
func dbSet(name string, value any) db.Update { return db.Update{Set: map[string]any{name: value}} }

// storeHook encrypts a hook as the runner does, and stores it on the default instance of a demo.
func (f *fixture) storeHook(t *testing.T, demo, hook string) {
	t.Helper()
	enc, err := f.KMS.Encrypt(ctx, &kms.EncryptInput{
		KeyId: &f.Settings.KMSKeyID, Plaintext: []byte(hook),
		EncryptionContext: map[string]string{"launchpad:demo": demo, "launchpad:instance": "default"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Table.Update(ctx, "DEMO#"+demo, "STATE", dbSet("controlCipher", enc.CiphertextBlob), nil); err != nil {
		t.Fatal(err)
	}
}

func TestATokenOfSixteenCharactersIsEnoughForTheControlHookAndFifteenIsNot(t *testing.T) {
	f := newFixture(t)
	f.setControl(controlJSON("https://demo.example/control", strings.Repeat("t", 16)), "")
	if st := f.launchAndRun(t, "ctl"); len(st.ControlCipher) == 0 {
		t.Fatalf("a 16 character token was refused:\n%s", st.LogTail)
	}
	g := newFixture(t)
	g.setControl(controlJSON("https://demo.example/control", strings.Repeat("t", 15)), "")
	st := g.launchAndRun(t, "ctl")
	if len(st.ControlCipher) != 0 || !strings.Contains(st.LogTail, "under 16 characters") {
		t.Fatalf("a 15 character token was stored:\n%s", st.LogTail)
	}
}

func TestTheShutdownHooksTokenRuleIsUnchanged(t *testing.T) {
	// A demo from before has a shutdown token of any length. Only the control hook asks for 16.
	f := newFixture(t)
	d := f.demoServer(t, `{"ok":true}`, 200)
	f.run(t, f.launch(t, "plain"), bigRun)
	out, _ := json.Marshal(map[string]string{"url": d.URL + "/shutdown", "token": "short"})
	f.hook = string(out)
	f.install("ok", "http://demo.example")
	if _, err := runs.RequestTeardown(ctx, f.Services, runs.DefaultOf("plain"), ann); err != nil {
		t.Fatal(err)
	}
	if got := f.run(t, runner.Event{DemoID: "plain", RunID: f.state("plain").RunID}, bigRun); got != "destroyed" || d.count() != 1 {
		t.Fatalf("result %q, %d requests", got, d.count())
	}
}

// --- an output that cannot be read is not an output that is gone --------------------------------------------

func TestAControlOutputThatFailsToReadOnceOrTwiceIsReadAgain(t *testing.T) {
	f := newFixture(t)
	f.controlFails = 2
	f.setControl(controlJSON("https://demo.example/control", controlToken), "")
	st := f.launchAndRun(t, "ctl")
	if len(st.ControlCipher) == 0 {
		t.Fatalf("the hook was not stored after the output was read on the third try:\n%s", st.LogTail)
	}
	if got := f.called("terraform output -raw launchpad_control"); got != 3 {
		t.Fatalf("%d reads", got)
	}
}

func TestAControlOutputThatCannotBeReadKeepsTheHookTheInstanceHad(t *testing.T) {
	f := newFixture(t)
	f.setControl(controlJSON("https://demo.example/control", controlToken), "")
	before := f.launchAndRun(t, "ctl")
	if len(before.ControlCipher) == 0 {
		t.Fatal("no hook stored")
	}
	// The next version applies, and then Terraform cannot read the output however often it is asked.
	f.controlFails = 99
	f.install("ok", "http://demo.example")
	f.pushChange(t, "ctl", testenv.ControlTF+"# v2\n")
	if _, err := runs.RequestUpdate(ctx, f.Services, runs.DefaultOf("ctl"), ann); err != nil {
		t.Fatal(err)
	}
	f.Lambda.Clear()
	reads := f.called("terraform output -raw launchpad_control")
	if got := f.run(t, runner.Event{DemoID: "ctl", RunID: f.state("ctl").RunID}, bigRun); got != "running" {
		t.Fatalf("result %q", got)
	}
	after := f.state("ctl")
	if !reflect.DeepEqual(after.ControlCipher, before.ControlCipher) {
		t.Fatalf("the hook was lost, or changed, because one read failed")
	}
	if item, _ := f.Table.Get(ctx, "DEMO#ctl", "STATE"); item["controlCipher"] == nil {
		t.Fatal("the attribute was removed")
	}
	if got := f.called("terraform output -raw launchpad_control") - reads; got != 3 {
		t.Fatalf("%d reads, want 3", got)
	}
	if !strings.Contains(after.LogTail, "left as it is") || !strings.Contains(f.Logs(), "Could not read the control output") {
		t.Fatalf("nothing says that the hook was kept:\n%s", after.LogTail)
	}
	if after.Status != runs.Running || after.Error != "" {
		t.Fatalf("state %+v", after)
	}
}

func TestAnInstanceWithNoHookAndAnOutputThatCannotBeReadStillHasNone(t *testing.T) {
	f := newFixture(t)
	f.controlFails = 99
	f.setControl(controlJSON("https://demo.example/control", controlToken), "")
	st := f.launchAndRun(t, "ctl")
	if st.Status != runs.Running || len(st.ControlCipher) != 0 {
		t.Fatalf("state %+v", st)
	}
}

func TestAHookIsStillRemovedWhenTheOutputIsReadAndIsUnusableOrTheDemoNoLongerDeclaresIt(t *testing.T) {
	f := newFixture(t)
	f.setControl(controlJSON("https://demo.example/control", controlToken), "")
	if st := f.launchAndRun(t, "ctl"); len(st.ControlCipher) == 0 {
		t.Fatal("no hook")
	}
	// Read fine, and empty: the demo has no hook any more.
	f.setControl("", "")
	f.pushChange(t, "ctl", testenv.ControlTF+"# v2\n")
	if _, err := runs.RequestUpdate(ctx, f.Services, runs.DefaultOf("ctl"), ann); err != nil {
		t.Fatal(err)
	}
	f.Lambda.Clear()
	f.run(t, runner.Event{DemoID: "ctl", RunID: f.state("ctl").RunID}, bigRun)
	if st := f.state("ctl"); len(st.ControlCipher) != 0 {
		t.Fatalf("an empty output left the hook in place")
	}
}

func TestACommandEventWithNoCommandIsRefusedAndDoesNotPanic(t *testing.T) {
	f := newFixture(t)
	reply, err := f.runner.Control(ctx, runner.Event{DemoID: "ctl"})
	if err != nil || reply.Outcome != "invalid_command" {
		t.Fatalf("%+v, %v", reply, err)
	}
}
