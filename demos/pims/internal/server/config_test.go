package server

import (
	"fmt"
	"strings"
	"testing"
)

func fullEnv() map[string]string {
	return map[string]string{
		"PIMS_ACCESS_TOKEN":               "0123456789abcdef0123456789abcdef",
		"PIMS_AWS_REGION":                 "us-east-1",
		"PIMS_CC_API_KEY":                 "CCKEY",
		"PIMS_CC_API_SECRET":              "ccsecret-value",
		"PIMS_ORGANIZATION_ID":            "org-1",
		"PIMS_ENVIRONMENT_ID":             "env-1",
		"PIMS_KAFKA_CLUSTER_ID":           "lkc-1",
		"PIMS_KAFKA_BOOTSTRAP":            "pkc-1.us-east-1.aws.confluent.cloud:9092",
		"PIMS_KAFKA_API_KEY":              "KK",
		"PIMS_KAFKA_API_SECRET":           "kafka-secret-value",
		"PIMS_SCHEMA_REGISTRY_URL":        "https://psrc-1.us-east-1.aws.confluent.cloud",
		"PIMS_SCHEMA_REGISTRY_API_KEY":    "SK",
		"PIMS_SCHEMA_REGISTRY_API_SECRET": "sr-secret-value",
		"PIMS_TABLEFLOW_API_KEY":          "TK",
		"PIMS_TABLEFLOW_API_SECRET":       "tf-secret-value",
		"PIMS_TABLEFLOW_CATALOG_ENDPOINT": "https://tableflow.us-east-1.aws.confluent.cloud/iceberg/catalog/organizations/o/environments/e",
		"PIMS_MYSQL_ROOT_PASSWORD":        "root-password-value",
		"PIMS_MYSQL_APP_PASSWORD":         "app-password-value",
		"PIMS_MYSQL_DEBEZIUM_PASSWORD":    "dbz-password-value",
		"PIMS_AGENT_TOKEN":                "agent-token-value",
		"PIMS_SHUTDOWN_TOKEN":             "shutdown-0123456789abcdefghijklmnop",
		"PIMS_CONTROL_TOKEN":              "control-0123456789abcdefghijklmnopq",
		"PIMS_STATE_TABLE":                "pims-abc123-state",
		"PIMS_SCHEMA_REGISTRY_CLUSTER_ID": "lsrc-abc12",
	}
}

func load(env map[string]string) (Config, error) {
	return LoadConfig(func(k string) string { return env[k] })
}

func TestLoadConfigDefaultsAndOutputs(t *testing.T) {
	c, err := load(fullEnv())
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":8080" || c.MySQLHost != "127.0.0.1" || c.MySQLPort != 3306 {
		t.Errorf("defaults: %+v", c)
	}
	if c.ConnectURL != "http://127.0.0.1:8083" || c.AgentURL != "http://127.0.0.1:8081" {
		t.Errorf("urls: %s %s", c.ConnectURL, c.AgentURL)
	}
	if got := strings.Join(c.Outputs.Topics, ","); got != "practices,patients,appointments,visits" {
		t.Errorf("topics default = %s", got)
	}
	if c.Outputs.KafkaClusterID != "lkc-1" || c.Outputs.TableflowEnabled {
		t.Errorf("outputs: %+v", c.Outputs)
	}
}

func TestLoadConfigOverrides(t *testing.T) {
	env := fullEnv()
	env["PIMS_LISTEN"], env["PIMS_MYSQL_ADDR"], env["PIMS_TOPICS"] = ":9000", "10.0.0.1:3307", " a , b,,c "
	c, err := load(env)
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":9000" || c.MySQLHost != "10.0.0.1" || c.MySQLPort != 3307 || strings.Join(c.Outputs.Topics, ",") != "a,b,c" {
		t.Errorf("%+v", c)
	}
}

func TestLoadConfigReportsEveryProblemAtOnce(t *testing.T) {
	_, err := load(map[string]string{"PIMS_ACCESS_TOKEN": "short", "PIMS_MYSQL_ADDR": "nope"})
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"PIMS_AWS_REGION is not set", "PIMS_KAFKA_BOOTSTRAP is not set", "PIMS_AGENT_TOKEN is not set", "PIMS_STATE_TABLE is not set", "PIMS_CONTROL_TOKEN is not set", "PIMS_SHUTDOWN_TOKEN is not set", "at least 24 characters", `"nope" is not host:port`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q: %v", want, err)
		}
	}
}

func TestConfigNeverPrintsSecrets(t *testing.T) {
	c, err := load(fullEnv())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{fmt.Sprint(c), fmt.Sprintf("%v %+v %#v", c, c, c), c.LogValue().String()} {
		for k, v := range fullEnv() {
			if strings.Contains(k, "SECRET") || strings.Contains(k, "PASSWORD") || strings.Contains(k, "TOKEN") {
				if strings.Contains(s, v) {
					t.Errorf("%s leaked into %q", k, s)
				}
			}
		}
	}
}

