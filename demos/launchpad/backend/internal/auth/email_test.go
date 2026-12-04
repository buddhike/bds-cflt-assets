package auth_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"launchpad/internal/access"
	"launchpad/internal/auth"
	"launchpad/internal/db"
	"launchpad/internal/mail"
	"launchpad/internal/testenv"
	"launchpad/internal/users"
)

const (
	ana = "ana@example.test"
	bob = "bob@example.test"
)

// approved makes a request for addr and approves it, as the admin would.
func approved(t *testing.T, env *testenv.Env, addr string) {
	t.Helper()
	if _, _, err := access.Ensure(ctx, env.Services, addr); err != nil {
		t.Fatal(err)
	}
	if _, err := access.Approve(ctx, env.Services, addr); err != nil {
		t.Fatal(err)
	}
}

func startEmail(t *testing.T, env *testenv.Env, addr any) string {
	t.Helper()
	state, err := auth.StartEmail(ctx, env.Services, addr)
	if err != nil {
		t.Fatalf("StartEmail(%v): %v", addr, err)
	}
	return state
}

// emailSignIn signs an approved address in with the code that was emailed to it.
func emailSignIn(t *testing.T, env *testenv.Env, addr string) *auth.Result {
	t.Helper()
	if got := startEmail(t, env, addr); got != "code_sent" {
		t.Fatalf("state %q", got)
	}
	res, err := auth.VerifyEmail(ctx, env.Services, addr, env.Mail.LastCode())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func nothingWasSent(t *testing.T, env *testenv.Env) {
	t.Helper()
	if len(env.Mail.Sent()) != 0 || len(env.SNS.Sent()) != 0 {
		t.Fatalf("something was sent: %d emails, %d texts", len(env.Mail.Sent()), len(env.SNS.Sent()))
	}
}

func TestAnApprovedAddressGetsACodeByEmailAndSignsInAsAUser(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	res := emailSignIn(t, env, ana)

	sent := env.Mail.Sent()
	if len(sent) != 1 || sent[0].To != ana || sent[0].Subject != mail.SubjectCode {
		t.Fatalf("sent %+v", sent)
	}
	if !strings.Contains(sent[0].Body, "10 minutes") || strings.Contains(sent[0].Body, "http") {
		t.Fatalf("body %q", sent[0].Body)
	}
	if res.User.Email != ana || res.User.Role != "user" {
		t.Fatalf("user %+v", res.User)
	}
	user, err := auth.SessionUser(ctx, env.Services, res.Token)
	if err != nil || user.Email != ana || user.Role != "user" {
		t.Fatalf("session user %+v, %v", user, err)
	}
	if stored, _ := users.Get(ctx, env.Services, ana); stored == nil || stored.Role != "user" {
		t.Fatalf("profile %+v", stored)
	}
	if len(env.SNS.Sent()) != 0 {
		t.Fatal("the admin's phone was texted for an approved person's code")
	}
	emitted := env.Emitted()
	for _, want := range []string{`"EmailCodeSent":1`, `"UserRegistered":1`, `"SignInSucceeded":1`} {
		if !strings.Contains(emitted, want) {
			t.Errorf("no %s in %s", want, emitted)
		}
	}
}

func TestTheProfileOfAUserIsCreatedOnce(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	emailSignIn(t, env, ana)
	first, _ := users.Get(ctx, env.Services, ana)
	env.Advance(time.Hour)
	emailSignIn(t, env, ana)
	again, _ := users.Get(ctx, env.Services, ana)
	if first.CreatedAt != again.CreatedAt || strings.Count(env.Emitted(), `"UserRegistered":1`) != 1 {
		t.Fatalf("first %+v, again %+v", first, again)
	}
}

// --- the states ------------------------------------------------------------------

func TestANewAddressBecomesAPendingRequestAndTextsTheAdminOnce(t *testing.T) {
	env := testenv.New(t)
	if got := startEmail(t, env, "Ana@Example.TEST "); got != "pending" {
		t.Fatalf("state %q", got)
	}
	req, _ := access.Get(ctx, env.Services, ana)
	if req == nil || req.Status != "pending" || !req.Notified {
		t.Fatalf("request %+v", req)
	}
	if got := env.SNS.Sent(); len(got) != 1 || got[0].Number != testenv.OwnerPhone || !strings.Contains(got[0].Message, ana) {
		t.Fatalf("texts %+v", got)
	}
	if len(env.Mail.Sent()) != 0 {
		t.Fatal("a pending person was emailed")
	}
	// Asking again does not text the admin again, and does not create a second request.
	env.Advance(time.Minute)
	if got := startEmail(t, env, ana); got != "pending" {
		t.Fatalf("state %q", got)
	}
	if n := len(env.SNS.Sent()); n != 1 {
		t.Fatalf("%d texts for one person", n)
	}
	if list, _, _ := access.List(ctx, env.Services); len(list) != 1 {
		t.Fatalf("%d requests", len(list))
	}
	if got := strings.Count(env.Emitted(), `"ApprovalRequested":1`); got != 1 {
		t.Fatalf("ApprovalRequested counted %d times", got)
	}
}

func TestADeniedAddressIsToldSoAndNothingIsSent(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	if _, err := access.Deny(ctx, env.Services, ana); err != nil {
		t.Fatal(err)
	}
	if got := startEmail(t, env, ana); got != "denied" {
		t.Fatalf("state %q", got)
	}
	nothingWasSent(t, env)
	if item, _ := env.Table.Get(ctx, "OTP#email:"+ana, "OTP"); item != nil {
		t.Fatal("a code was stored for a denied address")
	}
}

func TestTheAdminsAddressIsToldToUseThePhoneAndNothingIsStoredSentOrTexted(t *testing.T) {
	env := testenv.New(t)
	for _, typed := range []string{testenv.OwnerEmail, strings.ToUpper(testenv.OwnerEmail), "  " + testenv.OwnerEmail + "\n"} {
		if got := startEmail(t, env, typed); got != "admin" {
			t.Fatalf("%q: state %q", typed, got)
		}
	}
	nothingWasSent(t, env)
	if item, _ := env.Table.Get(ctx, "ACCESS", testenv.OwnerEmail); item != nil {
		t.Fatalf("a request was made for the admin: %v", item)
	}
	if item, _ := env.Table.Get(ctx, "OTP#email:"+testenv.OwnerEmail, "OTP"); item != nil {
		t.Fatal("a code was stored for the admin's address")
	}
}

func TestApprovingAPendingRequestTurnsTheNextAskIntoACode(t *testing.T) {
	env := testenv.New(t)
	if got := startEmail(t, env, ana); got != "pending" {
		t.Fatalf("state %q", got)
	}
	if _, err := access.Approve(ctx, env.Services, ana); err != nil {
		t.Fatal(err)
	}
	if got := startEmail(t, env, ana); got != "code_sent" {
		t.Fatalf("state %q", got)
	}
	if env.Mail.LastCode() == "" {
		t.Fatal("no code was emailed")
	}
}

func TestASuppressedRequestIsStillPendingAndIsTextedByALaterAsk(t *testing.T) {
	env := testenv.New(t)
	for _, p := range []string{"a@example.test", "b@example.test", "c@example.test", ana} {
		if got := startEmail(t, env, p); got != "pending" {
			t.Fatalf("%s: state %q", p, got)
		}
	}
	if n := len(env.SNS.Sent()); n != 3 {
		t.Fatalf("%d texts, want 3", n)
	}
	if req, _ := access.Get(ctx, env.Services, ana); req.Notified {
		t.Fatal("the suppressed request is marked notified")
	}
	env.Advance(time.Hour)
	startEmail(t, env, ana)
	if n := len(env.SNS.Sent()); n != 4 {
		t.Fatalf("%d texts after the next window opened, want 4", n)
	}
	// And a request that was texted is not texted by every ask in the new window.
	startEmail(t, env, ana)
	startEmail(t, env, "a@example.test")
	if n := len(env.SNS.Sent()); n != 4 {
		t.Fatalf("%d texts: a notified request was texted again", n)
	}
}

func TestAFailingTextNeverChangesTheAnswerOfAPendingRequest(t *testing.T) {
	env := testenv.New(t)
	env.SNS.Err = errors.New("AuthorizationError")
	if got := startEmail(t, env, ana); got != "pending" {
		t.Fatalf("state %q", got)
	}
	env.Secrets.Put(testenv.SecretID, "REPLACE_WITH_A_PHONE_NUMBER")
	if got := startEmail(t, env, bob); got != "pending" {
		t.Fatalf("state %q", got)
	}
}

// --- what is let in --------------------------------------------------------------

func TestAnAddressThatIsNotAllowedOrNotPlainIsRefusedBeforeAnythingIsStored(t *testing.T) {
	cases := []struct {
		name   string
		typed  any
		status string
	}{
		{"another domain", "ana@other.test", "domain_not_allowed"},
		{"a subdomain", "ana@mail.example.test", "domain_not_allowed"},
		{"the domain as a prefix", "ana@example.test.evil.test", "domain_not_allowed"},
		{"the domain as a suffix", "ana@evilexample.test", "domain_not_allowed"},
		{"a quoted local part", `"ana"@example.test`, "invalid_email"},
		{"a quoted at", `"a@other.test"@example.test`, "invalid_email"},
		{"a display name", "Ana <ana@example.test>", "invalid_email"},
		{"angle brackets", "<ana@example.test>", "invalid_email"},
		{"non-ASCII", "añana@example.test", "invalid_email"},
		{"a header injection", "ana@example.test\r\nBcc: evil@example.test", "invalid_email"},
		{"a line feed", "ana@example.test\nBcc: evil@example.test", "invalid_email"},
		{"two addresses", "ana@example.test,bob@example.test", "invalid_email"},
		{"not text", 42, "invalid_email"},
		{"nothing", nil, "invalid_email"},
		{"empty", "", "invalid_email"},
		{"too long", strings.Repeat("a", 250) + "@example.test", "invalid_email"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := testenv.New(t)
			_, err := auth.StartEmail(ctx, env.Services, c.typed)
			wantAPIError(t, err, 400, c.status)
			if strings.Contains(err.Error(), "example.test") {
				t.Errorf("the answer names a domain: %v", err)
			}
			nothingWasSent(t, env)
			if list, _, _ := access.List(ctx, env.Services); len(list) != 0 {
				t.Fatalf("a request was stored: %+v", list)
			}
		})
	}
}

