package server

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func fullEnv() map[string]string {
	return map[string]string{
		"APIDIAG_ACCESS_TOKEN":               strings.Repeat("t", 32),
		"APIDIAG_AWS_REGION":                 "us-east-1",
		"APIDIAG_DEMO_NAME":                  "automated-api-diagnosis-ab12cd",
		"APIDIAG_ENVIRONMENT_ID":             "env-1",
		"APIDIAG_KAFKA_CLUSTER_ID":           "lkc-1",
		"APIDIAG_KAFKA_BOOTSTRAP":            "pkc-1.us-east-1.aws.confluent.cloud:9092",
		"APIDIAG_KAFKA_API_KEY":              "kk",
		"APIDIAG_KAFKA_API_SECRET":           "ks-secret",
		"APIDIAG_SCHEMA_REGISTRY_URL":        "https://psrc-1.us-east-1.aws.confluent.cloud",
		"APIDIAG_SCHEMA_REGISTRY_API_KEY":    "sk",
		"APIDIAG_SCHEMA_REGISTRY_API_SECRET": "ss-secret",
		"APIDIAG_STATE_TABLE":                "automated-api-diagnosis-ab12cd-state",
		"APIDIAG_CONTROL_TOKEN":              strings.Repeat("c", 32),
	}
}

func getenv(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadConfigDefaults(t *testing.T) {
	c, err := LoadConfig(getenv(fullEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":8080" || c.Topic != DefaultTopic || c.AIReports || c.Signed() || c.AccessPublicKey != "" || c.FlinkComputePoolID != "" || len(c.ResourceNames) != 0 {
		t.Errorf("unexpected defaults: %+v", c)
	}
}

// Nothing starts by itself, so there is no switch for it: a leftover APIDIAG_AUTOSTART
// from an older task definition changes nothing.
func TestThereIsNoAutoStartSwitch(t *testing.T) {
	env := fullEnv()
	env["APIDIAG_AUTOSTART"] = "true"
	if _, err := LoadConfig(getenv(env)); err != nil {
		t.Fatalf("an old APIDIAG_AUTOSTART broke the start: %v", err)
	}
	src, err := os.ReadFile("config.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "AUTOSTART") || strings.Contains(string(src), "AutoStart") {
		t.Error("config.go still knows an autostart switch")
	}
}

func TestLoadConfigOptions(t *testing.T) {
	env := fullEnv()
	env["APIDIAG_AI_REPORTS"] = "true"
	env["APIDIAG_TOPIC"] = "logs"
	env["APIDIAG_FLINK_COMPUTE_POOL_ID"] = "lfcp-9"
	env["APIDIAG_RESOURCE_NAMES"] = `{"detect_anomalies":"d-detect"}`
	c, err := LoadConfig(getenv(env))
	if err != nil {
		t.Fatal(err)
	}
	if !c.AIReports || c.Topic != "logs" || c.FlinkComputePoolID != "lfcp-9" || c.ResourceNames[KeyDetectAnomalies] != "d-detect" {
		t.Errorf("options not read: %+v", c)
	}
}

func TestLoadConfigRefusesAWeakOrSharedControlToken(t *testing.T) {
	cases := map[string]func(env map[string]string){
		"missing":                  func(env map[string]string) { delete(env, "APIDIAG_CONTROL_TOKEN") },
		"short":                    func(env map[string]string) { env["APIDIAG_CONTROL_TOKEN"] = "short" },
		"the same as access token": func(env map[string]string) { env["APIDIAG_CONTROL_TOKEN"] = env["APIDIAG_ACCESS_TOKEN"] },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			env := fullEnv()
			mutate(env)
			if _, err := LoadConfig(getenv(env)); err == nil || !strings.Contains(err.Error(), "APIDIAG_CONTROL_TOKEN") {
				t.Fatalf("accepted: %v", err)
			}
		})
	}
}

func TestLoadConfigSignedLinks(t *testing.T) {
	env := fullEnv()
	env["APIDIAG_ACCESS_PUBLIC_KEY"] = goldenPublicKey
	env["APIDIAG_LAUNCHPAD_AUD"] = "sample-demo/3f9a1c"
	c, err := LoadConfig(getenv(env))
	if err != nil || !c.Signed() || c.LaunchpadAud != "sample-demo/3f9a1c" {
		t.Fatalf("signed config: %v %+v", err, c)
	}

	// A key that does not parse must stop the task, not leave it accepting the raw token.
	for name, mutate := range map[string]func(env map[string]string){
		"a key that is not base64":     func(env map[string]string) { env["APIDIAG_ACCESS_PUBLIC_KEY"] = "!!!not base64!!!" },
		"a key that is not a key":      func(env map[string]string) { env["APIDIAG_ACCESS_PUBLIC_KEY"] = "AAAA" },
		"no audience":                  func(env map[string]string) { delete(env, "APIDIAG_LAUNCHPAD_AUD") },
		"an audience with no instance": func(env map[string]string) { env["APIDIAG_LAUNCHPAD_AUD"] = "sample-demo" },
	} {
		t.Run(name, func(t *testing.T) {
			e := fullEnv()
			e["APIDIAG_ACCESS_PUBLIC_KEY"] = goldenPublicKey
			e["APIDIAG_LAUNCHPAD_AUD"] = "sample-demo/3f9a1c"
			mutate(e)
			if _, err := LoadConfig(getenv(e)); err == nil {
				t.Fatal("started with a signed-link setting that cannot work")
			}
		})
	}

	// With no key the audience is not needed, and a stray one changes nothing.
	legacy := fullEnv()
	legacy["APIDIAG_LAUNCHPAD_AUD"] = "x"
	if c, err := LoadConfig(getenv(legacy)); err != nil || c.Signed() {
		t.Errorf("legacy mode: %v signed=%v", err, c.Signed())
	}
}

// The Resources page is cosmetic. A names variable that is not what it should be must not stop a task
// that holds a billed demo and the control hook: the page just has no names, and a warning says why.
func TestLoadConfigToleratesNamesThatAreNotJSON(t *testing.T) {
	for name, raw := range map[string]string{
		"not JSON":                    "detect_anomalies=x",
		"a list":                      `["a","b"]`,
		"values that are not strings": `{"detect_anomalies":7}`,
		"truncated":                   `{"detect_anomalies":"x"`,
	} {
		env := fullEnv()
		env["APIDIAG_RESOURCE_NAMES"] = raw
		c, err := LoadConfig(getenv(env))
		if err != nil {
			t.Errorf("%s: the task would not start: %v", name, err)
			continue
		}
		if c.ResourceNames != nil {
			t.Errorf("%s: kept names from a value it could not read: %v", name, c.ResourceNames)
		}
		if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "APIDIAG_RESOURCE_NAMES") {
			t.Errorf("%s: warnings %v, want one that names the variable", name, c.Warnings)
		}
		if strings.Contains(strings.Join(c.Warnings, " "), raw) {
			t.Errorf("%s: the warning repeats the value", name)
		}
	}
	// A good value is no warning.
	env := fullEnv()
	env["APIDIAG_RESOURCE_NAMES"] = `{"detect_anomalies":"d"}`
	if c, err := LoadConfig(getenv(env)); err != nil || len(c.Warnings) != 0 {
		t.Errorf("%v %v", err, c.Warnings)
	}
	// And the signing key stays fatal: that one must never fall back to the legacy link.
	env["APIDIAG_ACCESS_PUBLIC_KEY"] = "AAAA"
	env["APIDIAG_LAUNCHPAD_AUD"] = "d/i"
	if _, err := LoadConfig(getenv(env)); err == nil {
		t.Error("a signing key that does not parse started the task")
	}
}

