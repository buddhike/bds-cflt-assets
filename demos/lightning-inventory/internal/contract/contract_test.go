// Package contract holds the tests that keep Terraform, the Go code, the schema and the
// design doc saying the same thing. Each is a check across two languages: a name that drifts
// fails a task at start up in the cloud, minutes into a launch, so it is checked here.
package contract

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"lightninginv/internal/config"
	"lightninginv/internal/worker"
)

var envName = regexp.MustCompile(`"(LIGHTNING_[A-Z0-9_]+)"`)

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Windows line endings must not hide a block from the parses below.
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

func namesIn(s string) map[string]bool {
	out := map[string]bool{}
	for _, m := range envName.FindAllStringSubmatch(s, -1) {
		out[m[1]] = true
	}
	return out
}

// block returns the text of `name = [ ... ]` in ecs.tf.
func block(t *testing.T, src, name string) string {
	t.Helper()
	start := strings.Index(src, "  "+name+" = [")
	if start < 0 {
		t.Fatalf("tf/ecs.tf has no %s", name)
	}
	end := strings.Index(src[start:], "\n  ]\n")
	if end < 0 {
		t.Fatalf("tf/ecs.tf: %s is not closed", name)
	}
	return src[start : start+end]
}

// What a role reads is what Load asks the environment for when the role is set; what it
// requires is what Load complains is missing from an empty environment.
func readAndRequired(t *testing.T, role string) (read, required map[string]bool) {
	t.Helper()
	read, required = map[string]bool{}, map[string]bool{}
	_, err := config.Load(func(n string) string {
		read[n] = true
		if n == "LIGHTNING_ROLE" {
			return role
		}
		return ""
	})
	if err == nil {
		t.Fatalf("%s: Load accepted an empty environment", role)
	}
	for _, m := range regexp.MustCompile(`(LIGHTNING_[A-Z0-9_]+) is not set`).FindAllStringSubmatch(err.Error(), -1) {
		required[m[1]] = true
	}
	return read, required
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Terraform gives each role exactly what that role needs: every variable it requires, and
// none it does not read (a producer must not be handed the Global key).
func TestTerraformSetsExactlyWhatEachRoleReads(t *testing.T) {
	src := readFile(t, "../../tf/ecs.tf")
	for _, role := range []string{config.RoleControl, config.RoleProducer, config.RoleQuery} {
		given := namesIn(block(t, src, role+"_env") + block(t, src, role+"_secrets"))
		read, required := readAndRequired(t, role)
		if len(required) < 5 {
			t.Fatalf("%s: found only %v required names: the parse is wrong", role, keys(required))
		}
		for name := range required {
			if !given[name] {
				t.Errorf("%s: tf/ecs.tf does not set %s, which the role requires", role, name)
			}
		}
		for name := range given {
			if !read[name] {
				t.Errorf("%s: tf/ecs.tf sets %s, which the role does not read: a credential a role does not use must not be given to it", role, name)
			}
		}
	}
	// Every name in config.go is one of the three roles'.
	for name := range namesIn(readFile(t, "../config/config.go")) {
		found := false
		for _, role := range []string{config.RoleControl, config.RoleProducer, config.RoleQuery} {
			if read, _ := readAndRequired(t, role); read[name] {
				found = true
			}
		}
		if !found && name != "LIGHTNING_ROLE" {
			t.Errorf("%s is named in config.go but no role reads it", name)
		}
	}
}

// The design doc's environment table names every variable.
func TestDesignDocListsEveryVariable(t *testing.T) {
	doc := readFile(t, "../../docs/specs/launchpad.md")
	for name := range namesIn(readFile(t, "../config/config.go")) {
		if !strings.Contains(doc, name) {
			t.Errorf("docs/specs/launchpad.md does not mention %s", name)
		}
	}
}

// Terraform registers the schema the producer encodes with. If they differ, consumers (the
// Lightning Table) read columns the producer does not write.
func TestRegisteredSchemaIsTheProducersSchema(t *testing.T) {
	var a, b any
	if err := json.Unmarshal([]byte(readFile(t, "../../tf/inventory-value.avsc")), &a); err != nil {
		t.Fatalf("tf/inventory-value.avsc is not JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(worker.SchemaJSON), &b); err != nil {
		t.Fatal(err)
	}
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if string(ja) != string(jb) {
		t.Errorf("tf/inventory-value.avsc differs from worker.SchemaJSON.\ngo: %s\ntf: %s", jb, ja)
	}
	if _, err := worker.NewCodec(1); err != nil {
		t.Fatal(err)
	}
}

// The query text names columns the schema has, and the record schema has exactly the three
// the brief names.
func TestSchemaColumns(t *testing.T) {
	var s struct {
		Fields []struct {
			Name string
			Type any
		}
	}
	if err := json.Unmarshal([]byte(worker.SchemaJSON), &s); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range s.Fields {
		got = append(got, f.Name)
		if _, isUnion := f.Type.([]any); isUnion {
			t.Errorf("field %s is nullable: the table's columns are meant to be NOT NULL", f.Name)
		}
	}
	if strings.Join(got, ",") != "sku,location_id,quantity" {
		t.Errorf("the record is %v, want sku, location_id, quantity", got)
	}
	q := readFile(t, "../lightning/queries.go")
	for _, col := range got {
		if !strings.Contains(q, col) {
			t.Errorf("queries.go never names the column %s", col)
		}
	}
}

// Terraform and the app name the topic once each, and the same.
func TestTopicNamesAgree(t *testing.T) {
	m := regexp.MustCompile(`topic\s*=\s*"([^"]+)"`).FindStringSubmatch(readFile(t, "../../tf/confluent.tf"))
	if m == nil || m[1] != config.DefaultTopic {
		t.Fatalf("tf/confluent.tf names the topic %v, the app defaults to %q", m, config.DefaultTopic)
	}
	if !regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*$`).MatchString(m[1]) {
		t.Errorf("topic %q is not a valid Lightning Table topic name", m[1])
	}
	ecs := readFile(t, "../../tf/ecs.tf")
	if strings.Count(ecs, `name = "LIGHTNING_TOPIC", value = local.topic`) != 3 {
		t.Error("every role must take the topic from local.topic")
	}
	if !strings.Contains(readFile(t, "../../tf/confluent.tf"), `subject_name  = "${local.topic}-value"`) {
		t.Error("the value schema must be registered as <topic>-value")
	}
}

// The browser-facing bounds are the brief's, and Terraform's partition count too.
func TestBounds(t *testing.T) {
	if worker.MaxEventsPerSec != 200 || worker.DefaultEventsPerSec != 10 || worker.MaxQueriesPerSec != 1000 || worker.DefaultQueriesPerSec != 1 {
		t.Error("rate bounds changed: update the design doc, CLAUDE.md and the brief's numbers together")
	}
	if worker.MaxLocationsPerQuery != 50 {
		t.Error("a by_locations query takes up to 50 locations")
	}
	if !regexp.MustCompile(`variable "partitions"[^}]*default\s*=\s*6`).MatchString(readFile(t, "../../tf/variables.tf")) {
		t.Error("the topic has 6 partitions")
	}
}

// Terraform must not declare a backend: Launchpad supplies it.
func TestNoBackend(t *testing.T) {
	files, _ := filepath.Glob("../../tf/*.tf")
	if len(files) == 0 {
		t.Fatal("no tf files")
	}
	for _, f := range files {
		if regexp.MustCompile(`backend\s+"`).MatchString(readFile(t, f)) {
			t.Errorf("%s declares a backend, but Launchpad supplies the S3 backend", f)
		}
	}
}