func TestWithNoAllowedDomainsEmailSignInIsClosedToEveryone(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	env.Settings.AllowedEmailDomains = nil
	for _, typed := range []string{ana, bob, testenv.OwnerEmail} {
		_, err := auth.StartEmail(ctx, env.Services, typed)
		wantAPIError(t, err, 400, "domain_not_allowed")
	}
	_, err := auth.VerifyEmail(ctx, env.Services, ana, "123456")
	wantAPIError(t, err, 400, "invalid_code")
	nothingWasSent(t, env)
}

func TestSeveralDomainsAreEachExact(t *testing.T) {
	env := testenv.New(t)
	env.Settings.AllowedEmailDomains = []string{"example.test", "corp.example.test"}
	for _, typed := range []string{"a@example.test", "a@corp.example.test"} {
		if got := startEmail(t, env, typed); got != "pending" {
			t.Errorf("%s: %q", typed, got)
		}
	}
	_, err := auth.StartEmail(ctx, env.Services, "a@sub.corp.example.test")
	wantAPIError(t, err, 400, "domain_not_allowed")
}

// --- the code of an address ---------------------------------------------------------

func TestACodeOfAnAddressFollowsTheRulesOfTheAdminsCode(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	startEmail(t, env, ana)

	// 30 seconds between sends.
	_, err := auth.StartEmail(ctx, env.Services, ana)
	wantAPIError(t, err, 429, "too_soon")
	if n := len(env.Mail.Sent()); n != 1 {
		t.Fatalf("%d emails, want 1", n)
	}
	// 10 an hour.
	for range auth.MaxSendsPerHour - 1 {
		env.Advance(resend)
		startEmail(t, env, ana)
	}
	if n := len(env.Mail.Sent()); n != auth.MaxSendsPerHour {
		t.Fatalf("%d emails, want %d", n, auth.MaxSendsPerHour)
	}
	env.Advance(resend)
	_, err = auth.StartEmail(ctx, env.Services, ana)
	wantAPIError(t, err, 429, "too_many")
	if n := len(env.Mail.Sent()); n != auth.MaxSendsPerHour {
		t.Fatalf("the hourly limit did not hold: %d emails", n)
	}
	env.Advance(time.Hour)
	startEmail(t, env, ana)
	if n := len(env.Mail.Sent()); n != auth.MaxSendsPerHour+1 {
		t.Fatalf("a new hour must allow an email: %d", n)
	}
}

