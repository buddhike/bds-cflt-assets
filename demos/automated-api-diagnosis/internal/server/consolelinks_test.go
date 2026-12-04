package server

import (
	"net/url"
	"strings"
	"testing"
)

func resourcesConfig() Config {
	cfg := testConfig()
	cfg.DemoName = "automated-api-diagnosis-ab12cd"
	cfg.EnvironmentID = "env-x1y2z"
	cfg.KafkaClusterID = "lkc-q9w8e"
	cfg.AWSRegion = "us-east-1"
	cfg.AIReports = true
	cfg.FlinkComputePoolID = "lfcp-1a2b3"
	cfg.ResourceNames = map[string]string{}
	for _, k := range ResourceKeys() {
		cfg.ResourceNames[k] = "stmt-" + k
	}
	return cfg
}

func byKindAndName(rs []Resource) map[string]Resource {
	m := map[string]Resource{}
	for _, r := range rs {
		m[r.Kind+"/"+r.Name] = r
	}
	return m
}

func TestResourcesListWhatTheDemoMade(t *testing.T) {
	svc, _, _ := newService(t, resourcesConfig())
	got := byKindAndName(svc.Resources())
	for _, want := range []string{
		"environment/automated-api-diagnosis-ab12cd",
		"cluster/automated-api-diagnosis-ab12cd",
		"topic/gateway-logs",
		"schema-subject/gateway-logs-value",
		"topic/api_unhealthy_events",
		"topic/api_anomalies",
		"topic/api_anomaly_ai_reports",
		"flink-compute-pool/lfcp-1a2b3",
		"flink-statement/stmt-detect_anomalies",
		"flink-statement/stmt-create_anomalies",
		"flink-statement/stmt-ai_reports",
		"flink-statement/stmt-ai_agent",
		"flink-connection/stmt-bedrock_connection",
		"flink-artifact/stmt-emit_after_gap_artifact",
	} {
		if _, ok := got[want]; !ok {
			t.Errorf("no %s in %v", want, keys(got))
		}
	}
}

func anyVerifiedPattern() bool {
	for _, p := range ConsolePatterns() {
		if p.Verified {
			return true
		}
	}
	return false
}

// While no pattern is verified, no link says it is: the page must not claim what nobody checked.
func TestNoLinkIsVerifiedUntilAPatternIs(t *testing.T) {
	if anyVerifiedPattern() {
		t.Skip("a pattern has been verified; the per-link rule is TestEveryResourceLinkIsAnHTTPSLinkIntoTheConsole")
	}
	svc, _, _ := newService(t, resourcesConfig())
	for _, r := range svc.Resources() {
		if r.Verified {
			t.Errorf("%s %s says verified", r.Kind, r.Name)
		}
	}
}

func keys(m map[string]Resource) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// Every link is built here from identifiers the server holds. It is HTTPS, on the console's
// host, with the ids in the path and nothing from the browser.
func TestEveryResourceLinkIsAnHTTPSLinkIntoTheConsole(t *testing.T) {
	svc, _, _ := newService(t, resourcesConfig())
	for _, r := range svc.Resources() {
		u, err := url.Parse(r.URL)
		if err != nil || u.Scheme != "https" || u.Host != "confluent.cloud" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			t.Errorf("%s %s: %q", r.Kind, r.Name, r.URL)
		}
		if !strings.HasPrefix(u.Path, "/environments/env-x1y2z/") || strings.Contains(u.Path, "//") || strings.Contains(u.Path, "..") {
			t.Errorf("%s %s: path %q", r.Kind, r.Name, u.Path)
		}
		if r.Group == "" || r.Name == "" || r.Kind == "" || r.Description == "" {
			t.Errorf("an incomplete entry: %+v", r)
		}
		// A link is verified only as far as the pattern it comes from is (see ConsolePatterns).
		if r.Verified && !anyVerifiedPattern() {
			t.Errorf("%s %s says verified, and no pattern has been opened against a live console", r.Kind, r.Name)
		}
	}
}

// The patterns, spelt out, so a change to one is a change to this test and to the docs table.
func TestResourceLinkPatterns(t *testing.T) {
	svc, _, _ := newService(t, resourcesConfig())
	got := byKindAndName(svc.Resources())
	const base = "https://confluent.cloud/environments/env-x1y2z"
	for key, want := range map[string]string{
		"environment/automated-api-diagnosis-ab12cd":  base + "/clusters",
		"cluster/automated-api-diagnosis-ab12cd":      base + "/clusters/lkc-q9w8e",
		"topic/gateway-logs":                          base + "/clusters/lkc-q9w8e/topics/gateway-logs/overview",
		"topic/api_anomalies":                         base + "/clusters/lkc-q9w8e/topics/api_anomalies/overview",
		"schema-subject/gateway-logs-value":           base + "/clusters/lkc-q9w8e/topics/gateway-logs/overview",
		"flink-compute-pool/lfcp-1a2b3":               base + "/flink",
		"flink-statement/stmt-detect_anomalies":       base + "/flink",
		"flink-connection/stmt-bedrock_connection":    base + "/flink",
		"flink-artifact/stmt-emit_after_gap_artifact": base + "/flink",
	} {
		if got[key].URL != want {
			t.Errorf("%s links to %q, want %q", key, got[key].URL, want)
		}
	}
}

// A link that lands on a page above the thing itself must say so, so nobody looks for a
// statement on a page that lists pools.
func TestALinkThatIsNotADeepLinkSaysSo(t *testing.T) {
	svc, _, _ := newService(t, resourcesConfig())
	for _, r := range svc.Resources() {
		switch r.Kind {
		case "schema-subject", "flink-compute-pool", "flink-statement", "flink-connection", "flink-artifact":
			if !strings.Contains(r.Description, "not known") {
				t.Errorf("%s %s lands on a page above it and does not say so: %q", r.Kind, r.Name, r.Description)
			}
		}
	}
}

