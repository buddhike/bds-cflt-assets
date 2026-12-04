// Package address checks the email address a person types to ask for access.
//
// The address is the only text a person supplies that ends up in a header, in a text message to the
// admin, and in a table key, so it is held to a narrow form: plain ASCII, exactly one address, no
// display name, no comment, no quoted part. See "Email sign in for a user" in docs/specs/001_design.md.
package address

import (
	"net/mail"
	"strings"

	"launchpad/internal/apperr"
)

// MaxLength is the longest an address may be, in bytes. It is the limit of RFC 5321 for a path.
const MaxLength = 254

// Codes of the two answers, which are stable for the page.
const (
	InvalidEmail     = "invalid_email"
	DomainNotAllowed = "domain_not_allowed"
)

func invalid() *apperr.Error {
	return apperr.BadRequest(InvalidEmail, "Enter your email address")
}

func notAllowed() *apperr.Error {
	// It must not list the domains: a visitor could otherwise learn which ones are let in.
	return apperr.BadRequest(DomainNotAllowed, "That address cannot ask for access to Launchpad")
}

// Normalise turns what a person typed into the address Launchpad uses everywhere, or a 400
// invalid_email. It trims surrounding white space and lower-cases, after it has checked that every byte
// is between 0x21 and 0x7e. That rules out spaces, control characters (so CR and LF) and non-ASCII
// text, and it comes first so that no Unicode case mapping can turn a character into an ASCII one.
// It then asks net/mail to parse the address, and requires that what it reads is exactly the input,
// which rules out a display name, angle brackets, a comment and a quoted local part.
//
// It looks at the text only. Whether the domain is let in is Allowed.
func Normalise(raw any) (string, error) {
	text, ok := raw.(string)
	if !ok {
		return "", invalid()
	}
	text = strings.TrimSpace(text)
	if text == "" || len(text) > MaxLength {
		return "", invalid()
	}
	for i := 0; i < len(text); i++ {
		if text[i] < 0x21 || text[i] > 0x7e {
			return "", invalid()
		}
	}
	text = asciiLower(text)
	if strings.Count(text, "@") != 1 {
		return "", invalid()
	}
	parsed, err := mail.ParseAddress(text)
	if err != nil || parsed.Address != text {
		return "", invalid()
	}
	return text, nil
}

// Plain reports whether s is an address Normalise would leave as it is. It is for code that is handed
// an address and must put it into a header or a message: it does not trust the caller to have checked.
func Plain(s string) bool {
	got, err := Normalise(s)
	return err == nil && got == s
}

// Domain is the part of a normalised address after the @.
func Domain(addr string) string {
	_, domain, _ := strings.Cut(addr, "@")
	return domain
}

// CheckDomain returns a 400 domain_not_allowed unless the address's domain is exactly one of the
// allowed ones. A subdomain does not match: example.test does not allow mail.example.test or
// example.test.evil.test. With no domains, every address fails.
func CheckDomain(addr string, allowed []string) error {
	domain := Domain(addr)
	for _, a := range allowed {
		if a != "" && domain == a {
			return nil
		}
	}
	return notAllowed()
}

// Parse is Normalise and CheckDomain.
func Parse(raw any, allowed []string) (string, error) {
	addr, err := Normalise(raw)
	if err != nil {
		return "", err
	}
	if err := CheckDomain(addr, allowed); err != nil {
		return "", err
	}
	return addr, nil
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}