func TestEachAddressHasItsOwnCodeAndItsOwnLimits(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	approved(t, env, bob)
	startEmail(t, env, ana)
	anaCode := env.Mail.LastCode()
	startEmail(t, env, bob) // not held back by ana's 30 seconds
	bobCode := env.Mail.LastCode()
	for _, addr := range []string{ana, bob} {
		if item, _ := env.Table.Get(ctx, "OTP#email:"+addr, "OTP"); item == nil {
			t.Fatalf("no OTP item for %s", addr)
		}
	}
	if item, _ := env.Table.Get(ctx, "OTP#owner", "OTP"); item != nil {
		t.Fatal("an address's code was stored as the admin's")
	}
	if anaCode != bobCode {
		if _, err := auth.VerifyEmail(ctx, env.Services, bob, anaCode); err == nil {
			t.Fatal("ana's code signed bob in")
		}
	}
	if res, err := auth.VerifyEmail(ctx, env.Services, ana, anaCode); err != nil || res.User.Email != ana {
		t.Fatalf("%+v, %v", res, err)
	}
}

func TestACodeOfAnAddressHasFiveGuessesTenMinutesAndOneUse(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	startEmail(t, env, ana)
	code := env.Mail.LastCode()
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	for range auth.MaxGuesses {
		_, err := auth.VerifyEmail(ctx, env.Services, ana, wrong)
		wantAPIError(t, err, 400, "invalid_code")
	}
	_, err := auth.VerifyEmail(ctx, env.Services, ana, code)
	wantAPIError(t, err, 400, "invalid_code") // the guesses are used up, so the right code fails too

	env.Advance(resend)
	startEmail(t, env, ana)
	code = env.Mail.LastCode()
	if _, err := auth.VerifyEmail(ctx, env.Services, ana, code); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.VerifyEmail(ctx, env.Services, ana, code); err == nil {
		t.Fatal("a code worked twice")
	}

	env.Advance(resend)
	startEmail(t, env, ana)
	code = env.Mail.LastCode()
	env.Advance(auth.OTPMinutes * time.Minute)
	if _, err := auth.VerifyEmail(ctx, env.Services, ana, code); err == nil {
		t.Fatal("an expired code worked")
	}
}

