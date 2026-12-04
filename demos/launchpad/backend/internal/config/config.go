// Package config reads the settings the functions get from their environment.
package config

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// DefaultSMTPHost and DefaultSMTPPort are Gmail's submission service, which needs STARTTLS.
const (
	DefaultSMTPHost = "smtp.gmail.com"
	DefaultSMTPPort = 587
)

// domainPattern is a domain written as an operator would: at least two labels of letters, digits and
// hyphens, none starting or ending with a hyphen. A leading dot, a wildcard, an address, a URL and a
// bare word are all refused, so an entry cannot mean more than it says.
var domainPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// Settings are read once at start-up.
type Settings struct {
	TableName      string
	KMSKeyID       string
	StateBucket    string
	Region         string
	SuperUserEmail string // the one person who can sign in, lower case
	DemosRepo      string // owner/name
	DemosPath      string // directory in the repository that holds the demos
	DemosRef       string // branch or tag the demos are read from
	GitHubToken    string
	RunnerFunction string
	SignInSecret   string // ARN of the secret that holds the phone number codes go to
	SessionHours   int

	// AllowedEmailDomains are the domains whose people may ask for access, lower case. Nothing in it
	// means email sign-in is closed. It never means that every address is allowed.
	AllowedEmailDomains []string
	SMTPSecret          string // ARN of the secret that holds the Gmail sender: {"username", "password"}
	SMTPHost            string
	SMTPPort            int
	// AccessSigningKeyID is the KMS key that signs the links that open demos. The API signs with it and
	// the runner reads its public key.
	AccessSigningKeyID string
}

// FromEnv builds Settings from an environment lookup such as os.Getenv.
// TABLE_NAME, KMS_KEY_ID and SUPER_USER_EMAIL are required. Everything the email sign-in and
// the access links add is optional, so the runner, which needs none of it but the signing key,
// starts without it, and so does a function that an older template configured.
func FromEnv(getenv func(string) string) (Settings, error) {
	get := func(key, fallback string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return fallback
	}
	var missing []string
	require := func(key string) string {
		v := getenv(key)
		if v == "" {
			missing = append(missing, key)
		}
		return v
	}

	s := Settings{
		TableName:      require("TABLE_NAME"),
		KMSKeyID:       require("KMS_KEY_ID"),
		StateBucket:    getenv("STATE_BUCKET"),
		Region:         get("AWS_REGION", "us-east-1"),
		SuperUserEmail: strings.ToLower(strings.TrimSpace(require("SUPER_USER_EMAIL"))),
		DemosRepo:      get("DEMOS_REPO", "buddhike/bds-cflt-assets"),
		DemosPath:      strings.Trim(get("DEMOS_PATH", "demos"), "/"),
		DemosRef:       get("DEMOS_REF", "main"),
		GitHubToken:    getenv("GITHUB_TOKEN"),
		RunnerFunction: getenv("RUNNER_FUNCTION"),
		SignInSecret:   getenv("SIGN_IN_SECRET"),
		SessionHours:   12,

		SMTPSecret:         getenv("SMTP_SECRET"),
		SMTPHost:           get("SMTP_HOST", DefaultSMTPHost),
		SMTPPort:           DefaultSMTPPort,
		AccessSigningKeyID: getenv("ACCESS_SIGNING_KEY_ID"),
	}
	if len(missing) > 0 {
		return Settings{}, fmt.Errorf("missing environment variables: %s", strings.Join(missing, ", "))
	}
	if v := getenv("SESSION_HOURS"); v != "" {
		hours, err := strconv.Atoi(v)
		if err != nil || hours <= 0 {
			return Settings{}, fmt.Errorf("SESSION_HOURS must be a positive whole number, got %q", v)
		}
		s.SessionHours = hours
	}
	if v := getenv("SMTP_PORT"); v != "" {
		port, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || port < 1 || port > 65535 {
			return Settings{}, fmt.Errorf("SMTP_PORT must be a port number from 1 to 65535, got %q", v)
		}
		s.SMTPPort = port
	}
	domains, err := parseDomains(getenv("ALLOWED_EMAIL_DOMAINS"))
	if err != nil {
		return Settings{}, err
	}
	s.AllowedEmailDomains = domains
	return s, nil
}

// parseDomains reads a comma separated list of domains. An empty list, or one of only white space, is no
// domain at all, which closes email sign-in. An entry that is not a domain is an error: guessing what it
// meant could let in people the operator did not name.
func parseDomains(list string) ([]string, error) {
	if strings.TrimSpace(list) == "" {
		return nil, nil
	}
	var out []string
	seen := map[string]bool{}
	for _, entry := range strings.Split(list, ",") {
		domain := strings.ToLower(strings.TrimSpace(entry))
		// There is no limit on the whole length: an address is at most 254 bytes, so a longer domain matches no address.
		if !domainPattern.MatchString(domain) {
			return nil, fmt.Errorf("ALLOWED_EMAIL_DOMAINS must be a comma separated list of domains such as example.test, and %q is not one", entry)
		}
		if !seen[domain] {
			seen[domain] = true
			out = append(out, domain)
		}
	}
	return out, nil
}
