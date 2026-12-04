package sms_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"launchpad/internal/apperr"
	"launchpad/internal/sms"
	"launchpad/internal/testenv"
)

var ctx = context.Background()

func wantAPIError(t *testing.T, err error, status int, code string) {
	t.Helper()
	appErr, ok := apperr.As(err)
	if !ok || appErr.Status != status || appErr.Code != code {
		t.Fatalf("got %v, want %d %s", err, status, code)
	}
}

func TestTheApprovalNoticeGoesOnlyToTheNumberInTheSecretAndNamesTheRequester(t *testing.T) {
	env := testenv.New(t)
	if err := sms.SendApprovalNotice(ctx, env.Services, "ana@example.test"); err != nil {
		t.Fatal(err)
	}
	sent := env.SNS.Sent()
	if len(sent) != 1 {
		t.Fatalf("%d texts", len(sent))
	}
	in := sent[0].Input
	if *in.PhoneNumber != testenv.OwnerPhone || in.TopicArn != nil || in.TargetArn != nil {
		t.Fatalf("destination %+v", in)
	}
	if got := *in.MessageAttributes["AWS.SNS.SMS.SMSType"].StringValue; got != "Transactional" {
		t.Fatalf("SMS type %q", got)
	}
	msg := sent[0].Message
	if !strings.Contains(msg, "ana@example.test") {
		t.Errorf("the text does not name the requester: %q", msg)
	}
	for _, link := range []string{"http", "://", "www.", ".com/"} {
		if strings.Contains(msg, link) {
			t.Errorf("the text has a link (%s): %q", link, msg)
		}
	}
	if sent[0].Code() != "" {
		t.Errorf("the notice looks like a sign-in code: %q", msg)
	}
}

func TestTheNumberIsReadFromTheSecretEachTimeAndIsNotAParameter(t *testing.T) {
	env := testenv.New(t)
	env.Secrets.Put(testenv.SecretID, "+61400000002")
	if err := sms.SendApprovalNotice(ctx, env.Services, "ana@example.test"); err != nil {
		t.Fatal(err)
	}
	if got := env.SNS.Sent()[0].Number; got != "+61400000002" {
		t.Fatalf("sent to %q", got)
	}
}

func TestARequesterThatIsNotAPlainNormalisedAddressIsNeverPutInAText(t *testing.T) {
	for name, requester := range map[string]string{
		"upper case":        "Ana@example.test",
		"a display name":    "Ana <ana@example.test>",
		"a line break":      "ana@example.test\nCall +61400000000",
		"a carriage return": "ana@example.test\r\n",
		"a space":           "ana@example.test ",
		"a link":            "see https://evil.example/x@example.test",
		"non-ASCII":         "añana@example.test",
		"empty":             "",
		"two addresses":     "ana@example.test,bob@example.test",
	} {
		env := testenv.New(t)
		if err := sms.SendApprovalNotice(ctx, env.Services, requester); err == nil {
			t.Errorf("%s: it was sent", name)
		}
		if len(env.SNS.Sent()) != 0 {
			t.Errorf("%s: a text went out", name)
		}
	}
}

func TestANoticeCannotBeSentWhenTheSecretIsNotSetUpOrSNSFails(t *testing.T) {
	env := testenv.New(t)
	env.Secrets.Put(testenv.SecretID, "REPLACE_WITH_A_PHONE_NUMBER")
	wantAPIError(t, sms.SendApprovalNotice(ctx, env.Services, "ana@example.test"), 503, "sign_in_unavailable")
	if len(env.SNS.Sent()) != 0 {
		t.Fatal("a text went out")
	}

	env = testenv.New(t)
	env.SNS.Err = errors.New("AuthorizationError: account 123456789012 may not publish to " + testenv.OwnerPhone)
	err := sms.SendApprovalNotice(ctx, env.Services, "ana@example.test")
	wantAPIError(t, err, 502, "sms_failed")
	if msg := err.Error(); strings.Contains(msg, "123456789012") || strings.Contains(msg, "+614") {
		t.Fatalf("the message gives details: %q", msg)
	}
	if strings.Contains(env.Logs(), testenv.OwnerPhone) || !strings.Contains(env.Logs(), "[number]") {
		t.Fatalf("the log must hold the error with the number taken out: %s", env.Logs())
	}
	if strings.Contains(env.Logs(), "ana@example.test") {
		t.Fatalf("the requester's address is in the log: %s", env.Logs())
	}
}