// code returns src without its comment lines, so a comment may name what code may not.
func code(src string) string {
	var out []string
	for _, line := range strings.Split(src, "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "#") || strings.HasPrefix(t, "//") {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// goSources returns every non-test Go file of the app, by path.
func goSources(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == "node_modules" || n == ".terraform" || n == ".git" || n == "dist" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			out[path] = readFile(t, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) < 10 {
		t.Fatalf("found only %d Go files: the walk is wrong", len(out))
	}
	return out
}

// Terraform owns the Lightning Table (confluent_rtce_topic), so there is nothing for the app to
// undo: no shutdown hook in Terraform and no /shutdown in the app, and the app has no way to
// enable or disable a table. (The owner's decision of 2026-11-27, replacing the earlier
// "the app enables it" one.)
func TestTableIsTerraformsAndThereIsNoHook(t *testing.T) {
	files, _ := filepath.Glob("../../tf/*.tf")
	var all string
	for _, f := range files {
		all += code(readFile(t, f)) + "\n"
	}
	if !regexp.MustCompile(`(?m)^resource "confluent_rtce_topic" "\w+"`).MatchString(all) {
		t.Error("tf/ declares no confluent_rtce_topic: Terraform enables the Lightning Table")
	}
	conf := code(readFile(t, "../../tf/confluent.tf"))
	rtce := regexp.MustCompile(`(?s)resource "confluent_rtce_topic".*?\n}(?:\n|$)`).FindString(conf)
	for _, want := range []string{"confluent_kafka_topic.inventory.topic_name", "confluent_schema.inventory_value", "var.aws_region", `cloud       = "AWS"`} {
		if !strings.Contains(rtce, want) {
			t.Errorf("the confluent_rtce_topic block does not use %s", want)
		}
	}
	if strings.Contains(rtce, "credentials") {
		t.Error("the table is created with the provider's own credentials, not a key of the app")
	}
	// the workers wait for the table, so on destroy they stop before it goes
	if !strings.Contains(code(readFile(t, "../../tf/ecs.tf")), "confluent_rtce_topic.inventory") {
		t.Error("the worker services must depend on the table, so destroy stops them first")
	}
	out := code(readFile(t, "../../tf/outputs.tf"))
	if !strings.Contains(out, `output "launchpad_url"`) {
		t.Error("tf/outputs.tf lacks launchpad_url")
	}
	for _, f := range append(files, "../../demo.json") {
		if strings.Contains(code(readFile(t, f)), "launchpad_shutdown") {
			t.Errorf("%s names launchpad_shutdown: Terraform owns everything, so there is no hook", f)
		}
	}
	if strings.Contains(all, "/shutdown") {
		t.Error("a Terraform file names /shutdown")
	}
	for path, src := range goSources(t) {
		c := code(src)
		if strings.Contains(c, "/shutdown") || strings.Contains(c, "launchpad_shutdown") {
			t.Errorf("%s has a shutdown hook: there is none", path)
		}
	}
	// The Lightning client only reads the table's status.
	cl := code(readFile(t, "../lightning/client.go"))
	if strings.Contains(cl, "http.MethodDelete") || strings.Contains(cl, "func (t *Tables) Enable") || strings.Contains(cl, "func (t *Tables) Disable") {
		t.Error("internal/lightning can enable or disable the table: Terraform does, and the app only reads")
	}
	for _, line := range strings.Split(cl, "\n") {
		if strings.Contains(line, "rtce-topics") && !strings.Contains(line, "MethodGet") {
			t.Errorf("a call to rtce-topics that is not a GET: %s", strings.TrimSpace(line))
		}
	}
	if !strings.Contains(all, `variable "confluent_cloud_api_key"`) || !strings.Contains(all, `variable "confluent_cloud_api_secret"`) {
		t.Error("declare both Confluent variables")
	}
}

// No task's service account holds an administrator role, and the keys Terraform uses to create
// the topic and the schema never reach a container.
func TestNoTaskHoldsAnAdministratorKey(t *testing.T) {
	conf := code(readFile(t, "../../tf/confluent.tf"))
	if n := strings.Count(conf, `"EnvironmentAdmin"`); n != 1 {
		t.Errorf("EnvironmentAdmin is bound %d times: only the provisioner, whose keys no task holds, may have it", n)
	}
	for _, admin := range []string{"OrganizationAdmin", "ResourceOwner"} {
		if strings.Contains(conf, `"`+admin+`"`) {
			t.Errorf("tf/confluent.tf binds %s", admin)
		}
	}
	// the one other administrator role: reading a table's status needs it (see the comment on
	// the binding), and it is the status account's alone
	if n := strings.Count(conf, `"CloudClusterAdmin"`); n != 1 {
		t.Errorf("CloudClusterAdmin is bound %d times: only the status account may have it", n)
	}
	status := regexp.MustCompile(`(?s)resource "confluent_role_binding" "status_cluster_admin" \{.*?\n}(?:\n|$)`).FindString(conf)
	if !strings.Contains(status, "confluent_service_account.status.id") || !strings.Contains(status, "confluent_kafka_cluster.demo.rbac_crn") || strings.Contains(status, "/topic=") {
		t.Error("CloudClusterAdmin must be bound to the status account, on the cluster")
	}
	prov := regexp.MustCompile(`(?s)resource "confluent_role_binding" "provisioner" \{.*?\n}(?:\n|$)`).FindString(conf)
	if !strings.Contains(prov, "confluent_service_account.provisioner.id") || !strings.Contains(prov, "EnvironmentAdmin") {
		t.Error("the one EnvironmentAdmin binding must be the provisioner's")
	}
	// the provisioner's keys are used by Terraform only: not in Secrets Manager, not in a task
	// definition, not in an output (which Launchpad stores and shows)
	for _, f := range []string{"../../tf/secrets.tf", "../../tf/ecs.tf", "../../tf/outputs.tf"} {
		if strings.Contains(code(readFile(t, f)), "provisioner") {
			t.Errorf("%s uses the provisioner's keys: they are for Terraform only", f)
		}
	}
	// each key belongs to the account of its role
	for key, sa := range map[string]string{
		"producer_kafka": "producer", "query_global": "query", "status_global": "status", "control_cloud": "control",
		"console_kafka": "console", "console_global": "console",
	} {
		blk := regexp.MustCompile(`(?s)resource "confluent_api_key" "` + key + `" \{.*?\n}(?:\n|$)`).FindString(conf)
		if !strings.Contains(blk, "confluent_service_account."+sa+".id") {
			t.Errorf("the %s key is not owned by the %s service account", key, sa)
		}
	}
	// what each account may do
	for binding, want := range map[string]string{
		"producer_write":       `"DeveloperWrite"`,
		"query_read":           `"DeveloperRead"`,
		"query_schema_read":    `"DeveloperRead"`,
		"status_cluster_admin": `"CloudClusterAdmin"`,
		"control_metrics":      `"MetricsViewer"`,
		"console_write":        `"DeveloperWrite"`,
		"console_read":         `"DeveloperRead"`,
		"console_schema_read":  `"DeveloperRead"`,
	} {
		blk := regexp.MustCompile(`(?s)resource "confluent_role_binding" "` + binding + `" \{.*?\n}(?:\n|$)`).FindString(conf)
		if !strings.Contains(blk, want) {
			t.Errorf("role binding %s is not %s", binding, want)
		}
	}
}

// The console's account has the roles of the producers and the query tasks, on the topic and
// Schema Registry, and nothing wider.
func TestConsoleAccountHasOnlyTheTopicRoles(t *testing.T) {
	conf := code(readFile(t, "../../tf/confluent.tf"))
	if !regexp.MustCompile(`resource "confluent_service_account" "console"`).MatchString(conf) {
		t.Fatal("tf/confluent.tf has no console service account: the control task needs its own")
	}
	roles := map[string]string{}
	for _, m := range regexp.MustCompile(`(?s)resource "confluent_role_binding" "(\w+)" \{(.*?)\n}(?:\n|$)`).FindAllStringSubmatch(conf, -1) {
		if !strings.Contains(m[2], "confluent_service_account.console.id") {
			continue
		}
		role := regexp.MustCompile(`role_name\s*=\s*"(\w+)"`).FindStringSubmatch(m[2])
		if role == nil {
			t.Errorf("binding %s has no role", m[1])
			continue
		}
		roles[m[1]] = role[1]
		switch crn := regexp.MustCompile(`crn_pattern\s*=\s*(.+)`).FindStringSubmatch(m[2]); {
		case crn == nil:
			t.Errorf("binding %s has no scope", m[1])
		case !strings.Contains(crn[1], "local.topic_crn") && !strings.Contains(crn[1], "schema_registry_cluster.demo.resource_name"):
			t.Errorf("binding %s is scoped to %s: the console's roles are on the topic and Schema Registry only", m[1], strings.TrimSpace(crn[1]))
		}
	}
	want := map[string]string{"console_write": "DeveloperWrite", "console_read": "DeveloperRead", "console_schema_read": "DeveloperRead"}
	if len(roles) != len(want) {
		t.Errorf("the console account has the bindings %v, want %v", roles, want)
	}
	for b, r := range want {
		if roles[b] != r {
			t.Errorf("console binding %s is %q, want %q", b, roles[b], r)
		}
	}
}

// chain is where a task's credential comes from: the Secrets Manager entry it is injected from,
// the API key resource (and its attribute) stored in that entry, and the service account that
// owns the key.
type chain struct{ entry, resource, attr, owner string }

// Which key reaches which task, exactly. The chain is followed end to end for every credential
// of every role: the environment variable, the Secrets Manager entry it is injected from, the
// API key and attribute stored in that entry, and the service account that owns the key. The
// whole map is compared, so a variable pointed at another account's entry (say, the console's
// Global key at the status account's CloudClusterAdmin key) fails, whichever roles hold both.
func TestEachTaskGetsExactlyItsOwnKeys(t *testing.T) {
	ecs := readFile(t, "../../tf/ecs.tf")
	secrets := code(readFile(t, "../../tf/secrets.tf"))
	conf := code(readFile(t, "../../tf/confluent.tf"))

	type stored struct{ resource, attr string }
	entry := map[string]stored{} // secret entry -> API key resource and attribute, from secrets.tf
	for _, m := range regexp.MustCompile(`(?m)^\s*([A-Z_]+)\s*=\s*confluent_api_key\.(\w+)\.(id|secret)\s*$`).FindAllStringSubmatch(secrets, -1) {
		entry[m[1]] = stored{m[2], m[3]}
	}
	owner := map[string]string{} // API key resource -> owning service account, from confluent.tf
	for _, m := range regexp.MustCompile(`(?s)resource "confluent_api_key" "(\w+)" \{(.*?)\n}(?:\n|$)`).FindAllStringSubmatch(conf, -1) {
		if o := regexp.MustCompile(`owner \{\s*id\s*=\s*confluent_service_account\.(\w+)\.id`).FindStringSubmatch(m[2]); o != nil {
			owner[m[1]] = o[1]
		}
	}
	if len(entry) != 12 {
		t.Fatalf("secrets.tf stores %d API key values (%v), want 12: the parse is wrong or a key was added without a test", len(entry), entry)
	}

	want := map[string]map[string]chain{
		config.RoleControl: {
			"LIGHTNING_CONSOLE_KAFKA_API_KEY":     {"CONSOLE_KAFKA_API_KEY", "console_kafka", "id", "console"},
			"LIGHTNING_CONSOLE_KAFKA_API_SECRET":  {"CONSOLE_KAFKA_API_SECRET", "console_kafka", "secret", "console"},
			"LIGHTNING_CONSOLE_GLOBAL_API_KEY":    {"CONSOLE_GLOBAL_API_KEY", "console_global", "id", "console"},
			"LIGHTNING_CONSOLE_GLOBAL_API_SECRET": {"CONSOLE_GLOBAL_API_SECRET", "console_global", "secret", "console"},
			"LIGHTNING_STATUS_API_KEY":            {"STATUS_API_KEY", "status_global", "id", "status"},
			"LIGHTNING_STATUS_API_SECRET":         {"STATUS_API_SECRET", "status_global", "secret", "status"},
			"LIGHTNING_CLOUD_API_KEY":             {"CLOUD_API_KEY", "control_cloud", "id", "control"},
			"LIGHTNING_CLOUD_API_SECRET":          {"CLOUD_API_SECRET", "control_cloud", "secret", "control"},
		},
		config.RoleProducer: {
			"LIGHTNING_KAFKA_API_KEY":    {"KAFKA_API_KEY", "producer_kafka", "id", "producer"},
			"LIGHTNING_KAFKA_API_SECRET": {"KAFKA_API_SECRET", "producer_kafka", "secret", "producer"},
		},
		config.RoleQuery: {
			"LIGHTNING_GLOBAL_API_KEY":    {"GLOBAL_API_KEY", "query_global", "id", "query"},
			"LIGHTNING_GLOBAL_API_SECRET": {"GLOBAL_API_SECRET", "query_global", "secret", "query"},
		},
	}
	// the tokens are not keys of any account (the control task alone holds the control hook's)
	tokens := map[string][]string{
		config.RoleControl:  {"LIGHTNING_ACCESS_TOKEN=ACCESS_TOKEN", "LIGHTNING_WORKER_TOKEN=WORKER_TOKEN", "LIGHTNING_CONTROL_TOKEN=CONTROL_TOKEN"},
		config.RoleProducer: {"LIGHTNING_WORKER_TOKEN=WORKER_TOKEN"},
		config.RoleQuery:    {"LIGHTNING_WORKER_TOKEN=WORKER_TOKEN"},
	}
	for role, wantKeys := range want {
		got := map[string]chain{}
		var gotTokens []string
		src := block(t, ecs, role+"_secrets")
		entries := regexp.MustCompile(`name\s*=\s*"(LIGHTNING_[A-Z_]+)",\s*valueFrom\s*=\s*local\.from_secret\["([A-Z_]+)"\]`).FindAllStringSubmatch(src, -1)
		// An entry written in another way (valueFrom before name, say) would not be parsed, and so
		// would not be checked: every `name =` of the block must be one of the entries parsed.
		if names := len(regexp.MustCompile(`\bname\s*=`).FindAllString(src, -1)); names != len(entries) {
			t.Errorf("%s_secrets has %d name lines and %d entries this test could read: one is written in a way it cannot", role, names, len(entries))
		}
		for _, m := range entries {
			st, isKey := entry[m[2]]
			if !isKey {
				gotTokens = append(gotTokens, m[1]+"="+m[2])
				continue
			}
			got[m[1]] = chain{m[2], st.resource, st.attr, owner[st.resource]}
		}
		if len(got) != len(wantKeys) {
			t.Errorf("%s holds the credentials %v, want exactly %v", role, got, wantKeys)
		}
		for env, w := range wantKeys {
			if g, ok := got[env]; !ok || g != w {
				t.Errorf("%s: %s comes from %+v, want %+v", role, env, g, w)
			}
		}
		slices.Sort(gotTokens)
		wantTokens := slices.Clone(tokens[role])
		slices.Sort(wantTokens)
		if !slices.Equal(gotTokens, wantTokens) {
			t.Errorf("%s holds the tokens %v, want %v", role, gotTokens, wantTokens)
		}
	}
	// the provisioner's keys are in no entry
	for name, st := range entry {
		if owner[st.resource] == "provisioner" {
			t.Errorf("secrets.tf stores %s, a key of the provisioner: Terraform only", name)
		}
	}
}

// binding is one confluent_role_binding: whose, which role, on what.
type binding struct{ account, role, scope string }

// Every role binding of the demo, in every Terraform file, is one of these and nothing else: a
// binding added anywhere (another file included), or a role or scope changed, fails here. The
// scope is the expression as written, so a topic-wide or cluster-wide scope cannot pass for the
// topic's.
func TestRoleBindingsAreExactlyTheAllowList(t *testing.T) {
	const (
		topic    = "local.topic_crn"
		cluster  = "confluent_kafka_cluster.demo.rbac_crn"
		subjects = `"${data.confluent_schema_registry_cluster.demo.resource_name}/subject=*"`
	)
	want := map[string]binding{
		"provisioner":          {"provisioner", "EnvironmentAdmin", "confluent_environment.demo.resource_name"},
		"producer_write":       {"producer", "DeveloperWrite", topic},
		"query_read":           {"query", "DeveloperRead", topic},
		"query_schema_read":    {"query", "DeveloperRead", subjects},
		"console_write":        {"console", "DeveloperWrite", topic},
		"console_read":         {"console", "DeveloperRead", topic},
		"console_schema_read":  {"console", "DeveloperRead", subjects},
		"status_cluster_admin": {"status", "CloudClusterAdmin", cluster},
		"control_metrics":      {"control", "MetricsViewer", cluster},
	}
	files, _ := filepath.Glob("../../tf/*.tf")
	if len(files) == 0 {
		t.Fatal("no tf files")
	}
	got := map[string]binding{}
	for _, f := range files {
		src := code(readFile(t, f))
		parsed := 0
		for _, m := range regexp.MustCompile(`(?s)resource "confluent_role_binding" "(\w+)" \{(.*?)\n}(?:\n|$)`).FindAllStringSubmatch(src, -1) {
			parsed++
			if _, dup := got[m[1]]; dup {
				t.Errorf("%s: role binding %s is declared twice", f, m[1])
			}
			field := func(name string) string {
				v := regexp.MustCompile(`(?m)^\s*` + name + `\s*=\s*(.+?)\s*$`).FindStringSubmatch(m[2])
				if v == nil {
					t.Errorf("%s: binding %s has no %s", f, m[1], name)
					return ""
				}
				return v[1]
			}
			acct := regexp.MustCompile(`"User:\$\{confluent_service_account\.(\w+)\.id\}"`).FindStringSubmatch(field("principal"))
			if acct == nil {
				t.Errorf("%s: binding %s is not for one of this demo's service accounts: %s", f, m[1], field("principal"))
				continue
			}
			got[m[1]] = binding{acct[1], strings.Trim(field("role_name"), `"`), field("crn_pattern")}
		}
		// A binding the parse above did not see (written with other spacing, or a block it could not
		// read) would escape the allow-list: every header must have been parsed as a block.
		if headers := len(regexp.MustCompile(`(?m)^\s*resource\s+"confluent_role_binding"`).FindAllString(src, -1)); headers != parsed {
			t.Errorf("%s has %d confluent_role_binding resources and only %d were parsed: one is written in a way this test cannot read", f, headers, parsed)
		}
		if n := strings.Count(src, `"confluent_role_binding"`); n != parsed {
			t.Errorf("%s names confluent_role_binding %d times and declares %d: one is not a plain resource block", f, n, parsed)
		}
		if strings.Contains(src, "for_each") && strings.Contains(src, "confluent_role_binding") {
			t.Errorf("%s: role bindings from for_each are not checked: declare them one by one", f)
		}
	}
	for name, w := range want {
		if g, ok := got[name]; !ok || g != w {
			t.Errorf("role binding %s is %+v, want %+v", name, g, w)
		}
	}
	for name, g := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("role binding %s (%+v) is not in the allow-list: add it here, and to the design doc, only if the demo needs it", name, g)
		}
	}
}

