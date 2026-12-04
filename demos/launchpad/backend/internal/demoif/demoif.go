// Package demoif checks the interface a demo's Terraform must implement. See docs/specs/001_design.md.
package demoif

import (
	"regexp"
	"sort"
	"strings"
)

const (
	requiredOutput = "launchpad_url"

	// controlOutput and accessKeyVariable are optional. A demo opts in by declaring them.
	controlOutput     = "launchpad_control"
	accessKeyVariable = "launchpad_access_public_key"
	instanceVariable  = "launchpad_instance_id"
)

var (
	requiredVariables  = []string{"aws_region", "launchpad_tags"}
	confluentVariables = []string{"confluent_cloud_api_key", "confluent_cloud_api_secret"}

	variablePattern = regexp.MustCompile(`(?m)^\s*variable\s+"([^"]+)"`)
	outputPattern   = regexp.MustCompile(`(?m)^\s*output\s+"([^"]+)"`)
	backendPattern  = regexp.MustCompile(`\bbackend\s+"[^"]+"\s*\{`)
	blockComment    = regexp.MustCompile(`(?s)/\*.*?\*/`)
	lineComment     = regexp.MustCompile(`(?m)(#|//).*$`)

	sensitiveTrue = regexp.MustCompile(`(?m)^\s*sensitive\s*=\s*true\s*$`)
	hasDefault    = regexp.MustCompile(`(?m)^\s*default\s*=`)
)

// Result is what Check found.
type Result struct {
	// Problems make the demo invalid. The runner checks before a destroy as well as before an
	// apply, so a new problem could make a running demo impossible to tear down. A new rule is
	// a warning first, and a problem only for launch and update, after every demo passes it.
	Problems []string
	// Warnings never fail a demo. The design has the runner write them to the run's log tail.
	Warnings       []string
	NeedsConfluent bool
	// SignedLinks is whether the demo declares the optional variable launchpad_access_public_key.
	SignedLinks bool
	// Control is whether the demo declares the optional output launchpad_control.
	Control bool
}

// Valid reports whether the demo follows the interface.
func (r Result) Valid() bool { return len(r.Problems) == 0 }

// ownText is the text of the block `kind "name" {` that is not inside a nested block or a string,
// so an attribute of the block itself can be found without matching one in a value. ok is false if
// the block is missing or its braces do not close.
//
// A string ends at the end of its line. code() cuts a line at "//", so the "https://" in a URL
// leaves a string with no closing quote, and that must not swallow the rest of the file.
func ownText(text, kind, name string) (own string, ok bool) {
	start := regexp.MustCompile(`(?m)^\s*` + kind + `\s+"` + regexp.QuoteMeta(name) + `"\s*\{`).FindStringIndex(text)
	if start == nil {
		return "", false
	}
	var b strings.Builder
	depth, inString := 1, false
	for i := start[1]; i < len(text) && depth > 0; i++ {
		c := text[i]
		switch {
		case inString:
			switch c {
			case '\\':
				i++
			case '"', '\n':
				inString = false
				if c == '\n' && depth == 1 {
					b.WriteByte(c)
				}
			}
		case c == '"':
			inString = true
			if depth == 1 {
				b.WriteByte(c)
			}
		case c == '{':
			depth++
		case c == '}':
			depth--
		default:
			if depth == 1 {
				b.WriteByte(c)
			}
		}
	}
	return b.String(), depth == 0
}

func code(text string) string {
	return lineComment.ReplaceAllString(blockComment.ReplaceAllString(text, ""), "")
}

func names(pattern *regexp.Regexp, text string) map[string]bool {
	found := map[string]bool{}
	for _, m := range pattern.FindAllStringSubmatch(text, -1) {
		found[m[1]] = true
	}
	return found
}

// Check checks the top-level .tf files of a demo's tf directory, by file name.
func Check(tfFiles map[string]string) Result {
	// Problems and Warnings are never nil, so they are a JSON array and a DynamoDB list.
	result := Result{Problems: []string{}, Warnings: []string{}}
	if len(tfFiles) == 0 {
		result.Problems = append(result.Problems, "tf has no .tf files")
		return result
	}
	files := make([]string, 0, len(tfFiles))
	for name := range tfFiles {
		files = append(files, name)
	}
	sort.Strings(files)
	parts := make([]string, len(files))
	for i, name := range files {
		parts[i] = code(tfFiles[name])
	}
	text := strings.Join(parts, "\n")

	variables := names(variablePattern, text)
	outputs := names(outputPattern, text)
	for _, name := range requiredVariables {
		if !variables[name] {
			result.Problems = append(result.Problems, `missing variable "`+name+`"`)
		}
	}
	if !outputs[requiredOutput] {
		result.Problems = append(result.Problems, `missing output "`+requiredOutput+`"`)
	}
	if backendPattern.MatchString(text) {
		result.Problems = append(result.Problems, "declares a backend, but Launchpad supplies the S3 backend")
	}
	declared := 0
	for _, name := range confluentVariables {
		if variables[name] {
			declared++
		}
	}
	if declared > 0 && declared < len(confluentVariables) {
		result.Problems = append(result.Problems, "declare both confluent_cloud_api_key and confluent_cloud_api_secret, or neither")
	}
	result.NeedsConfluent = declared == len(confluentVariables)

	result.SignedLinks = variables[accessKeyVariable]
	if result.SignedLinks {
		// A Launchpad from before expiring links passes no value, so the variable needs a default.
		if own, ok := ownText(text, "variable", accessKeyVariable); ok && !hasDefault.MatchString(own) {
			result.Warnings = append(result.Warnings, `variable "`+accessKeyVariable+`" has no default, so a Launchpad that passes no value fails the apply. Give it default = ""`)
		}
		if !variables[instanceVariable] {
			result.Warnings = append(result.Warnings, `variable "`+accessKeyVariable+`" is declared without variable "`+instanceVariable+`", so the demo cannot build its audience`)
		}
	}
	result.Control = outputs[controlOutput]
	if result.Control {
		if own, ok := ownText(text, "output", controlOutput); !ok || !sensitiveTrue.MatchString(own) {
			result.Warnings = append(result.Warnings, `output "`+controlOutput+`" is not marked sensitive = true, so its token can show in Terraform's output`)
		}
	}
	return result
}
