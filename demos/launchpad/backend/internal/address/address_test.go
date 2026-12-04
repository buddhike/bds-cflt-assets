package address_test

import (
	"strings"
	"testing"

	"launchpad/internal/address"
	"launchpad/internal/apperr"
)

var allowed = []string{"example.test"}

func code(err error) string {
	if e, ok := apperr.As(err); ok {
		return e.Code
	}
	if err == nil {
		return ""
	}
	return "not an apperr: " + err.Error()
}

func TestAnAddressOnAnAllowedDomainIsAcceptedAndNormalised(t *testing.T) {
	for typed, want := range map[string]string{
		"ana@example.test":                   "ana@example.test",
		"  Ana@Example.TEST \t":              "ana@example.test",
		"ana+1@example.test":                 "ana+1@example.test",
		"a.b-c_d@example.test":               "a.b-c_d@example.test",
		"a!#$%&'*+/=?^_`{|}~-x@example.test": "a!#$%&'*+/=?^_`{|}~-x@example.test",
	} {
		got, err := address.Parse(typed, allowed)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", typed, got, err, want)
		}
	}
}

func TestAddressesWithPlusAreDifferentAddresses(t *testing.T) {
	a, _ := address.Normalise("ana+1@example.test")
	b, _ := address.Normalise("ana@example.test")
	if a == b {
		t.Fatalf("%q and %q are the same", a, b)
	}
}

func TestAnAddressOnADomainThatIsNotAllowedIsRefusedWithoutNamingTheDomains(t *testing.T) {
	for _, typed := range []string{
		"ana@other.test",
		"ana@mail.example.test",      // a subdomain is not the domain
		"ana@example.test.evil.test", // the domain is only a prefix
		"ana@evilexample.test",       // the domain is only a suffix
		"ana@example.testx",
		"ana@xexample.test",
		"ana@[127.0.0.1]",
		"ana@example",
	} {
		_, err := address.Parse(typed, allowed)
		if code(err) != "domain_not_allowed" {
			t.Errorf("%q: %v", typed, err)
			continue
		}
		if msg := err.Error(); strings.Contains(msg, "example.test") {
			t.Errorf("the answer names a domain: %q", msg)
		}
	}
}

func TestWithNoAllowedDomainsEveryAddressIsRefused(t *testing.T) {
	for _, list := range [][]string{nil, {}, {""}} {
		if _, err := address.Parse("ana@example.test", list); code(err) != "domain_not_allowed" {
			t.Errorf("%v: %v", list, err)
		}
	}
}

func TestAnythingButOnePlainAddressIsInvalid(t *testing.T) {
	invalid := map[string]any{
		"empty":                    "",
		"only spaces":              "   ",
		"not text":                 42,
		"nil":                      nil,
		"a list":                   []any{"ana@example.test"},
		"no at":                    "ana.example.test",
		"two ats":                  "a@b@example.test",
		"a quoted local part":      `"ana"@example.test`,
		"a quoted part with an at": `"a@b"@example.test`,
		"a quoted space":           `"a b"@example.test`,
		"a display name":           "Ana <ana@example.test>",
		"angle brackets":           "<ana@example.test>",
		"a comment":                "ana(comment)@example.test",
		"two addresses":            "ana@example.test,bob@example.test",
		"a semicolon":              "ana@example.test;",
		"a space inside":           "ana @example.test",
		"a leading dot":            ".ana@example.test",
		"consecutive dots":         "ana..x@example.test",
		"a trailing dot":           "ana@example.test.",
		"a tab inside":             "ana\t@example.test",
		"a line feed":              "ana@example.test\nBcc: evil@example.test",
		"a carriage return":        "ana@example.test\r\nBcc: evil@example.test",
		"a line feed inside":       "ana\n@example.test",
		"a nul":                    "ana\x00@example.test",
		"a delete character":       "ana\x7f@example.test",
		"non-ASCII in the local":   "añana@example.test",
		"non-ASCII in the domain":  "ana@exämple.test",
		"a Cyrillic look-alike":    "аna@example.test",
		"a full-width at":          "ana＠example.test",
		"a Kelvin sign":            "anK@example.test",
		"a non-breaking space":     "ana@example.test x",
		"too long":                 strings.Repeat("a", 250) + "@example.test",
	}
	for name, typed := range invalid {
		if _, err := address.Normalise(typed); code(err) != "invalid_email" {
			t.Errorf("%s: %q gave %v", name, typed, err)
		} else if strings.Contains(err.Error(), "example.test") {
			t.Errorf("%s: the answer names a domain: %v", name, err)
		}
		if _, err := address.Parse(typed, allowed); code(err) != "invalid_email" {
			t.Errorf("%s: Parse of %q gave %v", name, typed, err)
		}
	}
}

func TestTheLongestAddressIsAccepted(t *testing.T) {
	local := strings.Repeat("a", 254-len("@example.test"))
	if _, err := address.Normalise(local + "@example.test"); err != nil {
		t.Fatalf("254 bytes: %v", err)
	}
	if _, err := address.Normalise("a" + local + "@example.test"); err == nil {
		t.Fatal("255 bytes were accepted")
	}
}

func TestSurroundingWhiteSpaceIsTrimmedBeforeTheChecks(t *testing.T) {
	if got, err := address.Normalise(" \t ana@example.test \n"); err != nil || got != "ana@example.test" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestPlainRecognisesOnlyWhatNormaliseLeavesAlone(t *testing.T) {
	for typed, want := range map[string]bool{
		"ana@example.test": true, "Ana@example.test": false, " ana@example.test": false,
		"ana@example.test\r\n": false, "": false, "a b@example.test": false,
	} {
		if got := address.Plain(typed); got != want {
			t.Errorf("Plain(%q) = %v", typed, got)
		}
	}
}