// The topic's CRN, which the producer, query and console roles are scoped to, ends in the
// topic's name: a pattern ending in * would give them every topic of the cluster.
func TestTopicScopeIsTheTopic(t *testing.T) {
	conf := code(readFile(t, "../../tf/confluent.tf"))
	m := regexp.MustCompile(`(?m)^\s*topic_crn\s*=\s*(".*")\s*$`).FindStringSubmatch(conf)
	if m == nil {
		t.Fatal("tf/confluent.tf has no topic_crn local")
	}
	if want := `"${confluent_kafka_cluster.demo.rbac_crn}/kafka=${confluent_kafka_cluster.demo.id}/topic=${confluent_kafka_topic.inventory.topic_name}"`; m[1] != want {
		t.Errorf("topic_crn is %s, want %s", m[1], want)
	}
	if strings.Contains(m[1], "*") {
		t.Error("topic_crn holds a wildcard")
	}
	if !regexp.MustCompile(`(?s)resource "confluent_kafka_topic" "inventory" \{.*?topic_name\s*=\s*local\.topic\n`).MatchString(conf) {
		t.Error("the topic is not named by local.topic")
	}
}

// The catalogue's density is a variable every role that reads it is given from the same place, so
// they agree on which positions exist (the console checks a position against it).
func TestCatalogueDensityReachesEveryRoleThatReadsIt(t *testing.T) {
	ecs := readFile(t, "../../tf/ecs.tf")
	n := 0
	for _, role := range []string{config.RoleControl, config.RoleProducer, config.RoleQuery} {
		if read, _ := readAndRequired(t, role); !read["LIGHTNING_LOCATIONS_PER_SKU"] {
			continue
		}
		n++
		if !strings.Contains(block(t, ecs, role+"_env"), `{ name = "LIGHTNING_LOCATIONS_PER_SKU", value = tostring(var.locations_per_sku) }`) {
			t.Errorf("%s reads the catalogue's density but tf/ecs.tf does not give it var.locations_per_sku: it would default to another catalogue", role)
		}
	}
	if n != 3 {
		t.Errorf("%d roles read the density, want 3 (control checks positions against the catalogue)", n)
	}
}

