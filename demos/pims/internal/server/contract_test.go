package server

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"pims/internal/schema"
	"pims/internal/simstate"
)

var envName = regexp.MustCompile(`"(PIMS_[A-Z0-9_]+)"`)

func namesIn(s string) map[string]bool {
	out := map[string]bool{}
	for _, m := range envName.FindAllStringSubmatch(s, -1) {
		out[m[1]] = true
	}
	return out
}

// The environment Terraform gives the app (tf/ecs.tf) and the one LoadConfig reads
// are two lists in two languages. A name that drifts apart fails a task at start
// up, in the cloud, minutes into a launch, so check it here.
func TestTerraformSetsExactlyWhatTheServerReads(t *testing.T) {
	tf, err := os.ReadFile("../../tf/ecs.tf")
	if err != nil {
		t.Fatal(err)
	}
	src := string(tf)
	start := strings.Index(src, "app_env = [")
	end := strings.Index(src, "\n  ]\n}")
	if start < 0 || end < start {
		t.Fatal("could not find app_env and app_secrets in tf/ecs.tf")
	}
	given := namesIn(src[start:end])

	code, err := os.ReadFile("config.go")
	if err != nil {
		t.Fatal(err)
	}
	read := namesIn(string(code))

	// Everything required must be given.
	_, loadErr := LoadConfig(func(string) string { return "" })
	if loadErr == nil {
		t.Fatal("LoadConfig accepted an empty environment")
	}
	var required []string
	for _, m := range regexp.MustCompile(`(PIMS_[A-Z0-9_]+) is not set`).FindAllStringSubmatch(loadErr.Error(), -1) {
		required = append(required, m[1])
	}
	for _, name := range required {
		if !given[name] {
			t.Errorf("tf/ecs.tf does not set %s, which the server requires", name)
		}
	}
	// The signed-link switch is optional for the server, so the check above would not see it
	// missing: Terraform must always pass both, an empty key meaning the legacy mode.
	for _, name := range []string{"PIMS_ACCESS_PUBLIC_KEY", "PIMS_LAUNCHPAD_AUD"} {
		if !given[name] {
			t.Errorf("tf/ecs.tf does not set %s, which the server reads to choose between signed links and the token", name)
		}
	}
	// And nothing is given that the server ignores, which would be a typo.
	for name := range given {
		if !read[name] {
			t.Errorf("tf/ecs.tf sets %s, which the server does not read", name)
		}
	}
	if len(required) < 19 {
		t.Errorf("found only %d required names (%v): the parse is wrong", len(required), required)
	}
}

// Tableflow is the app's to switch on and off. A confluent_tableflow_topic in Terraform
// would fight it: the app's POST would find the topic enabled and Terraform would lose track
// of what the app disabled at shutdown.
func TestTerraformDoesNotManageTableflowTopics(t *testing.T) {
	files, err := filepath.Glob("../../tf/*.tf")
	if err != nil || len(files) == 0 {
		t.Fatalf("no Terraform files found: %v", err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), `resource "confluent_tableflow_topic"`) {
			t.Errorf("%s manages Tableflow topics, which the app enables itself", f)
		}
	}
}

// Each of the three tokens has its own key in the secret and its own container secret. A token
// that fell back to another's key would open two doors with one secret.
func TestEveryTokenHasItsOwnKeyInTheSecret(t *testing.T) {
	ecs, err := os.ReadFile("../../tf/ecs.tf")
	if err != nil {
		t.Fatal(err)
	}
	for env, key := range map[string]string{
		"PIMS_ACCESS_TOKEN":   "ACCESS_TOKEN",
		"PIMS_SHUTDOWN_TOKEN": "SHUTDOWN_TOKEN",
		"PIMS_CONTROL_TOKEN":  "CONTROL_TOKEN",
	} {
		want := `{ name = "` + env + `", valueFrom = local.from_secret["` + key + `"] }`
		if !strings.Contains(string(ecs), want) {
			t.Errorf("tf/ecs.tf does not give %s from the secret's %s", env, key)
		}
	}
	outputs, err := os.ReadFile("../../tf/outputs.tf")
	if err != nil {
		t.Fatal(err)
	}
	out := string(outputs)
	for output, token := range map[string]string{"launchpad_shutdown": "shutdown_token", "launchpad_control": "control_token"} {
		i := strings.Index(out, `output "`+output+`"`)
		if i < 0 {
			t.Fatalf("tf/outputs.tf has no %s", output)
		}
		block := out[i:]
		if j := strings.Index(block, "\n}\n"); j > 0 {
			block = block[:j]
		}
		if !strings.Contains(block, "random_password."+token+".result") || strings.Contains(block, "random_password.access_token") {
			t.Errorf("%s must carry the %s and never the access token", output, token)
		}
		if !strings.Contains(block, "sensitive") {
			t.Errorf("%s must be sensitive: it holds a token", output)
		}
	}
}