func TestLoadConfigReportsEveryProblem(t *testing.T) {
	env := fullEnv()
	delete(env, "APIDIAG_KAFKA_BOOTSTRAP")
	delete(env, "APIDIAG_ENVIRONMENT_ID")
	env["APIDIAG_AI_REPORTS"] = "maybe"
	_, err := LoadConfig(getenv(env))
	if err == nil {
		t.Fatal("accepted a broken environment")
	}
	for _, want := range []string{"APIDIAG_KAFKA_BOOTSTRAP is not set", "APIDIAG_ENVIRONMENT_ID is not set", "APIDIAG_AI_REPORTS must be true or false"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not say %q: %v", want, err)
		}
	}
}

func TestLoadConfigRejectsShortToken(t *testing.T) {
	env := fullEnv()
	env["APIDIAG_ACCESS_TOKEN"] = "short"
	if _, err := LoadConfig(getenv(env)); err == nil || !strings.Contains(err.Error(), "at least") {
		t.Fatalf("a short token was accepted: %v", err)
	}
}

func TestConfigNeverPrintsSecrets(t *testing.T) {
	c, err := LoadConfig(getenv(fullEnv()))
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{fmt.Sprint(c), fmt.Sprintf("%v", c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c), c.LogValue().String()} {
		for _, secret := range []string{c.AccessToken, c.ControlToken, c.KafkaAPISecret, c.SchemaRegistryAPISecret} {
			if strings.Contains(out, secret) {
				t.Errorf("%q leaked in %q", secret, out)
			}
		}
	}
}