// The app's only AWS permissions are the CloudWatch ones and the control task's two DynamoDB
// ones, each as narrow as AWS allows.
func TestOnlyTheDocumentedAWSPermissions(t *testing.T) {
	ecs := readFile(t, "../../tf/ecs.tf")
	var actions []string
	for _, m := range regexp.MustCompile(`"([a-z0-9]+:[A-Za-z*]+)"`).FindAllStringSubmatch(ecs, -1) {
		actions = append(actions, m[1])
	}
	allowed := map[string]bool{
		"cloudwatch:PutMetricData": true, "cloudwatch:GetMetricData": true, "secretsmanager:GetSecretValue": true, "sts:AssumeRole": true, "cloudwatch:namespace": true,
		"dynamodb:GetItem": true, "dynamodb:PutItem": true,
	}
	for _, a := range actions {
		if !allowed[a] {
			t.Errorf("tf/ecs.tf grants or names %s: the app's AWS permissions are PutMetricData (query), GetMetricData (control) and GetItem and PutItem on the catalogue's table (control)", a)
		}
	}
	// The DynamoDB actions are in one policy, of the control role, on the catalogue's table and
	// nothing else: not "*", not an index, not another table.
	ddb := regexp.MustCompile(`(?s)resource "aws_iam_role_policy" "control_catalogue" \{(.*?)\n\}\n`).FindStringSubmatch(ecs)
	if ddb == nil {
		t.Fatal("tf/ecs.tf has no aws_iam_role_policy.control_catalogue")
	}
	// Spaces are matched loosely: terraform fmt aligns the equals signs, and that is not the rule.
	if !regexp.MustCompile(`\brole\s*=\s*aws_iam_role\.control\.id\n`).MatchString(ddb[1]) {
		t.Error("the catalogue's permission is not the control role's")
	}
	if !regexp.MustCompile(`\bAction\s*=\s*\["dynamodb:GetItem", "dynamodb:PutItem"\]\n`).MatchString(ddb[1]) {
		t.Error("the catalogue's policy is not exactly GetItem and PutItem")
	}
	if !regexp.MustCompile(`\bResource\s*=\s*aws_dynamodb_table\.catalogue\.arn\n`).MatchString(ddb[1]) || strings.Contains(ddb[1], `"*"`) {
		t.Error("the catalogue's policy is not on the catalogue's table alone")
	}
	if n := strings.Count(strings.ReplaceAll(ecs, ddb[1], ""), `"dynamodb:`); n != 0 {
		t.Errorf("%d DynamoDB actions are named outside the catalogue's policy", n)
	}
	if !strings.Contains(ecs, `Condition = { StringEquals = { "cloudwatch:namespace" = local.metrics_namespace } }`) {
		t.Error("PutMetricData must be restricted to the demo's namespace")
	}
	if strings.Contains(ecs, `"*:*"`) || strings.Contains(ecs, "AdministratorAccess") {
		t.Error("wildcard permissions")
	}
}