func TestTheAIObjectsAppearOnlyWithTheAgent(t *testing.T) {
	cfg := resourcesConfig()
	cfg.AIReports = false
	svc, _, _ := newService(t, cfg)
	for _, r := range svc.Resources() {
		for _, ai := range []string{KeyAIModel, KeyAIAgent, KeyAIReports, KeyEmitAfterGap, KeyBedrockConnection, KeyEmitAfterGapArtifact, AnomalyReportsTopic} {
			if strings.Contains(r.Name, ai) {
				t.Errorf("%s is listed although no agent was deployed", r.Name)
			}
		}
		if r.Group == "AI agent" {
			t.Errorf("the AI agent group is listed: %+v", r)
		}
	}
}

func TestWhatTheServerWasNotToldIsLeftOut(t *testing.T) {
	cfg := resourcesConfig()
	cfg.FlinkComputePoolID = ""
	cfg.ResourceNames = map[string]string{KeyDetectAnomalies: "only-this-one"}
	svc, _, _ := newService(t, cfg)
	got := svc.Resources()
	var statements int
	for _, r := range got {
		if r.Kind == "flink-compute-pool" {
			t.Error("a pool with no id is listed")
		}
		if r.Name == "" {
			t.Errorf("an entry with no name: %+v", r)
		}
		if r.Kind == "flink-statement" {
			statements++
		}
	}
	if statements != 1 {
		t.Errorf("%d statements listed, want only the one that was named", statements)
	}
	cfg.ResourceNames = nil
	svc2, _, _ := newService(t, cfg)
	if len(svc2.Resources()) == 0 {
		t.Error("the environment, cluster and topics need no names from Terraform")
	}
}

// An identifier goes into a path as one segment and nothing else. PathEscape would leave ".." as it
// is, so an id must match ^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$ or its link is left out.
func TestAnIdThatIsNotAnIdMakesNoLink(t *testing.T) {
	bad := []string{"", "..", ".", "env/../../evil", "env-1/..", "env?x=1", "env#x", "env 1", "-env", "_env", "env.1", "env%2e", "env\n1",
		"a/b", `a\b`, "éé", strings.Repeat("a", 65)}
	for _, id := range bad {
		cfg := resourcesConfig()
		cfg.EnvironmentID = id
		svc, _, _ := newService(t, cfg)
		for _, r := range svc.Resources() {
			if strings.Contains(r.URL, "/environments/") {
				t.Errorf("environment id %q made a link: %s %s %q", id, r.Kind, r.Name, r.URL)
			}
		}
		// Nothing that needs the environment is left, but the page does not fail.
		if len(svc.Resources()) != 0 {
			t.Errorf("environment id %q: %d resources, want none (every link needs it)", id, len(svc.Resources()))
		}
	}
	for _, id := range bad {
		cfg := resourcesConfig()
		cfg.KafkaClusterID = id
		svc, _, _ := newService(t, cfg)
		got := svc.Resources()
		for _, r := range got {
			if strings.Contains(r.URL, "/clusters/") && r.Kind != "environment" {
				t.Errorf("cluster id %q made a link: %s %s %q", id, r.Kind, r.Name, r.URL)
			}
			if r.Kind == "cluster" || r.Kind == "topic" || r.Kind == "schema-subject" {
				t.Errorf("cluster id %q left a %s in the page", id, r.Kind)
			}
		}
		// What does not need the cluster is still there: the environment and the Flink objects.
		kinds := map[string]bool{}
		for _, r := range got {
			kinds[r.Kind] = true
		}
		if !kinds["environment"] || !kinds["flink-statement"] {
			t.Errorf("cluster id %q took more than the cluster's own links with it: %v", id, kinds)
		}
	}
	for _, topic := range bad {
		cfg := resourcesConfig()
		cfg.Topic = topic
		svc, _, _ := newService(t, cfg)
		for _, r := range svc.Resources() {
			if r.Kind == "schema-subject" || strings.Contains(r.URL, "/topics//") || strings.Contains(r.URL, "/topics/..") || strings.Contains(r.URL, "%") {
				t.Errorf("topic %q made %s %s %q", topic, r.Kind, r.Name, r.URL)
			}
			if r.Kind == "topic" && r.Name == topic {
				t.Errorf("topic %q is listed", topic)
			}
		}
	}
}

func TestIdsOfTheRightShapeMakeLinks(t *testing.T) {
	for _, id := range []string{"env-x1y2z", "lkc-q9w8e", "a", "A_b-c", "0", strings.Repeat("a", 64)} {
		cfg := resourcesConfig()
		cfg.EnvironmentID = id
		svc, _, _ := newService(t, cfg)
		if len(svc.Resources()) == 0 {
			t.Errorf("environment id %q made nothing", id)
		}
	}
}

// A page with an id it cannot use says so once in the log, not on every visit.
func TestAnUnusableIdIsWarnedAboutOnce(t *testing.T) {
	cfg := resourcesConfig()
	cfg.EnvironmentID = "../evil"
	svc, _, _ := newService(t, cfg)
	logs := recordLogs(svc)
	for i := 0; i < 3; i++ {
		svc.Resources()
	}
	out := logs.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "Resources") {
		t.Fatalf("no warning:\n%s", out)
	}
	if n := strings.Count(out, "level=WARN"); n != 1 {
		t.Errorf("%d warnings for 3 visits, want 1:\n%s", n, out)
	}
	if strings.Contains(out, "../evil") {
		t.Errorf("the log repeats the bad id, which came from the environment: %s", out)
	}
}
