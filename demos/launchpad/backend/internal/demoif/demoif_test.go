package demoif

import (
	"slices"
	"strings"
	"testing"

	"launchpad/internal/testenv"
)

func TestGoodDemo(t *testing.T) {
	r := Check(map[string]string{"main.tf": testenv.GoodTF})
	if !r.Valid() || r.NeedsConfluent {
		t.Fatalf("%+v", r)
	}
}

func TestConfluentDemoDeclaresBothVariables(t *testing.T) {
	r := Check(map[string]string{"main.tf": testenv.CloudTF})
	if !r.Valid() || !r.NeedsConfluent {
		t.Fatalf("%+v", r)
	}
}

func TestAllProblemsAreReported(t *testing.T) {
	r := Check(map[string]string{"main.tf": "terraform { backend \"s3\" {} }\nvariable \"confluent_cloud_api_key\" {}"})
	if r.Valid() {
		t.Fatal("must not be valid")
	}
	for _, want := range []string{`missing variable "aws_region"`, `missing variable "launchpad_tags"`, `missing output "launchpad_url"`} {
		if !slices.Contains(r.Problems, want) {
			t.Errorf("no problem %q in %v", want, r.Problems)
		}
	}
	if len(r.Problems) != 5 {
		t.Errorf("want 5 problems, got %v", r.Problems)
	}
}

func TestCommentedOutDeclarationsDoNotCount(t *testing.T) {
	tf := "# variable \"aws_region\" {}\n// variable \"launchpad_tags\" {}\n/* output \"launchpad_url\" {} */"
	if got := len(Check(map[string]string{"main.tf": tf}).Problems); got != 3 {
		t.Fatalf("want 3 problems, got %d", got)
	}
}

func TestNoFiles(t *testing.T) {
	r := Check(nil)
	if len(r.Problems) != 1 || r.Problems[0] != "tf has no .tf files" {
		t.Fatalf("%+v", r)
	}
}

func TestDeclarationsMaySpreadOverFiles(t *testing.T) {
	r := Check(map[string]string{
		"variables.tf": "variable \"aws_region\" {}\nvariable \"launchpad_tags\" {}",
		"outputs.tf":   "output \"launchpad_url\" {}",
	})
	if !r.Valid() {
		t.Fatalf("%+v", r)
	}
}

func TestProblemsIsAnEmptyListWhenValid(t *testing.T) {
	if r := Check(map[string]string{"main.tf": testenv.GoodTF}); r.Problems == nil {
		t.Fatal("Problems must be an empty list, not nil, so it stores and encodes as a list")
	}
}

// signedLinksTF opts in to expiring links the way a demo should.
const signedLinksTF = `
variable "launchpad_demo_id" { default = "x" }
variable "launchpad_instance_id" { default = "default" }
variable "launchpad_access_public_key" {
  type    = string
  default = ""
}
`

// controlTF declares the control hook the way PIMS declares its shutdown hook, with a URL in the value.
const controlTF = `
output "launchpad_control" {
  description = "Where and how Launchpad sends a command."
  value = jsonencode({
    url   = "https://${aws_cloudfront_distribution.demo.domain_name}/control"
    token = random_password.control_token.result
  })
  sensitive = true
}
`

func TestADemoWithNeitherOptInIsUnchanged(t *testing.T) {
	for name, tf := range map[string]string{"good": testenv.GoodTF, "confluent": testenv.CloudTF} {
		r := Check(map[string]string{"main.tf": tf})
		if !r.Valid() || r.SignedLinks || r.Control || len(r.Warnings) != 0 {
			t.Errorf("%s: %+v", name, r)
		}
	}
}

func TestWarningsIsAnEmptyListWhenThereAreNone(t *testing.T) {
	if r := Check(map[string]string{"main.tf": testenv.GoodTF}); r.Warnings == nil {
		t.Fatal("Warnings must be an empty list, not nil, so it stores and encodes as a list")
	}
	if r := Check(nil); r.Warnings == nil {
		t.Fatal("Warnings must not be nil when there are no files either")
	}
}