// Nothing in the tree may hold a credential.
func TestNoCredentialInTheTree(t *testing.T) {
	key := regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b|(?i)aws_secret_access_key\s*[=:]\s*\S{30,}`)
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == "node_modules" || n == ".terraform" || n == "dist" || n == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if b, err := os.ReadFile(path); err == nil && key.Match(b) {
			t.Errorf("%s contains what looks like an AWS access key id", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The demo's tags name the products it shows, and the image is built where Terraform looks.
func TestDemoJSONAndImage(t *testing.T) {
	var d struct {
		Name, Description string
		Tags              []string
	}
	if err := json.Unmarshal([]byte(readFile(t, "../../demo.json")), &d); err != nil {
		t.Fatal(err)
	}
	if len(d.Name) == 0 || len(d.Name) > 80 || len(d.Description) > 500 {
		t.Error("demo.json name or description is out of bounds")
	}
	if strings.Join(d.Tags, ",") != "Apache Kafka,Lightning Tables" {
		t.Errorf("tags %v", d.Tags)
	}
	wf := readFile(t, "../../../../.github/workflows/lightning-inventory-image.yml")
	for _, want := range []string{"context: demos/lightning-inventory", "file: demos/lightning-inventory/docker/Dockerfile", "linux/amd64"} {
		if !strings.Contains(wf, want) {
			t.Errorf("the image workflow lacks %q", want)
		}
	}
	if !strings.Contains(readFile(t, "../../tf/ecs.tf"), "/lightning-inventory:") {
		t.Error("tf/ecs.tf must run the lightning-inventory image")
	}
	// No path filter: Launchpad deploys the image tagged with the commit it downloaded.
	if strings.Contains(wf, "paths:") {
		t.Error("the image workflow must not have a path filter")
	}
}

// The console's endpoints are the ones the docs describe: a route that is added, renamed or
// dropped changes the API the page is written against, so the design doc and CLAUDE.md follow it.
func TestConsoleEndpointsAreDocumented(t *testing.T) {
	routes := regexp.MustCompile(`"POST (/api/inventory/\w+)"`).FindAllStringSubmatch(readFile(t, "../server/http.go"), -1)
	if len(routes) != 3 {
		t.Fatalf("http.go registers %d console routes, want select, query and adjust", len(routes))
	}
	doc := readFile(t, "../../docs/specs/launchpad.md")
	claude := readFile(t, "../../CLAUDE.md")
	for _, m := range routes {
		if !strings.Contains(doc, "`"+m[1]+"`") {
			t.Errorf("docs/specs/launchpad.md does not describe %s", m[1])
		}
		if !strings.Contains(claude, strings.TrimPrefix(m[1], "/api/inventory/")) {
			t.Errorf("CLAUDE.md does not mention %s", m[1])
		}
	}
	// the console is behind the gate like every state change: the routes are in the gated mux
	src := readFile(t, "../server/http.go")
	if strings.Index(src, `"POST /api/inventory/select"`) > strings.Index(src, `root.Handle("/", securityHeaders(s.gate(mux)))`) {
		t.Error("the console routes are not registered on the gated mux")
	}
}

// The Terraform here is plain top-level .tf files that this suite can read. A module, a .tf.json
// file or an ACL would add credentials or permissions that the parses of the role bindings and the
// keys do not see.
func TestTerraformIsPlainFilesTheTestsCanRead(t *testing.T) {
	if files, _ := filepath.Glob("../../tf/*.tf.json"); len(files) != 0 {
		t.Errorf("%v: Terraform in JSON is not read by the contract tests: write .tf", files)
	}
	files, _ := filepath.Glob("../../tf/*.tf")
	if len(files) == 0 {
		t.Fatal("no tf files")
	}
	for _, f := range files {
		src := code(readFile(t, f))
		if regexp.MustCompile(`(?m)^\s*module\s+"`).MatchString(src) {
			t.Errorf("%s declares a module: its resources would not be seen by the contract tests", f)
		}
		if m := regexp.MustCompile(`(?m)^\s*resource\s+"(confluent_\w*acl\w*)"`).FindStringSubmatch(src); m != nil {
			t.Errorf("%s declares %s: an ACL grants a permission the role-binding allow-list does not cover", f, m[1])
		}
	}
}

