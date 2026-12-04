package server

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"apidiag/internal/simstate"
	"apidiag/internal/simulator"
)

var envName = regexp.MustCompile(`"(APIDIAG_[A-Z0-9_]+)"`)

func namesIn(s string) map[string]bool {
	out := map[string]bool{}
	for _, m := range envName.FindAllStringSubmatch(s, -1) {
		out[m[1]] = true
	}
	return out
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The environment Terraform gives the app (tf/ecs.tf) and the one LoadConfig reads are
// two lists in two languages. A name that drifts apart fails a task at start up, in the
// cloud, minutes into a launch, so check it here.
func TestTerraformSetsExactlyWhatTheServerReads(t *testing.T) {
	src := readFile(t, "../../tf/ecs.tf")
	start := strings.Index(src, "app_env = [")
	end := strings.Index(src, "\n  ]\n}")
	if start < 0 || end < start {
		t.Fatal("could not find app_env and app_secrets in tf/ecs.tf")
	}
	given := namesIn(src[start:end])
	read := namesIn(readFile(t, "config.go"))

	_, loadErr := LoadConfig(func(string) string { return "" })
	if loadErr == nil {
		t.Fatal("LoadConfig accepted an empty environment")
	}
	var required []string
	for _, m := range regexp.MustCompile(`(APIDIAG_[A-Z0-9_]+) is not set`).FindAllStringSubmatch(loadErr.Error(), -1) {
		required = append(required, m[1])
	}
	for _, name := range required {
		if !given[name] {
			t.Errorf("tf/ecs.tf does not set %s, which the server requires", name)
		}
	}
	for name := range given {
		if !read[name] {
			t.Errorf("tf/ecs.tf sets %s, which the server does not read", name)
		}
	}
	if len(required) < 10 {
		t.Errorf("found only %d required names (%v): the parse is wrong", len(required), required)
	}
}

// Terraform registers the schema the simulator's producer would register itself. If they
// differ, the producer's registration fails the compatibility check, or Flink reads
// columns the app does not write.
func TestRegisteredSchemaIsTheProducersSchema(t *testing.T) {
	want, err := simulator.AvroSchemaJSON()
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	if err := json.Unmarshal([]byte(readFile(t, "../../tf/gateway-logs-value.avsc")), &a); err != nil {
		t.Fatalf("tf/gateway-logs-value.avsc is not JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		t.Fatal(err)
	}
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if string(ja) != string(jb) {
		t.Errorf("tf/gateway-logs-value.avsc differs from simulator.AvroSchemaJSON().\nregenerate it from:\n%s", want)
	}
}

// Four places name the topics: the server, Terraform and the Flink statements.
func TestTopicNamesAgree(t *testing.T) {
	m := regexp.MustCompile(`topic\s*=\s*"([^"]+)"`).FindStringSubmatch(readFile(t, "../../tf/confluent.tf"))
	if m == nil || m[1] != DefaultTopic {
		t.Fatalf("tf/confluent.tf names the topic %v, the server defaults to %q", m, DefaultTopic)
	}
	for _, f := range []string{"alter_watermark.sql", "detect_anomalies.sql"} {
		if !strings.Contains(readFile(t, "../../tf/flink/"+f), "`"+DefaultTopic+"`") {
			t.Errorf("tf/flink/%s does not read `%s`", f, DefaultTopic)
		}
	}
	if !strings.Contains(readFile(t, "../../tf/flink/detect_anomalies.sql"), "INSERT INTO "+UnhealthyEventsTopic) {
		t.Errorf("the detector does not write %s, which the monitor reads", UnhealthyEventsTopic)
	}
	if !strings.Contains(readFile(t, "../../tf/flink/create_anomaly_reports.sql"), "CREATE TABLE IF NOT EXISTS "+AnomalyReportsTopic) {
		t.Errorf("no table %s, which the reports tab reads", AnomalyReportsTopic)
	}
	if !strings.Contains(readFile(t, "../../tf/flink/create_unhealthy_events.sql"), "CREATE TABLE IF NOT EXISTS "+UnhealthyEventsTopic) {
		t.Errorf("no table %s, which the monitor reads", UnhealthyEventsTopic)
	}
	// The Resources page links to this topic too, and no Terraform resource names it.
	if !strings.Contains(readFile(t, "../../tf/flink/create_anomalies.sql"), "CREATE TABLE "+AnomaliesTopic) {
		t.Errorf("no table %s, which the Resources page links to", AnomaliesTopic)
	}
}

// The app reads api_anomaly_ai_reports into non-pointer fields, so every column must be
// NOT NULL: a nullable one is an Avro union the decoder cannot read into a plain string.
func TestReportTableColumnsAreNotNull(t *testing.T) {
	sql := readFile(t, "../../tf/flink/create_anomaly_reports.sql")
	for _, col := range []string{"api_id STRING", "http_status STRING", "detected_at TIMESTAMP_LTZ(3)", "agent_status STRING", "report STRING"} {
		if !strings.Contains(sql, col+" NOT NULL") {
			t.Errorf("%s must be NOT NULL", col)
		}
	}
}

// Terraform must not declare a backend: Launchpad supplies it.
func TestNoBackend(t *testing.T) {
	for _, f := range []string{"versions.tf", "confluent.tf", "flink.tf", "ai.tf", "ecs.tf", "network.tf", "cloudfront.tf", "secrets.tf", "state.tf", "outputs.tf", "variables.tf"} {
		if regexp.MustCompile(`backend\s+"`).MatchString(readFile(t, "../../tf/"+f)) {
			t.Errorf("tf/%s declares a backend, but Launchpad supplies the S3 backend", f)
		}
	}
}

// The agent's Bedrock key is made by Terraform and travels only from aws_iam_access_key to
// confluent_flink_connection. Nothing in the tree may hold a key, and no output or Flink
// statement may carry one.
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
		if strings.HasSuffix(path, ".jar") {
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

	ai := readFile(t, "../../tf/ai.tf")
	if !regexp.MustCompile(`aws_access_key\s*=\s*aws_iam_access_key\.flink_llm\.id`).MatchString(ai) ||
		!regexp.MustCompile(`aws_secret_key\s*=\s*aws_iam_access_key\.flink_llm\.secret`).MatchString(ai) {
		t.Error("the Flink connection must take its key from aws_iam_access_key.flink_llm, which Terraform makes")
	}
	tfs, _ := filepath.Glob("../../tf/*.tf")
	for _, f := range tfs {
		if filepath.Base(f) == "ai.tf" {
			continue
		}
		src := readFile(t, f)
		for _, bad := range []string{"flink_llm", "aws_iam_access_key", "aws_secret_key", "aws_access_key"} {
			if strings.Contains(src, bad) {
				t.Errorf("%s mentions %s: the Bedrock key must reach only the Flink connection in ai.tf", f, bad)
			}
		}
	}
	sqls, _ := filepath.Glob("../../tf/flink/*")
	for _, f := range sqls {
		if strings.Contains(strings.ToLower(readFile(t, f)), "aws-secret-key") {
			t.Errorf("%s holds a credential: it belongs in the Flink connection", f)
		}
	}
}

// The report statement reads a table, calls a function and runs an agent that other
// statements create, and Terraform only orders them if it says so.
func TestReportStatementWaitsForWhatItUses(t *testing.T) {
	ai := readFile(t, "../../tf/ai.tf")
	m := regexp.MustCompile(`(?s)resource "confluent_flink_statement" "ai_reports" \{.*?depends_on = \[(.*?)\]`).FindStringSubmatch(ai)
	if m == nil {
		t.Fatal("ai.tf has no ai_reports statement with depends_on")
	}
	for _, dep := range []string{"ai_agent", "emit_after_gap", "create_anomalies", "create_anomaly_reports"} {
		if !strings.Contains(m[1], "confluent_flink_statement."+dep) {
			t.Errorf("ai_reports must depend on %s", dep)
		}
	}
	sql := readFile(t, "../../tf/flink/ai_reports.sql")
	for _, want := range []string{"INSERT INTO `" + AnomalyReportsTopic + "`", "EmitAfterGap", "TABLE api_anomalies", "anomaly_investigation_agent"} {
		if !strings.Contains(sql, want) {
			t.Errorf("ai_reports.sql lacks %q", want)
		}
	}
	if !strings.Contains(readFile(t, "../../tf/flink/ai_agent.sql"), "CREATE AGENT anomaly_investigation_agent") {
		t.Error("ai_agent.sql does not create the agent ai_reports.sql runs")
	}
	if !strings.Contains(readFile(t, "../../tf/flink/create_anomalies.sql"), "CREATE TABLE api_anomalies") {
		t.Error("no table api_anomalies, which the report statement reads")
	}
}

// The function is registered by class name from a jar that a workflow builds from
// udf/emit-after-gap, and nothing else checks that the SQL and the source agree.
func TestEmitAfterGapIsWhatTheSQLRegisters(t *testing.T) {
	if !strings.Contains(readFile(t, "../../tf/flink/create_emit_after_gap.sql.tftpl"), "'org.example.EmitAfterGap'") {
		t.Error("the CREATE FUNCTION statement does not name org.example.EmitAfterGap")
	}
	src := readFile(t, "../../udf/emit-after-gap/src/main/java/org/example/EmitAfterGap.java")
	if !strings.Contains(src, "package org.example;") || !strings.Contains(src, "public class EmitAfterGap extends ProcessTableFunction") {
		t.Error("udf/emit-after-gap no longer defines org.example.EmitAfterGap, which the CREATE FUNCTION statement names")
	}
}

// Terraform and the release workflow must name the jar's release with one definition, or a
// launch asks for a release the workflow never makes. No jar may be committed either: the
// release is the only source of it.
func TestEmitAfterGapReleaseIsNamedByOneModule(t *testing.T) {
	ai := readFile(t, "../../tf/ai.tf")
	if !strings.Contains(ai, `source     = "./modules/udf-release"`) || !strings.Contains(ai, "module.udf_release.tag") {
		t.Error("tf/ai.tf must take the release tag from modules/udf-release")
	}
	if !strings.Contains(ai, "/releases/download/${module.udf_release.tag}/emit-after-gap.jar") {
		t.Error("tf/ai.tf must download emit-after-gap.jar from the release the module names")
	}
	wf := readFile(t, "../../../../.github/workflows/automated-api-diagnosis-udf.yml")
	if !strings.Contains(wf, "demos/automated-api-diagnosis/tf/modules/udf-release") || !strings.Contains(wf, `gh release create "$TAG"`) {
		t.Error("the udf workflow must name its release with modules/udf-release")
	}
	jars, _ := filepath.Glob("../../tf/udf/*.jar")
	if len(jars) > 0 {
		t.Errorf("a jar is committed (%v): the workflow publishes it as a release instead", jars)
	}
}

// Terraform replaces a Flink statement when its text changes, which an update of a running
// demo does: it deletes the statement and runs the new one. A plain CREATE TABLE then fails
// because the table is already there, and the update fails with it. So a statement that only
// creates a table must be repeatable. (A CREATE TABLE ... AS SELECT is not covered: it is
// also the long-running query, and IF NOT EXISTS would skip starting it.)
func TestTableStatementsCanBeRepeated(t *testing.T) {
	files, _ := filepath.Glob("../../tf/flink/create_*.sql")
	if len(files) == 0 {
		t.Fatal("no tf/flink/create_*.sql found")
	}
	for _, f := range files {
		sql := readFile(t, f)
		if !strings.Contains(sql, "CREATE TABLE") || regexp.MustCompile(`(?is)\bAS\s+SELECT\b`).MatchString(sql) {
			continue
		}
		if !strings.Contains(sql, "CREATE TABLE IF NOT EXISTS") {
			t.Errorf("%s must say CREATE TABLE IF NOT EXISTS: an update that changes it re-runs it on a table that exists", f)
		}
	}
}

// The part of tf/ecs.tf between two markers.
func between(t *testing.T, src, from, to string) string {
	t.Helper()
	i := strings.Index(src, from)
	if i < 0 {
		t.Fatalf("tf/ecs.tf has no %q", from)
	}
	j := strings.Index(src[i:], to)
	if j < 0 {
		t.Fatalf("tf/ecs.tf has no %q after %q", to, from)
	}
	return src[i : i+j]
}

// The Resources page shows the names of Terraform resources, which Terraform passes in
// APIDIAG_RESOURCE_NAMES. Both lists of keys are the same, and each name comes from a resource,
// not from a pattern the server rebuilds.
func TestResourceNamesComeFromTheTerraformResources(t *testing.T) {
	ecs := readFile(t, "../../tf/ecs.tf")
	block := between(t, ecs, "resource_names = {", "\n  }\n")
	entry := regexp.MustCompile(`(?m)^\s*(\w+)\s*=\s*(confluent_flink_statement|confluent_flink_connection|confluent_flink_artifact)\.(\w+)\.(statement_name|display_name)\s*$`)
	got := map[string]bool{}
	for _, m := range entry.FindAllStringSubmatch(block, -1) {
		got[m[1]] = true
	}
	lines := 0
	for _, l := range strings.Split(block, "\n")[1:] {
		if strings.Contains(l, "=") {
			lines++
		}
	}
	if lines != len(got) {
		t.Errorf("resource_names has %d entries and %d of them are a Flink statement, connection or artifact name: each name must come from its resource", lines, len(got))
	}
	for _, k := range ResourceKeys() {
		if !got[k] {
			t.Errorf("tf/ecs.tf resource_names has no %s, which the Resources page lists", k)
		}
		delete(got, k)
	}
	for k := range got {
		t.Errorf("tf/ecs.tf resource_names has %s, which the server does not read", k)
	}
	if !strings.Contains(ecs, `"APIDIAG_RESOURCE_NAMES", value = jsonencode(local.resource_names)`) {
		t.Error("tf/ecs.tf does not pass resource_names in APIDIAG_RESOURCE_NAMES")
	}
	if !strings.Contains(ecs, `"APIDIAG_FLINK_COMPUTE_POOL_ID", value = confluent_flink_compute_pool.demo.id`) {
		t.Error("tf/ecs.tf does not pass the compute pool's id")
	}
}

// docs/specs/launchpad.md keeps a table of every console link pattern, and none is confirmed
// until someone has opened it against a live console. The table and consolelinks.go agree: a row
// says yes only where the code says Verified, and then it carries the date.
func TestConsolePatternsAreInTheDocsAsTheCodeHasThem(t *testing.T) {
	doc := readFile(t, "../../docs/specs/launchpad.md")
	for _, p := range ConsolePatterns() {
		var row string
		for _, l := range strings.Split(doc, "\n") {
			if strings.HasPrefix(l, "|") && strings.Contains(l, "`"+p.Pattern+"`") {
				row = l
			}
		}
		if row == "" {
			t.Errorf("docs/specs/launchpad.md has no table row for the %s pattern %s", p.Name, p.Pattern)
			continue
		}
		// | Kind | Pattern | Used for | Confirmed | Verified on |
		cells := strings.Split(strings.Trim(row, "| "), "|")
		if len(cells) < 5 {
			t.Errorf("the row for the %s pattern has %d cells, want 5: %s", p.Name, len(cells), row)
			continue
		}
		confirmed, date := strings.TrimSpace(cells[len(cells)-2]), strings.TrimSpace(cells[len(cells)-1])
		switch {
		case !p.Verified && confirmed != "no":
			t.Errorf("the %s pattern is not verified in consolelinks.go, so its row must say confirmed: no, not %q", p.Name, confirmed)
		case p.Verified && (confirmed != "yes" || !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`).MatchString(date)):
			t.Errorf("the %s pattern is verified in consolelinks.go, so its row must say yes and the date it was opened (YYYY-MM-DD): %s", p.Name, row)
		}
	}
	// And every row of that table is a pattern the code builds.
	built := map[string]bool{}
	for _, p := range ConsolePatterns() {
		built[p.Pattern] = true
	}
	for _, l := range strings.Split(doc, "\n") {
		if m := regexp.MustCompile("^\\| [^|]* \\| `(https://confluent\\.cloud[^`]*)`").FindStringSubmatch(l); m != nil && !built[m[1]] {
			t.Errorf("docs/specs/launchpad.md lists %s, which consolelinks.go does not build", m[1])
		}
	}
}

// docs/specs/launchpad.md has the environment table of the contract with Terraform. It lists
// every variable the server reads and none that it does not.
func TestTheDocsEnvTableMatchesTheServer(t *testing.T) {
	doc := readFile(t, "../../docs/specs/launchpad.md")
	read := namesIn(readFile(t, "config.go"))
	listed := map[string]bool{}
	for _, l := range strings.Split(doc, "\n") {
		if !strings.HasPrefix(l, "| `APIDIAG_") {
			continue
		}
		first := strings.SplitN(strings.TrimPrefix(l, "|"), "|", 2)[0]
		for _, m := range regexp.MustCompile("`(APIDIAG_[A-Z0-9_]+)`").FindAllStringSubmatch(first, -1) {
			listed[m[1]] = true
		}
	}
	for name := range read {
		if !listed[name] {
			t.Errorf("docs/specs/launchpad.md does not list %s, which the server reads", name)
		}
	}
	for name := range listed {
		if !read[name] {
			t.Errorf("docs/specs/launchpad.md lists %s, which the server does not read", name)
		}
	}
}

// Nothing starts by itself: no switch for it in Terraform or the server.
func TestNoAutoStartInTerraform(t *testing.T) {
	for _, f := range []string{"ecs.tf", "variables.tf", "outputs.tf"} {
		if strings.Contains(strings.ToUpper(readFile(t, "../../tf/"+f)), "AUTOSTART") {
			t.Errorf("tf/%s mentions an autostart: no simulation starts by itself", f)
		}
	}
}

// The simulation's state: one table with the instance's suffix, destroyable, and a task role
// that reaches it and nothing else.
func TestStateTableAndTaskRoleAreWired(t *testing.T) {
	state := readFile(t, "../../tf/state.tf")
	for _, want := range []string{
		`resource "aws_dynamodb_table" "state"`,
		`"${local.name}-state"`,
		`billing_mode = "PAY_PER_REQUEST"`,
		`hash_key     = "id"`,
		`deletion_protection_enabled = false`,
	} {
		if !strings.Contains(state, want) {
			t.Errorf("tf/state.tf lacks %q", want)
		}
	}
	for _, bad := range []string{"point_in_time_recovery", "prevent_destroy", "stream_enabled", "global_secondary_index", "replica"} {
		if strings.Contains(state, bad) {
			t.Errorf("tf/state.tf has %s: the table holds nothing that outlives the demo", bad)
		}
	}
	if !strings.Contains(readFile(t, "../../internal/simstate/dynamo.go"), `attrID      = "id"`) {
		t.Error("internal/simstate keys the item by something other than id, which tf/state.tf declares")
	}

	ecs := readFile(t, "../../tf/ecs.tf")
	if !strings.Contains(ecs, `"APIDIAG_STATE_TABLE", value = aws_dynamodb_table.state.name`) {
		t.Error("tf/ecs.tf does not pass the table's name")
	}
	if !strings.Contains(ecs, "task_role_arn            = aws_iam_role.task.arn") {
		t.Error("the task definition does not use the task role")
	}
	if n := strings.Count(ecs, `resource "aws_iam_role_policy_attachment"`); n != 1 || !strings.Contains(ecs, "role       = aws_iam_role.execution.name") {
		t.Errorf("tf/ecs.tf attaches %d managed policies: only the execution role has one, and the task role has none", n)
	}
	// terraform fmt aligns the = signs, so compare with runs of spaces made one.
	policy := regexp.MustCompile(`[ \t]+`).ReplaceAllString(between(t, ecs, `resource "aws_iam_role_policy" "task_state"`, "\n}\n"), " ")
	// The code calls only UpdateItem (simstate.API has no other method), so that is all it is given,
	// on the one table and for the one item.
	for _, want := range []string{
		`Action = ["dynamodb:UpdateItem"]`,
		"Resource = aws_dynamodb_table.state.arn",
		`Condition = { "ForAllValues:StringEquals" = { "dynamodb:LeadingKeys" = ["` + simstate.ItemID + `"] } }`,
	} {
		if !strings.Contains(policy, want) {
			t.Errorf("the task role's policy lacks %q", want)
		}
	}
	for _, bad := range []string{"GetItem", "PutItem", "DeleteItem", "Scan", "Query", "BatchWrite"} {
		if strings.Contains(policy, bad) {
			t.Errorf("the task role's policy allows %s, which the code never calls", bad)
		}
	}
	if strings.Contains(policy, `"*"`) || strings.Contains(policy, "dynamodb:*") {
		t.Error("the task role's policy has a wildcard")
	}
	if n := strings.Count(ecs, `resource "aws_iam_role" "task"`); n != 1 {
		t.Errorf("tf/ecs.tf declares %d task roles", n)
	}
	// The comment that used to say the app has no AWS permissions would now be wrong.
	if strings.Contains(ecs, "has no AWS permissions") {
		t.Error("tf/ecs.tf still says the app has no AWS permissions")
	}
}

// The control hook: its own token, from the secret, and an https URL to the route the server
// has. The token is never the access token and is in no plain variable.
func TestControlHookIsWired(t *testing.T) {
	out := readFile(t, "../../tf/outputs.tf")
	hook := between(t, out, `output "launchpad_control"`, "\n}\n")
	for _, want := range []string{`"https://${aws_cloudfront_distribution.demo.domain_name}/control"`, "random_password.control_token.result", "sensitive = true", "jsonencode("} {
		if !strings.Contains(hook, want) {
			t.Errorf("the launchpad_control output lacks %q", want)
		}
	}
	if strings.Contains(hook, "access_token") {
		t.Error("the control hook carries the access token")
	}
	if !strings.Contains(readFile(t, "http.go"), `"POST /control"`) {
		t.Error("the server has no POST /control route for the URL in launchpad_control")
	}
	if !regexp.MustCompile(`(?s)resource "random_password" "control_token"`).MatchString(readFile(t, "../../tf/secrets.tf")) ||
		!strings.Contains(readFile(t, "../../tf/secrets.tf"), "CONTROL_TOKEN          = random_password.control_token.result") {
		t.Error("tf/secrets.tf does not put its own control token in the secret")
	}
	ecs := readFile(t, "../../tf/ecs.tf")
	plain := between(t, ecs, "app_env = [", "app_secrets = [")
	for _, name := range []string{"APIDIAG_CONTROL_TOKEN", "APIDIAG_ACCESS_TOKEN"} {
		if strings.Contains(plain, name) {
			t.Errorf("%s is in a plain environment variable", name)
		}
		if !strings.Contains(ecs[strings.Index(ecs, "app_secrets = ["):], name) {
			t.Errorf("%s does not come from Secrets Manager", name)
		}
	}
}

// Signed links: Launchpad's variable with the default an older Launchpad needs, the audience's
// two halves, and the address that carries a token only when there is no key.
func TestSignedLinkVariablesAreDeclared(t *testing.T) {
	vars := readFile(t, "../../tf/variables.tf")
	key := between2(t, vars, `variable "launchpad_access_public_key"`)
	if !regexp.MustCompile(`default\s*=\s*""`).MatchString(key) || !regexp.MustCompile(`type\s*=\s*string`).MatchString(key) {
		t.Error(`launchpad_access_public_key must be a string with default = "": a Launchpad from before links passes none`)
	}
	for _, name := range []string{"launchpad_instance_id", "launchpad_demo_id"} {
		if !strings.Contains(vars, `variable "`+name+`"`) {
			t.Errorf("tf/variables.tf does not declare %s: the audience of a link is <demo id>/<instance id>", name)
		}
	}
	if !strings.Contains(readFile(t, "../../tf/ecs.tf"), `"APIDIAG_LAUNCHPAD_AUD", value = "${var.launchpad_demo_id}/${var.launchpad_instance_id}"`) {
		t.Error("the audience is not <demo id>/<instance id>")
	}
	out := readFile(t, "../../tf/outputs.tf")
	if !strings.Contains(out, `var.launchpad_access_public_key == "" ? "https://${aws_cloudfront_distribution.demo.domain_name}/?access=${random_password.access_token.result}" : "https://${aws_cloudfront_distribution.demo.domain_name}/"`) {
		t.Error("launchpad_url must carry the token only when there is no signing key")
	}
}

// between2 returns a block from its opening line to the first closing brace in column 0.
func between2(t *testing.T, src, open string) string {
	t.Helper()
	return between(t, src, open, "\n}\n")
}

// The access token keys the session cookie in both modes. When an instance moves from the legacy link
// to signed links the token must change, or the legacy URL's token would still be good as a cookie
// key. Terraform regenerates it when the mode flips, through keepers.
func TestTheAccessTokenIsRegeneratedWhenTheLinkModeChanges(t *testing.T) {
	secrets := readFile(t, "../../tf/secrets.tf")
	block := between2(t, secrets, `resource "random_password" "access_token"`)
	// Null in legacy mode, a map when signed. Keepers on a password that already exists would replace
	// it ("forces replacement", null to a map), so a legacy instance must have none: a plain update
	// then changes nothing, and only a change of mode replaces the token.
	flat := regexp.MustCompile(`\s+`).ReplaceAllString(block, " ")
	if !strings.Contains(flat, `keepers = var.launchpad_access_public_key != "" ? { signed = "true" } : null`) {
		t.Errorf("random_password.access_token has no keepers that are null for legacy and a map when signed:\n%s", block)
	}
}

// A key that is not base64 should fail the plan, not crash-loop a task that cannot start with it.
func TestAMalformedAccessKeyFailsThePlan(t *testing.T) {
	block := between2(t, readFile(t, "../../tf/variables.tf"), `variable "launchpad_access_public_key"`)
	for _, want := range []string{"validation {", `var.launchpad_access_public_key == ""`, `regex("^[A-Za-z0-9+/]+={0,2}$", var.launchpad_access_public_key)`, "% 4 == 0"} {
		if !strings.Contains(block, want) {
			t.Errorf("the key's validation lacks %q", want)
		}
	}
}