func TestSignedLinksAreDetected(t *testing.T) {
	r := Check(map[string]string{"main.tf": testenv.GoodTF + signedLinksTF})
	if !r.Valid() || !r.SignedLinks || r.Control || len(r.Warnings) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestSignedLinksDeclaredInAnotherFile(t *testing.T) {
	r := Check(map[string]string{"main.tf": testenv.GoodTF, "links.tf": signedLinksTF})
	if !r.SignedLinks || len(r.Warnings) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestACommentedOutSignedLinksVariableDoesNotCount(t *testing.T) {
	tf := testenv.GoodTF + "# variable \"launchpad_access_public_key\" { default = \"\" }\n/* output \"launchpad_control\" {} */"
	if r := Check(map[string]string{"main.tf": tf}); r.SignedLinks || r.Control || len(r.Warnings) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestSignedLinksWarningsNameTheMissingPiece(t *testing.T) {
	tests := []struct {
		name string
		tf   string
		want string
	}{
		{"no default", `
variable "launchpad_instance_id" { default = "default" }
variable "launchpad_access_public_key" {
  type = string
}`, "has no default"},
		{"no default on one line", `
variable "launchpad_instance_id" { default = "default" }
variable "launchpad_access_public_key" { type = string }`, "has no default"},
		{"no instance id", `
variable "launchpad_access_public_key" {
  type    = string
  default = ""
}`, `without variable "launchpad_instance_id"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := Check(map[string]string{"main.tf": testenv.GoodTF + tt.tf})
			if !r.Valid() || !r.SignedLinks {
				t.Fatalf("a warning must not fail the demo: %+v", r)
			}
			if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], tt.want) {
				t.Fatalf("want one warning with %q, got %v", tt.want, r.Warnings)
			}
		})
	}
}

func TestADefaultInsideAValidationBlockDoesNotCount(t *testing.T) {
	tf := testenv.GoodTF + `
variable "launchpad_instance_id" { default = "default" }
variable "launchpad_access_public_key" {
  type = string
  validation {
    condition     = true
    error_message = "default = x"
  }
}`
	r := Check(map[string]string{"main.tf": tf})
	if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "has no default") {
		t.Fatalf("%v", r.Warnings)
	}
}

func TestControlIsDetected(t *testing.T) {
	r := Check(map[string]string{"main.tf": testenv.GoodTF + controlTF})
	if !r.Valid() || !r.Control || r.SignedLinks || len(r.Warnings) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestControlThatIsNotSensitiveWarns(t *testing.T) {
	tests := []struct{ name, tf string }{
		{"no sensitive", `
output "launchpad_control" {
  value = jsonencode({ url = "https://example/control", token = "x" })
}`},
		{"sensitive false", `
output "launchpad_control" {
  value     = "{}"
  sensitive = false
}`},
		{"sensitive set from a variable", `
output "launchpad_control" {
  value     = "{}"
  sensitive = var.hide
}`},
		{"sensitive only inside the value", `
output "launchpad_control" {
  value = {
    sensitive = true
  }
}`},
		{"sensitive only in a comment", `
output "launchpad_control" {
  value = "{}"
  # sensitive = true
}`},
		{"sensitive only in a string", `
output "launchpad_control" {
  description = "sensitive = true"
  value       = "{}"
}`},
		{"braces that do not close", `
output "launchpad_control" {
  value = jsonencode({
    url = "x"
`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := Check(map[string]string{"main.tf": testenv.GoodTF + tt.tf})
			if !r.Valid() || !r.Control {
				t.Fatalf("a warning must not fail the demo: %+v", r)
			}
			if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "not marked sensitive") {
				t.Fatalf("want the sensitive warning, got %v", r.Warnings)
			}
		})
	}
}

func TestSensitiveIsFoundAfterAValueWithAURL(t *testing.T) {
	// code() cuts a line at "//", which leaves the strings of these URLs unclosed.
	tf := testenv.GoodTF + `
output "launchpad_control" {
  description = "See https://example.test/docs"
  value       = "https://${aws_cloudfront_distribution.demo.domain_name}/control"
  sensitive   = true
}
output "other" {
  value = "x"
}`
	if r := Check(map[string]string{"main.tf": tf}); len(r.Warnings) != 0 {
		t.Fatalf("%v", r.Warnings)
	}
}

func TestSensitiveOnAOneLineBlock(t *testing.T) {
	tf := testenv.GoodTF + "output \"launchpad_control\" { sensitive = true }"
	if r := Check(map[string]string{"main.tf": tf}); !r.Control || len(r.Warnings) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestSensitiveOfAnotherOutputDoesNotCount(t *testing.T) {
	tf := testenv.GoodTF + `
output "launchpad_control" {
  value = "{}"
}
output "launchpad_shutdown" {
  value     = "{}"
  sensitive = true
}`
	if r := Check(map[string]string{"main.tf": tf}); len(r.Warnings) != 1 {
		t.Fatalf("%v", r.Warnings)
	}
}

// The runner checks before a destroy too, so the new declarations must never add a problem to a
// demo, and must never take one away.
func TestTheNewDeclarationsNeverChangeTheProblems(t *testing.T) {
	bases := map[string]string{
		"valid":      testenv.GoodTF,
		"confluent":  testenv.CloudTF,
		"backend":    testenv.GoodTF + "terraform { backend \"s3\" {} }",
		"half a key": testenv.GoodTF + "variable \"confluent_cloud_api_key\" {}",
		"empty":      "# nothing",
	}
	additions := map[string]string{
		"signed links, complete":    signedLinksTF,
		"signed links, no default":  "variable \"launchpad_access_public_key\" {}",
		"control, sensitive":        controlTF,
		"control, not sensitive":    "output \"launchpad_control\" { value = \"{}\" }",
		"everything, not sensitive": "variable \"launchpad_access_public_key\" {}\noutput \"launchpad_control\" {}",
	}
	for baseName, base := range bases {
		want := Check(map[string]string{"main.tf": base}).Problems
		for addName, add := range additions {
			got := Check(map[string]string{"main.tf": base + "\n" + add}).Problems
			if !slices.Equal(got, want) {
				t.Errorf("%s + %s: problems %v, want %v", baseName, addName, got, want)
			}
		}
	}
}