// local.from_secret maps each secret name to the JSON key of the same name in the one secret, and
// the secret holds exactly those keys. A task's secret is injected from ARN:KEY::, so a name that
// maps to another key would give a task another credential than its variable says.
func TestSecretNamesAreTheJSONKeysOfTheSecret(t *testing.T) {
	ecs := code(readFile(t, "../../tf/ecs.tf"))
	m := regexp.MustCompile(`(?s)from_secret\s*=\s*\{\s*for k in \[(.*?)\]\s*:\s*k\s*=>\s*"\$\{local\.secret_arn\}:\$\{k\}::"\s*\}`).FindStringSubmatch(ecs)
	if m == nil {
		t.Fatal(`tf/ecs.tf: local.from_secret is not { for k in [names] : k => "${local.secret_arn}:${k}::" }, the shape that maps each name to the JSON key of the same name`)
	}
	var names []string
	for _, n := range regexp.MustCompile(`"([A-Z][A-Z0-9_]*)"`).FindAllStringSubmatch(m[1], -1) {
		names = append(names, n[1])
	}
	secrets := code(readFile(t, "../../tf/secrets.tf"))
	body := regexp.MustCompile(`(?s)secret_string\s*=\s*jsonencode\(\{(.*?)\n\s*\}\)`).FindStringSubmatch(secrets)
	if body == nil {
		t.Fatal("tf/secrets.tf: the secret is not a jsonencode({...})")
	}
	var keys []string
	for _, k := range regexp.MustCompile(`(?m)^\s*([A-Z][A-Z0-9_]*)\s*=`).FindAllStringSubmatch(body[1], -1) {
		keys = append(keys, k[1])
	}
	slices.Sort(names)
	slices.Sort(keys)
	if len(names) < 10 || len(slices.Compact(slices.Clone(names))) != len(names) {
		t.Errorf("from_secret names %v: too few, or a name twice", names)
	}
	if !slices.Equal(names, keys) {
		t.Errorf("from_secret maps %v but the secret holds %v: a name that is not a key gives a task nothing, and a key that is not a name is never injected", names, keys)
	}
}

// Every IAM resource in the Terraform is one this test knows, so a policy or an attachment added
// anywhere (a new file, an ARN of a managed policy) fails here until someone decides it is meant.
// The catalogue's table is reachable only through the control role's one policy.
func TestTheIAMResourcesAreExactlyTheKnownOnes(t *testing.T) {
	files, err := filepath.Glob("../../tf/*.tf")
	if err != nil || len(files) == 0 {
		t.Fatalf("no Terraform files: %v", err)
	}
	want := map[string]bool{
		"aws_iam_role.execution":                   true,
		"aws_iam_role.query":                       true,
		"aws_iam_role.control":                     true,
		"aws_iam_role_policy_attachment.execution": true,
		"aws_iam_role_policy.execution_secrets":    true,
		"aws_iam_role_policy.query":                true,
		"aws_iam_role_policy.control":              true,
		"aws_iam_role_policy.control_catalogue":    true,
	}
	got := map[string]bool{}
	// Any name Terraform allows: letters, digits, underscores and hyphens.
	decl := regexp.MustCompile(`(?m)^\s*resource\s+"(aws_iam_[A-Za-z0-9_]+)"\s+"([A-Za-z0-9_-]+)"`)
	for _, f := range files {
		src := readFile(t, f)
		// Permissions can also be written inside a role, where no resource of their own shows them.
		for _, inline := range []string{"inline_policy", "managed_policy_arns"} {
			if strings.Contains(src, inline) {
				t.Errorf("%s uses %s, which grants a permission without an IAM resource of its own", f, inline)
			}
		}
		// A declaration the pattern above cannot read would slip past the list, so count both ways.
		if n, read := len(regexp.MustCompile(`resource\s+"aws_iam_`).FindAllString(src, -1)), len(decl.FindAllString(src, -1)); n != read {
			t.Errorf("%s declares %d IAM resources and this test reads %d: one is written in a way it cannot see", f, n, read)
		}
		for _, m := range decl.FindAllStringSubmatch(src, -1) {
			got[m[1]+"."+m[2]] = true
		}
		if !strings.HasSuffix(f, "ecs.tf") {
			if strings.Contains(src, `"dynamodb:`) {
				t.Errorf("%s names a DynamoDB action: the catalogue's permission is in ecs.tf, in one policy", f)
			}
		}
		// A managed policy would grant what this test cannot see.
		for _, m := range regexp.MustCompile(`arn:[^"\s]*:iam::aws:policy/[A-Za-z0-9+=,.@_/-]+`).FindAllString(src, -1) {
			if !strings.HasSuffix(m, "service-role/AmazonECSTaskExecutionRolePolicy") {
				t.Errorf("%s attaches the managed policy %s", f, m)
			}
		}
	}
	for r := range got {
		if !want[r] {
			t.Errorf("%s is an IAM resource this test does not know: say what it grants and add it", r)
		}
	}
	for r := range want {
		if !got[r] {
			t.Errorf("%s is expected and was not found", r)
		}
	}
	// The table's ARN is named once outside its own file: in the policy.
	if n := strings.Count(readFile(t, "../../tf/ecs.tf"), "aws_dynamodb_table.catalogue.arn"); n != 1 {
		t.Errorf("the catalogue table's ARN appears %d times in ecs.tf, want once (the control policy)", n)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "ecs.tf") || strings.HasSuffix(f, "catalogue.tf") {
			continue
		}
		if strings.Contains(readFile(t, f), "aws_dynamodb_table.catalogue") {
			t.Errorf("%s refers to the catalogue's table", f)
		}
	}
}