func TestANewCodeReplacesTheOldOneOfAnAddress(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	startEmail(t, env, ana)
	old := env.Mail.LastCode()
	env.Advance(resend)
	startEmail(t, env, ana)
	if old != env.Mail.LastCode() {
		if _, err := auth.VerifyEmail(ctx, env.Services, ana, old); err == nil {
			t.Fatal("the old code still works")
		}
	}
	if _, err := auth.VerifyEmail(ctx, env.Services, ana, env.Mail.LastCode()); err != nil {
		t.Fatalf("the new code does not work: %v", err)
	}
}

func TestTheCodeOfAnAddressIsNotStoredInClear(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	startEmail(t, env, ana)
	item, _ := env.Table.Get(ctx, "OTP#email:"+ana, "OTP")
	code := env.Mail.LastCode()
	for name, v := range item {
		if text, ok := v.(*types.AttributeValueMemberS); ok && strings.Contains(text.Value, code) {
			t.Errorf("attribute %s holds the code", name)
		}
	}
	if item["hash"] == nil || item["salt"] == nil {
		t.Errorf("no salted hash stored: %v", item)
	}
}

func TestEveryWrongWayToVerifyIsTheSameInvalidCode(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	startEmail(t, env, ana)
	code := env.Mail.LastCode()
	if _, _, err := access.Ensure(ctx, env.Services, bob); err != nil { // pending, never approved
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ email, code any }{
		"an address that is not approved": {bob, code},
		"an address that never asked":     {"nobody@example.test", code},
		"the admin's address":             {testenv.OwnerEmail, code},
		"a domain that is not allowed":    {"ana@other.test", code},
		"a malformed address":             {"ana@example.test\r\nBcc: x", code},
		"no address":                      {nil, code},
		"a short code":                    {ana, "12345"},
		"a code that is not text":         {ana, 123456},
		"letters":                         {ana, "abcdef"},
	} {
		_, err := auth.VerifyEmail(ctx, env.Services, c.email, c.code)
		if err == nil {
			t.Errorf("%s: it worked", name)
			continue
		}
		wantAPIError(t, err, 400, "invalid_code")
	}
	// None of that used one of ana's guesses or her code.
	if _, err := auth.VerifyEmail(ctx, env.Services, ana, code); err != nil {
		t.Fatalf("the right code no longer works: %v", err)
	}
}

