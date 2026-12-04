package config

import (
	"strings"
	"testing"
)

func env(values map[string]string) func(string) string {
	return func(k string) string { return values[k] }
}

var required = map[string]string{"TABLE_NAME": "t", "KMS_KEY_ID": "k", "SUPER_USER_EMAIL": "  Boss@Example.test "}

func with(extra map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range required {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func TestDefaults(t *testing.T) {
	s, err := FromEnv(env(required))
	if err != nil {
		t.Fatal(err)
	}
	if s.SuperUserEmail != "boss@example.test" || s.DemosPath != "demos" || s.DemosRef != "main" || s.DemosRepo != "buddhike/bds-cflt-assets" ||
		s.Region != "us-east-1" || s.SessionHours != 12 || s.StateBucket != "" || s.SignInSecret != "" {
		t.Fatalf("%+v", s)
	}
	if s.SMTPHost != "smtp.gmail.com" || s.SMTPPort != 587 || s.SMTPSecret != "" || s.AccessSigningKeyID != "" {
		t.Fatalf("the sender and signing defaults are wrong: %+v", s)
	}
}

func TestWithNoDomainsEmailSignInIsClosedNotOpen(t *testing.T) {
	for _, value := range []string{"", "   ", " \t "} {
		s, err := FromEnv(env(with(map[string]string{"ALLOWED_EMAIL_DOMAINS": value})))
		if err != nil {
			t.Fatalf("%q: %v", value, err)
		}
		if len(s.AllowedEmailDomains) != 0 {
			t.Fatalf("%q allowed %v", value, s.AllowedEmailDomains)
		}
	}
	s, err := FromEnv(env(required))
	if err != nil || len(s.AllowedEmailDomains) != 0 {
		t.Fatalf("unset allowed %v, %v", s.AllowedEmailDomains, err)
	}
}

func TestDomainsAreTrimmedLowerCasedAndDeduplicated(t *testing.T) {
	s, err := FromEnv(env(with(map[string]string{"ALLOWED_EMAIL_DOMAINS": " Example.TEST, corp.example.test ,example.test "})))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(s.AllowedEmailDomains, "|"); got != "example.test|corp.example.test" {
		t.Fatalf("domains %q", got)
	}
}

// malformedDomains are lists that are not accepted. The template's AllowedPattern is held to the same table.
var malformedDomains = []string{
	"example", "*.example.test", ".example.test", "example.test.", "ana@example.test", "https://example.test", "example.test/path",
	"exam ple.test", "a..test", "-a.test", "a-.test", "a_b.test", "example.test,,other.test", "example.test,", ",example.test",
	"exämple.test", strings.Repeat("a", 64) + ".test", "ok.test," + strings.Repeat("b", 64) + ".test", "test." + strings.Repeat("c", 64), "*",
	"a.test;b.test", "a.test b.test", "a.test\nb.test", "a.test,\n", "[::1]", "1.2.3.4:80",
}

// goodDomains are lists that are accepted.
var goodDomains = []string{
	"example.test", "Example.TEST", " example.test ", "a.test,b.test", "a.test, b.test", "mail.example.test", "a-b.c-d.test",
	"x1.y2.z3", strings.Repeat("a", 63) + ".test", "a." + strings.Repeat("b", 63), "a.test,b.test,c.test", "1.2.3.4", "xn--bcher-kva.example",
}

func TestAMalformedDomainIsAnErrorAndNotASilentWidening(t *testing.T) {
	for _, value := range malformedDomains {
		if _, err := FromEnv(env(with(map[string]string{"ALLOWED_EMAIL_DOMAINS": value}))); err == nil {
			t.Errorf("ALLOWED_EMAIL_DOMAINS=%q was accepted", value)
		}
	}
	for _, value := range goodDomains {
		if _, err := FromEnv(env(with(map[string]string{"ALLOWED_EMAIL_DOMAINS": value}))); err != nil {
			t.Errorf("ALLOWED_EMAIL_DOMAINS=%q was refused: %v", value, err)
		}
	}
}

func TestMissingRequiredVariablesAreAllNamed(t *testing.T) {
	_, err := FromEnv(env(map[string]string{}))
	if err == nil {
		t.Fatal("want an error")
	}
	for _, name := range []string{"TABLE_NAME", "KMS_KEY_ID", "SUPER_USER_EMAIL"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("%q does not name %s", err, name)
		}
	}
}

func TestABadSessionLengthIsAnError(t *testing.T) {
	for _, v := range []string{"abc", "0", "-2", "1.5"} {
		if _, err := FromEnv(env(with(map[string]string{"SESSION_HOURS": v}))); err == nil {
			t.Errorf("SESSION_HOURS=%q was accepted", v)
		}
	}
}

func TestABadSMTPPortIsAnError(t *testing.T) {
	for _, v := range []string{"abc", "0", "-1", "65536", "587.5"} {
		if _, err := FromEnv(env(with(map[string]string{"SMTP_PORT": v}))); err == nil {
			t.Errorf("SMTP_PORT=%q was accepted", v)
		}
	}
}

func TestNothingNewIsRequired(t *testing.T) {
	// The runner has no use for the sign-in settings, and an older template sets none of them.
	if _, err := FromEnv(env(required)); err != nil {
		t.Fatal(err)
	}
}