// Launchpad's control hook (POST /control): its token is its own secret, held by the control task
// alone, and the output Launchpad reads carries it with an HTTPS address on CloudFront.
func TestTheControlHookTokenIsHeldByTheControlTaskAlone(t *testing.T) {
	ecs := readFile(t, "../../tf/ecs.tf")
	secrets := code(readFile(t, "../../tf/secrets.tf"))
	outputs := code(readFile(t, "../../tf/outputs.tf"))

	// Only control is given it, as a secret and never as a plain variable.
	for _, role := range []string{config.RoleControl, config.RoleProducer, config.RoleQuery} {
		src := block(t, ecs, role+"_secrets")
		has := strings.Contains(src, `"LIGHTNING_CONTROL_TOKEN"`)
		if want := role == config.RoleControl; has != want {
			t.Errorf("%s_secrets holds LIGHTNING_CONTROL_TOKEN: %v, want %v", role, has, want)
		}
		if strings.Contains(block(t, ecs, role+"_env"), "CONTROL_TOKEN") {
			t.Errorf("%s_env holds the control token as a plain variable", role)
		}
		read, required := readAndRequired(t, role)
		if want := role == config.RoleControl; read["LIGHTNING_CONTROL_TOKEN"] != want || required["LIGHTNING_CONTROL_TOKEN"] != want {
			t.Errorf("%s: config reads the control token %v and requires it %v, want both %v", role, read["LIGHTNING_CONTROL_TOKEN"], required["LIGHTNING_CONTROL_TOKEN"], want)
		}
	}
	// It is injected from its own entry of the secret, which is its own random password.
	if !regexp.MustCompile(`name\s*=\s*"LIGHTNING_CONTROL_TOKEN",\s*valueFrom\s*=\s*local\.from_secret\["CONTROL_TOKEN"\]`).MatchString(ecs) {
		t.Error("LIGHTNING_CONTROL_TOKEN is not injected from the CONTROL_TOKEN entry")
	}
	if !regexp.MustCompile(`(?m)^\s*CONTROL_TOKEN\s*=\s*random_password\.control_token\.result\s*$`).MatchString(secrets) {
		t.Error("the secret's CONTROL_TOKEN is not random_password.control_token")
	}
	if !regexp.MustCompile(`(?m)^resource "random_password" "control_token" \{`).MatchString(secrets) {
		t.Error("tf/secrets.tf has no random_password.control_token")
	}
	// The three tokens are three passwords.
	for entry, pw := range map[string]string{"ACCESS_TOKEN": "access_token", "WORKER_TOKEN": "worker_token", "CONTROL_TOKEN": "control_token"} {
		if !regexp.MustCompile(`(?m)^\s*` + entry + `\s*=\s*random_password\.` + pw + `\.result\s*$`).MatchString(secrets) {
			t.Errorf("the secret's %s is not random_password.%s", entry, pw)
		}
	}
	// The password is used where the hook is: the secret and the output, nowhere else.
	files, _ := filepath.Glob("../../tf/*.tf")
	for _, f := range files {
		src := code(readFile(t, f))
		uses := strings.Count(src, "random_password.control_token")
		switch filepath.Base(f) {
		case "secrets.tf":
			if uses != 1 {
				t.Errorf("%s uses the control password %d times, want once (the secret)", f, uses)
			}
		case "outputs.tf":
			if uses != 1 {
				t.Errorf("%s uses the control password %d times, want once (launchpad_control)", f, uses)
			}
		default:
			if uses != 0 {
				t.Errorf("%s uses the control password: it is the hook's alone", f)
			}
		}
	}
	// The output: sensitive, an HTTPS URL on CloudFront at /control, the control token and nothing else.
	out := regexp.MustCompile(`(?s)output "launchpad_control" \{(.*?)\n\}`).FindStringSubmatch(outputs)
	if out == nil {
		t.Fatal("tf/outputs.tf has no launchpad_control")
	}
	if !regexp.MustCompile(`(?m)^\s*sensitive\s*=\s*true\s*$`).MatchString(out[1]) {
		t.Error("launchpad_control is not sensitive: its token would show in Terraform's output")
	}
	for _, want := range []string{`url   = "https://${aws_cloudfront_distribution.demo.domain_name}/control"`, `token = random_password.control_token.result`} {
		if !strings.Contains(out[1], want) {
			t.Errorf("launchpad_control lacks %s", want)
		}
	}
	for _, not := range []string{"access_token", "worker_token", "http://"} {
		if strings.Contains(out[1], not) {
			t.Errorf("launchpad_control names %s", not)
		}
	}
}

// The hook is called by Launchpad, which is not in the VPC, so it goes through CloudFront. The
// route is not behind a path rule, a second behaviour or a firewall that would refuse it, and the
// request keeps its Authorization header and its POST. The one path that is refused through
// CloudFront is the workers', and the app does that, not the routing.
func TestTheControlRouteIsReachableThroughCloudFront(t *testing.T) {
	cf := code(readFile(t, "../../tf/cloudfront.tf"))
	if strings.Contains(cf, "ordered_cache_behavior") {
		t.Error("tf/cloudfront.tf has a second cache behaviour: /control would have to be allowed in it")
	}
	if !regexp.MustCompile(`allowed_methods\s*=\s*\[[^\]]*"POST"`).MatchString(cf) {
		t.Error("CloudFront does not forward POST: the hook is a POST")
	}
	// The origin request policy that forwards every viewer header, Authorization included.
	if !strings.Contains(cf, "origin_request_policy_id = local.origin_policy_all_viewer_and_cf") || !strings.Contains(cf, `origin_policy_all_viewer_and_cf = "33f36d7e-f396-46d9-90e0-52428a34d9dc"`) {
		t.Error("CloudFront does not forward the Authorization header to the app")
	}
	if strings.Contains(cf, "web_acl_id") {
		t.Error("tf/cloudfront.tf has a web ACL: say here whether it lets POST /control through")
	}
	all := ""
	files, _ := filepath.Glob("../../tf/*.tf")
	for _, f := range files {
		all += code(readFile(t, f)) + "\n"
	}
	for _, rule := range []string{`"aws_lb_listener_rule"`, `"aws_wafv2_`, `"aws_cloudfront_function"`, `lambda_function_association`} {
		if strings.Contains(all, rule) {
			t.Errorf("tf/ declares %s: a rule in front of the app may refuse POST /control, so decide it here", rule)
		}
	}
	// The listener forwards everything to the one target group.
	listener := regexp.MustCompile(`(?s)resource "aws_lb_listener" "http" \{(.*?)\n\}`).FindStringSubmatch(code(readFile(t, "../../tf/network.tf")))
	if listener == nil || strings.Count(listener[1], "default_action") != 1 || !strings.Contains(listener[1], `type             = "forward"`) {
		t.Error("the load balancer's listener is not one default action that forwards")
	}
	// In the app: the route is registered on the root mux, outside the gate, and not as /internal.
	src := readFile(t, "../server/http.go")
	route := strings.Index(src, `root.HandleFunc("POST "+ControlPath, s.handleControl)`)
	gated := strings.Index(src, `root.Handle("/", securityHeaders(s.gate(mux)))`)
	if route < 0 || gated < 0 || route > gated {
		t.Error("POST /control is not registered on the root mux before the gate's catch-all")
	}
	if strings.Contains(src, `mux.HandleFunc("POST "+ControlPath`) {
		t.Error("POST /control is registered behind the cookie gate")
	}
	ctl := code(readFile(t, "../server/control.go"))
	if strings.Contains(ctl, "viaCloudFront") {
		t.Error("the control hook refuses requests that came through CloudFront: Launchpad comes that way")
	}
	if !strings.Contains(code(src), "func (s *Service) handleHeartbeat") || !strings.Contains(code(src), "viaCloudFront(r) || !bearer(r, s.o.WorkerToken)") {
		t.Error("the workers' route no longer refuses a request that came through CloudFront")
	}
	if !strings.Contains(ctl, `ControlPath = "/control"`) {
		t.Error("the control route is not /control, which launchpad_control names")
	}
}

