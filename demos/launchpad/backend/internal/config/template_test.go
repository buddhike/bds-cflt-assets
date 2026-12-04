package config

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// templatePattern is the AllowedPattern of the AllowedEmailDomains parameter in template.yaml.
func templatePattern(t *testing.T) *regexp.Regexp {
	t.Helper()
	raw, err := os.ReadFile("../../../template.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	start := strings.Index(text, "\n  AllowedEmailDomains:")
	if start < 0 {
		t.Fatal("the template has no AllowedEmailDomains parameter")
	}
	block := text[start+1:]
	// The parameter ends at the next one, which is indented as it is.
	if end := strings.Index(block[len("  AllowedEmailDomains:"):], "\n  "); end >= 0 {
		_ = end
	}
	const key = "    AllowedPattern: '"
	i := strings.Index(block, key)
	if i < 0 {
		t.Fatal("AllowedEmailDomains has no single-quoted AllowedPattern")
	}
	line := block[i+len(key):]
	line = line[:strings.Index(line, "\n")]
	if !strings.HasSuffix(line, "'") {
		t.Fatalf("the pattern line does not end in a quote: %q", line)
	}
	pattern := strings.ReplaceAll(strings.TrimSuffix(line, "'"), "''", "'") // a single-quoted YAML string
	re, err := regexp.Compile(pattern)
	if err != nil {
		t.Fatalf("the pattern does not compile: %v", err)
	}
	return re
}

func TestTheTemplatesPatternAcceptsNothingTheFunctionWouldRefuse(t *testing.T) {
	re := templatePattern(t)
	// Every list the function refuses, the template refuses, so a deploy cannot give the function a value it will not start with.
	for _, value := range malformedDomains {
		if re.MatchString(value) {
			t.Errorf("the template accepts %q, which the function refuses", value)
		}
	}
	// And what the function accepts the template accepts, bar the white space that the function trims for itself.
	for _, value := range goodDomains {
		if !re.MatchString(value) {
			t.Errorf("the template refuses %q, which the function accepts", value)
		}
	}
	// An empty value is allowed: it closes email sign-in.
	if !re.MatchString("") {
		t.Error("the template refuses an empty list")
	}
	// Whatever the template accepts, the function accepts. Try lists made from pieces of both tables.
	pieces := append(append([]string{}, malformedDomains...), goodDomains...)
	for _, a := range pieces {
		for _, b := range pieces {
			for _, joined := range []string{a + "," + b, a + ", " + b, a + b} {
				if re.MatchString(joined) {
					if _, err := parseDomains(joined); err != nil {
						t.Errorf("the template accepts %q, which the function refuses: %v", joined, err)
					}
				}
			}
		}
	}
}