// The task role is the app's only AWS permission. What it allows, the one item it may touch and
// what the code calls are three lists in two languages: if they drift, either every start fails
// closed in the cloud (the key), or the role is wider than the code needs (the actions).
func TestTheTaskRoleAllowsExactlyWhatTheStateStoreCallsOnItsOneItem(t *testing.T) {
	read := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	ecs, state, store := read("../../tf/ecs.tf"), read("../../tf/state.tf"), read("../simstate/simstate.go")

	// The calls the store can make are the methods of its API interface.
	iface := regexp.MustCompile(`(?s)type API interface \{(.*?)\n\}`).FindStringSubmatch(store)
	if iface == nil {
		t.Fatal("could not find the API interface in internal/simstate")
	}
	var calls []string
	for _, m := range regexp.MustCompile(`(?m)^\s+(\w+)\(ctx`).FindAllStringSubmatch(iface[1], -1) {
		calls = append(calls, "dynamodb:"+m[1])
	}
	if len(calls) == 0 {
		t.Fatal("found no calls in the API interface: the parse is wrong")
	}

	// The role's actions.
	policy := regexp.MustCompile(`(?s)resource "aws_iam_role_policy" "task_state" \{(.*?)\n\}`).FindStringSubmatch(ecs)
	if policy == nil {
		t.Fatal("could not find aws_iam_role_policy.task_state in tf/ecs.tf")
	}
	var granted []string
	for _, m := range regexp.MustCompile(`"(dynamodb:\w+)"`).FindAllStringSubmatch(regexp.MustCompile(`Action\s*=\s*\[(.*?)\]`).FindString(policy[1]), -1) {
		granted = append(granted, m[1])
	}
	slices.Sort(calls)
	slices.Sort(granted)
	if !slices.Equal(calls, granted) {
		t.Errorf("the task role allows %v and the store calls %v: they must be the same", granted, calls)
	}
	if !strings.Contains(policy[1], `"dynamodb:LeadingKeys" = [local.state_item_key]`) || !strings.Contains(policy[1], "ForAllValues:StringEquals") {
		t.Error("the task role's policy is not limited to one item by dynamodb:LeadingKeys")
	}

	// The key the policy is limited to is the key the code uses.
	m := regexp.MustCompile(`state_item_key\s*=\s*"([^"]+)"`).FindStringSubmatch(state)
	if m == nil || m[1] != simstate.ItemID {
		t.Errorf("tf/state.tf's state_item_key is %v, the code's simstate.ItemID is %q: the role would not reach the item", m, simstate.ItemID)
	}
}

// Terraform creates one compacted topic per table, and the task is told their names. A table
// in schema.sql that Terraform does not know has no topic for Debezium to write to, and
// Tableflow is never enabled on it.
func TestTerraformHasATopicForEveryTable(t *testing.T) {
	b, err := os.ReadFile("../../tf/confluent.tf")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`tables\s*=\s*toset\(\[([^\]]*)\]\)`).FindSubmatch(b)
	if m == nil {
		t.Fatal("tf/confluent.tf has no tables set")
	}
	var got []string
	for _, q := range regexp.MustCompile(`"([a-z_]+)"`).FindAllSubmatch(m[1], -1) {
		got = append(got, string(q[1]))
	}
	want := slices.Clone(schema.Tables)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("tf tables = %v, schema.Tables = %v", got, want)
	}
}