// The signed access link's settings: the variables Launchpad passes (and the warnings of
// Launchpad's interface check for them), the two modes of launchpad_url, and the control task as the
// only one given them.
func TestSignedLinkSettingsAreWiredForControlOnly(t *testing.T) {
	secrets := code(readFile(t, "../../tf/secrets.tf"))
	vars := code(readFile(t, "../../tf/variables.tf"))
	key := regexp.MustCompile(`(?s)variable "launchpad_access_public_key" \{(.*?)\n\}`).FindStringSubmatch(vars)
	if key == nil || !regexp.MustCompile(`(?m)^\s*default\s*=\s*""\s*$`).MatchString(key[1]) {
		t.Error(`launchpad_access_public_key must be declared with default = "": a Launchpad from before signed links passes no value`)
	}
	if key != nil && strings.Contains(key[1], "sensitive") {
		t.Error("the public key is not a secret")
	}
	for _, v := range []string{"launchpad_instance_id", "launchpad_demo_id"} {
		if !regexp.MustCompile(`variable "` + v + `" \{`).MatchString(vars) {
			t.Errorf("tf/variables.tf does not declare %s: the audience of a signed link is <demo id>/<instance id>", v)
		}
	}
	ecs := readFile(t, "../../tf/ecs.tf")
	env := map[string]string{
		"LIGHTNING_ACCESS_PUBLIC_KEY": `{ name = "LIGHTNING_ACCESS_PUBLIC_KEY", value = var.launchpad_access_public_key }`,
		"LIGHTNING_LAUNCHPAD_AUD":     `{ name = "LIGHTNING_LAUNCHPAD_AUD", value = "${var.launchpad_demo_id}/${var.launchpad_instance_id}" }`,
	}
	for _, role := range []string{config.RoleControl, config.RoleProducer, config.RoleQuery} {
		read, required := readAndRequired(t, role)
		for name, line := range env {
			has := strings.Contains(block(t, ecs, role+"_env"), line)
			if want := role == config.RoleControl; has != want || read[name] != want {
				t.Errorf("%s: %s is set %v and read %v, want both %v", role, name, has, read[name], want)
			}
			if required[name] {
				t.Errorf("%s requires %s: with no key the demo is in the legacy mode and needs neither", role, name)
			}
		}
	}
	// A key that is not base64 of a DER key is refused at plan time (the task would refuse to start).
	if key != nil {
		val := regexp.MustCompile(`(?s)validation \{(.*?)\n  \}`).FindStringSubmatch(key[1])
		if val == nil || !strings.Contains(val[1], `var.launchpad_access_public_key == "" ||`) || !strings.Contains(val[1], `^[A-Za-z0-9+/]+={0,2}$`) || !strings.Contains(val[1], "% 4 == 0") {
			t.Error("launchpad_access_public_key has no validation: empty, or the standard base64 of a DER key")
		}
	}
	// The access token is made again when an instance goes from the legacy mode to signed links: in
	// the old link it never expired, and it keys the session cookie of the signed mode.
	pw := regexp.MustCompile(`(?s)resource "random_password" "access_token" \{(.*?)\n\}`).FindStringSubmatch(secrets)
	// null in the legacy mode, so that a plain update of an existing instance replaces nothing (adding
	// keepers to a password that exists forces a replacement, even from null to a map).
	if pw == nil || !regexp.MustCompile(`(?m)^\s*keepers\s*=\s*var\.launchpad_access_public_key\s*!=\s*""\s*\?\s*\{\s*signed\s*=\s*"true"\s*\}\s*:\s*null\s*$`).MatchString(pw[1]) {
		t.Error(`random_password.access_token has no keepers = var.launchpad_access_public_key != "" ? { signed = "true" } : null: moving between the modes would keep a token that an old link still holds, or a legacy update would replace it`)
	}
	// launchpad_url: today's link when there is no key, the bare address when there is one.
	outputs := code(readFile(t, "../../tf/outputs.tf"))
	url := regexp.MustCompile(`(?s)output "launchpad_url" \{(.*?)\n\}`).FindStringSubmatch(outputs)
	if url == nil {
		t.Fatal("tf/outputs.tf has no launchpad_url")
	}
	for _, want := range []string{
		`var.launchpad_access_public_key == "" ?`,
		`"https://${aws_cloudfront_distribution.demo.domain_name}/?access=${random_password.access_token.result}"`,
		`: "https://${aws_cloudfront_distribution.demo.domain_name}/"`,
		"sensitive   = true",
	} {
		if !strings.Contains(url[1], want) {
			t.Errorf("launchpad_url lacks %s", want)
		}
	}
	// Launchpad's gate and the demo agree on the cookie name and the parameter.
	if !strings.Contains(code(readFile(t, "../server/http.go")), `AccessParam = "access"`) {
		t.Error("the link's parameter is not access")
	}
}

// The new routes are described in the design doc and CLAUDE.md, as the console's are.
func TestTheControlAndResourcesRoutesAreDocumented(t *testing.T) {
	doc := readFile(t, "../../docs/specs/launchpad.md")
	claude := readFile(t, "../../CLAUDE.md")
	for _, route := range []string{"POST /control", "GET /api/resources"} {
		if !strings.Contains(doc, "`"+route+"`") {
			t.Errorf("docs/specs/launchpad.md does not describe %s", route)
		}
	}
	for _, word := range []string{"/control", "/api/resources", "launchpad_control"} {
		if !strings.Contains(claude, word) {
			t.Errorf("CLAUDE.md does not mention %s", word)
		}
	}
	src := readFile(t, "../server/http.go")
	if !strings.Contains(src, `"GET /api/resources"`) {
		t.Error("http.go does not register GET /api/resources")
	}
	// Every pattern the resources use is in the doc's table of console links, with confirmed: no.
	links := readFile(t, "../server/consolelinks.go")
	for _, pattern := range []string{"/environments/<env>/clusters", "/environments/<env>/clusters/<lkc>", "/environments/<env>/clusters/<lkc>/topics/<topic>/overview"} {
		if !strings.Contains(links, pattern) {
			t.Errorf("consolelinks.go does not name the pattern %s", pattern)
		}
		if !strings.Contains(doc, "`"+pattern+"`") {
			t.Errorf("docs/specs/launchpad.md does not list the console link pattern %s", pattern)
		}
	}
	for _, c := range regexp.MustCompile(`(?m)^verified\w+Link\s*=\s*(\w+)`).FindAllStringSubmatch(strings.ReplaceAll(links, "\t", ""), -1) {
		if c[1] != "false" && !strings.Contains(doc, "confirmed: yes") {
			t.Errorf("a link pattern is marked verified in consolelinks.go and docs/specs/launchpad.md records no confirmation")
		}
	}
}