func TestTheFourTokensMustDiffer(t *testing.T) {
	env := fullEnv()
	names := []string{"PIMS_ACCESS_TOKEN", "PIMS_SHUTDOWN_TOKEN", "PIMS_CONTROL_TOKEN", "PIMS_AGENT_TOKEN"}
	// Every pair, whichever way round: one token must never open two doors. The agent token is the
	// DuckDB container's, and the operator's SQL runs beside it.
	for i, a := range names {
		for _, b := range names[i+1:] {
			e := fullEnv()
			e[b] = env[a]
			if _, err := load(e); err == nil || !strings.Contains(err.Error(), "must all differ") {
				t.Errorf("%s set to the value of %s: err = %v, want a refusal that says the tokens must differ", b, a, err)
			}
		}
	}
	for name, set := range map[string]map[string]string{
		"a short shutdown token": {"PIMS_SHUTDOWN_TOKEN": "short"},
		"a short control token":  {"PIMS_CONTROL_TOKEN": "short"},
	} {
		e := fullEnv()
		for k, v := range set {
			e[k] = v
		}
		if _, err := load(e); err == nil {
			t.Errorf("%s: LoadConfig accepted it", name)
		}
	}
	// And two that are the same only because both are missing are reported as missing, not as equal.
	e := fullEnv()
	delete(e, "PIMS_SHUTDOWN_TOKEN")
	delete(e, "PIMS_CONTROL_TOKEN")
	if _, err := load(e); err == nil || strings.Contains(err.Error(), "must all differ") {
		t.Errorf("two missing tokens: %v", err)
	}
}

// The problems are told in one order, the same every time, so a task that cannot start logs the
// same line twice and a person can compare two of them.
func TestTheProblemsAreInADeterministicOrder(t *testing.T) {
	env := fullEnv()
	env["PIMS_ACCESS_TOKEN"], env["PIMS_SHUTDOWN_TOKEN"], env["PIMS_CONTROL_TOKEN"] = "a", "b", "c"
	env["PIMS_MYSQL_ADDR"] = "nope"
	delete(env, "PIMS_STATE_TABLE")
	_, first := load(env)
	if first == nil {
		t.Fatal("want an error")
	}
	for range 100 {
		if _, err := load(env); err == nil || err.Error() != first.Error() {
			t.Fatalf("the problems came in a different order:\n%v\n%v", first, err)
		}
	}
	// Access, shutdown and control are in that order.
	msg := first.Error()
	a, s, c := strings.Index(msg, "PIMS_ACCESS_TOKEN must"), strings.Index(msg, "PIMS_SHUTDOWN_TOKEN must"), strings.Index(msg, "PIMS_CONTROL_TOKEN must")
	if a < 0 || s < a || c < s {
		t.Errorf("the token problems are not in order: %s", msg)
	}
}

func TestTheAccessModeFollowsTheKey(t *testing.T) {
	c, err := load(fullEnv())
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessPublicKey != "" || c.accessMode() != "legacy token" {
		t.Errorf("no key: %+v", c)
	}
	env := fullEnv()
	env["PIMS_ACCESS_PUBLIC_KEY"], env["PIMS_LAUNCHPAD_AUD"] = goldenKey, goldenAud
	if c, err = load(env); err != nil || c.accessMode() != "signed "+goldenAud {
		t.Errorf("a key and an audience: %v, %q", err, c.accessMode())
	}
}

func TestAKeyThatDoesNotParseStopsTheServerRatherThanFallingBackToTheToken(t *testing.T) {
	for name, set := range map[string]map[string]string{
		"not base64":          {"PIMS_ACCESS_PUBLIC_KEY": "!!!not base64!!!", "PIMS_LAUNCHPAD_AUD": goldenAud},
		"not a key":           {"PIMS_ACCESS_PUBLIC_KEY": "AAAA", "PIMS_LAUNCHPAD_AUD": goldenAud},
		"a key and no aud":    {"PIMS_ACCESS_PUBLIC_KEY": goldenKey},
		"an aud with no demo": {"PIMS_ACCESS_PUBLIC_KEY": goldenKey, "PIMS_LAUNCHPAD_AUD": "default"},
	} {
		env := fullEnv()
		for k, v := range set {
			env[k] = v
		}
		_, err := load(env)
		if err == nil || !strings.Contains(err.Error(), "PIMS_ACCESS_PUBLIC_KEY") {
			t.Errorf("%s: err = %v, want a refusal that names the key", name, err)
		}
	}
}