func TestTheAdminCannotSignInByEmailEvenWithACodeInTheTable(t *testing.T) {
	env := testenv.New(t)
	// Plant what a bug could leave: an approved request and a code for the admin's own address.
	if err := db.PutAs(ctx, env.Table, access.Request{PK: "ACCESS", SK: testenv.OwnerEmail, Status: "approved"}, nil); err != nil {
		t.Fatal(err)
	}
	approved(t, env, ana)
	startEmail(t, env, ana)
	code := env.Mail.LastCode()
	_, err := auth.VerifyEmail(ctx, env.Services, testenv.OwnerEmail, code)
	wantAPIError(t, err, 400, "invalid_code")
}

func TestTheCodeFormatOfAnEmailSignInIsCheckedBeforeAnythingIsRead(t *testing.T) {
	env := testenv.New(t)
	env.DB = failingEverything{}
	for _, bad := range []any{"12345", "abcdef", "1234567", nil, 123456.0} {
		_, err := auth.VerifyEmail(ctx, env.Services, ana, bad)
		wantAPIError(t, err, 400, "invalid_code")
	}
	_, err := auth.VerifyEmail(ctx, env.Services, "ana@example.test\r\nBcc: x@example.test", "123456")
	wantAPIError(t, err, 400, "invalid_code")
}

// --- the email -----------------------------------------------------------------------

func TestACodeThatCannotBeEmailedIsHonestlyA502AndIsCountedByReason(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		reason string
	}{
		{"not set up", mail.ErrNotConfigured, "not_configured"},
		{"the send failed", errors.Join(mail.ErrSendFailed, errors.New("connect: refused")), "send_failed"},
		{"an error of another kind", errors.New("boom"), "error"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := testenv.New(t)
			approved(t, env, ana)
			env.Mail.Err = c.err
			_, err := auth.StartEmail(ctx, env.Services, ana)
			wantAPIError(t, err, 502, "mail_failed")
			if err.Error() != "We could not send the code" {
				t.Errorf("message %q", err.Error())
			}
			if want := `"reason":"` + c.reason + `"`; !strings.Contains(env.Emitted(), want) || !strings.Contains(env.Emitted(), `"EmailNotSent":1`) {
				t.Errorf("no %s in %s", want, env.Emitted())
			}
			if strings.Contains(env.Logs(), ana) || strings.Contains(env.Emitted(), ana) {
				t.Errorf("the address is in the logs or the metrics: %s", env.Logs())
			}
		})
	}
}

func TestTheAddressAndTheCodeAreNeverLogged(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	startEmail(t, env, ana)
	code := env.Mail.LastCode()
	if _, err := auth.VerifyEmail(ctx, env.Services, ana, "000000"); err == nil && code != "000000" {
		t.Fatal("a wrong code worked")
	}
	env.Mail.Err = mail.ErrNotConfigured
	env.Advance(resend)
	_, _ = auth.StartEmail(ctx, env.Services, ana)
	for _, secret := range []string{ana, code} {
		if strings.Contains(env.Logs(), secret) || strings.Contains(env.Emitted(), secret) {
			t.Errorf("%q is in the logs or the metrics", secret)
		}
	}
}

// --- sessions -----------------------------------------------------------------------

func TestADenyEndsASessionOnTheNextRequestAndAnApprovalRestoresIt(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	token := emailSignIn(t, env, ana).Token
	if _, err := auth.SessionUser(ctx, env.Services, token); err != nil {
		t.Fatal(err)
	}
	if _, err := access.Deny(ctx, env.Services, ana); err != nil {
		t.Fatal(err)
	}
	_, err := auth.SessionUser(ctx, env.Services, token)
	wantAPIError(t, err, 401, "unauthorized")
	if _, err := access.Approve(ctx, env.Services, ana); err != nil {
		t.Fatal(err)
	}
	if user, err := auth.SessionUser(ctx, env.Services, token); err != nil || user.Role != "user" {
		t.Fatalf("%+v, %v", user, err)
	}
	// Until it expires.
	env.Advance(time.Duration(env.Settings.SessionHours) * time.Hour)
	if _, err := auth.SessionUser(ctx, env.Services, token); err == nil {
		t.Fatal("an expired session worked")
	}
}

func TestASessionOfAPersonWhoseRequestIsGoneOrPendingIsRefused(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	token := emailSignIn(t, env, ana).Token
	if err := env.Table.Delete(ctx, "ACCESS", ana, nil); err != nil {
		t.Fatal(err)
	}
	_, err := auth.SessionUser(ctx, env.Services, token)
	wantAPIError(t, err, 401, "unauthorized")
	if err := db.PutAs(ctx, env.Table, access.Request{PK: "ACCESS", SK: ana, Status: "pending"}, nil); err != nil {
		t.Fatal(err)
	}
	_, err = auth.SessionUser(ctx, env.Services, token)
	wantAPIError(t, err, 401, "unauthorized")
}

func TestTheAdminSessionNeedsNoRequestAndIsTheAdminWhateverTheProfileSays(t *testing.T) {
	env := testenv.New(t)
	token := signIn(t, env).Token
	// A profile from before: its role is not what decides.
	if _, err := env.Table.Update(ctx, "USER#"+testenv.OwnerEmail, "PROFILE", db.Update{Set: map[string]any{"role": "user"}}, nil); err != nil {
		t.Fatal(err)
	}
	user, err := auth.SessionUser(ctx, env.Services, token)
	if err != nil || user.Role != "admin" {
		t.Fatalf("%+v, %v", user, err)
	}
	// A request for the admin's address, even a denied one, changes nothing.
	if err := db.PutAs(ctx, env.Table, access.Request{PK: "ACCESS", SK: testenv.OwnerEmail, Status: "denied"}, nil); err != nil {
		t.Fatal(err)
	}
	if user, err = auth.SessionUser(ctx, env.Services, token); err != nil || user.Role != "admin" {
		t.Fatalf("%+v, %v", user, err)
	}
	// And signing in again says admin too.
	env.Advance(resend)
	if res := signIn(t, env); res.User.Role != "admin" {
		t.Fatalf("%+v", res.User)
	}
}

func TestAUserWhoBecomesTheAdminByTheStackParameterIsTheAdmin(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	token := emailSignIn(t, env, ana).Token
	env.Settings.SuperUserEmail = ana
	user, err := auth.SessionUser(ctx, env.Services, token)
	if err != nil || user.Role != "admin" {
		t.Fatalf("%+v, %v", user, err)
	}
}

func TestOneUsersSessionNeverWorksForAnotherAddress(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	approved(t, env, bob)
	anaToken := emailSignIn(t, env, ana).Token
	if _, err := access.Deny(ctx, env.Services, bob); err != nil {
		t.Fatal(err)
	}
	user, err := auth.SessionUser(ctx, env.Services, anaToken)
	if err != nil || user.Email != ana {
		t.Fatalf("%+v, %v", user, err)
	}
}

func TestTheOwnersPhoneSignInIsUnchangedByEmailSignIn(t *testing.T) {
	env := testenv.New(t)
	approved(t, env, ana)
	startEmail(t, env, ana)
	// The admin's code is still the one in OTP#owner and still goes to the phone.
	res := signIn(t, env)
	if res.User.Role != "admin" || len(env.SNS.Sent()) != 1 || env.SNS.Sent()[0].Number != testenv.OwnerPhone {
		t.Fatalf("%+v, %d texts", res.User, len(env.SNS.Sent()))
	}
}
