package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"pims/internal/terraform"
)

var linkOutputs = terraform.Outputs{
	EnvironmentID: "env-abc12", KafkaClusterID: "lkc-xyz34", SchemaRegistryClusterID: "lsrc-q9w8e",
	Topics: []string{"appointments", "patients", "practices", "visits"},
}

func TestConsoleLinksHaveTheShapeEachPatternPromises(t *testing.T) {
	const base = "https://confluent.cloud/environments/env-abc12/clusters"
	byKind := map[string][]Resource{}
	for _, r := range consoleLinks(linkOutputs, nil) {
		byKind[r.Kind] = append(byKind[r.Kind], r)
		u, err := url.Parse(r.URL)
		if err != nil || u.Scheme != "https" || u.Host != "confluent.cloud" || u.RawQuery != "" || u.Fragment != "" {
			t.Errorf("%s: URL %q is not a plain https link into confluent.cloud", r.Name, r.URL)
		}
		if r.Group == "" || r.Name == "" || r.Description == "" || r.Kind == "" {
			t.Errorf("incomplete resource: %+v", r)
		}
	}
	want := map[string]string{
		"environment":     base,
		"kafka-cluster":   base + "/lkc-xyz34",
		"schema-registry": base,
	}
	for kind, url := range want {
		if got := byKind[kind]; len(got) != 1 || got[0].URL != url {
			t.Errorf("%s: %+v, want exactly one linking to %s", kind, got, url)
		}
	}
	for _, topic := range linkOutputs.Topics {
		var topics, flows int
		for _, r := range byKind["topic"] {
			if r.Name == topic && r.URL == base+"/lkc-xyz34/topics/"+topic+"/overview" {
				topics++
			}
		}
		for _, r := range byKind["tableflow"] {
			if r.Name == topic && r.URL == base+"/lkc-xyz34/topics/"+topic+"/overview" {
				flows++
			}
		}
		if topics != 1 || flows != 1 {
			t.Errorf("%s: %d topic links and %d Tableflow links, want one each", topic, topics, flows)
		}
	}
}

// Nobody has opened these against a live console yet. This test is the reminder: when one is
// confirmed, flip its flag in consolelinks.go and change this test with the table in
// docs/specs/launchpad.md.
func TestNoConsolePatternIsVerifiedYet(t *testing.T) {
	for _, r := range consoleLinks(linkOutputs, nil) {
		if r.Verified {
			t.Errorf("%s is marked verified: record when it was opened against a live console in docs/specs/launchpad.md, then update this test", r.Name)
		}
	}
}

func TestALinkWithNoDirectPageSaysWhichPageItOpens(t *testing.T) {
	for _, r := range consoleLinks(linkOutputs, nil) {
		if r.Kind != "tableflow" && r.Kind != "schema-registry" {
			continue
		}
		// Short, because the Resources page cuts a description at one line.
		if !strings.Contains(r.Description, "No direct link") || !strings.Contains(r.Description, "opens the") || len(r.Description) > 48 {
			t.Errorf("%s: %q must say, briefly, that no direct link is known and which page it opens", r.Name, r.Description)
		}
	}
}

// An id goes into a path. PathEscape leaves ".." alone, so an id is checked against what a
// Confluent id looks like, and a link built from one that is not is left out, with a warning.
func TestAnIdThatIsNotAPlainNameMakesNoLink(t *testing.T) {
	bad := []string{"..", ".", "", "a/b", "a b", "env/../x?y", "lkc#1", "-lkc", "_lkc", "a%2Fb", "a\nb", "é", strings.Repeat("a", 65), "a.b"}
	good := []string{"env-abc12", "lkc-xyz34", "patients", "a", "A_b-9", strings.Repeat("a", 64)}
	for _, id := range good {
		if !plainID.MatchString(id) {
			t.Errorf("%q is a plain id and was refused", id)
		}
	}
	for _, id := range bad {
		if plainID.MatchString(id) {
			t.Errorf("%q is not a plain id and was accepted", id)
		}
	}

	// Each id, bad, takes out what is built from it and nothing else, and says so.
	count := func(o terraform.Outputs) (rows []Resource, warned string) {
		var logged bytes.Buffer
		rows = consoleLinks(o, slog.New(slog.NewTextHandler(&logged, nil)))
		return rows, logged.String()
	}
	for _, id := range bad {
		rows, warned := count(terraform.Outputs{EnvironmentID: id, KafkaClusterID: "lkc-1", Topics: []string{"patients"}})
		if len(rows) != 0 || !strings.Contains(warned, "level=WARN") {
			t.Errorf("environment %q: %d links, log %q, want none and a warning", id, len(rows), warned)
		}
		rows, warned = count(terraform.Outputs{EnvironmentID: "env-1", KafkaClusterID: id, Topics: []string{"patients"}})
		if len(rows) != 1 || rows[0].Kind != "environment" || !strings.Contains(warned, "level=WARN") {
			t.Errorf("cluster %q: %+v, log %q, want only the environment and a warning", id, rows, warned)
		}
		rows, warned = count(terraform.Outputs{EnvironmentID: "env-1", KafkaClusterID: "lkc-1", Topics: []string{"patients", id}})
		var topics int
		for _, r := range rows {
			if r.Kind == "topic" || r.Kind == "tableflow" {
				topics++
				if r.Name != "patients" {
					t.Errorf("topic %q: a link for %q survived", id, r.Name)
				}
			}
		}
		if topics != 2 || !strings.Contains(warned, "level=WARN") {
			t.Errorf("topic %q: %d topic links, log %q, want the good topic's two and a warning", id, topics, warned)
		}
	}
	// No link, bad id or not, ever has a path that climbs.
	for _, id := range bad {
		for _, r := range consoleLinks(terraform.Outputs{EnvironmentID: "env-1", KafkaClusterID: "lkc-1", Topics: []string{id}}, nil) {
			if u, err := url.Parse(r.URL); err != nil || strings.Contains(u.EscapedPath(), "..") || u.Host != "confluent.cloud" {
				t.Errorf("%q made %q", id, r.URL)
			}
		}
	}
}

func TestTheWarningNamesTheKindOfIdAndNotItsValue(t *testing.T) {
	// The activity log shows a warning to everyone: it says which id was wrong, not what was in it.
	var logged bytes.Buffer
	consoleLinks(terraform.Outputs{EnvironmentID: "env-1", KafkaClusterID: "../../secret?x"}, slog.New(slog.NewTextHandler(&logged, nil)))
	if strings.Contains(logged.String(), "secret") || !strings.Contains(logged.String(), "cluster") {
		t.Errorf("log: %q", logged.String())
	}
}

func TestConsoleLinksNeedTheIdsTheyAreMadeFrom(t *testing.T) {
	if got := consoleLinks(terraform.Outputs{}, nil); got == nil || len(got) != 0 {
		t.Errorf("no ids: %v, want an empty list, not null", got)
	}
	onlyEnv := consoleLinks(terraform.Outputs{EnvironmentID: "env-1"}, nil)
	if len(onlyEnv) != 1 || onlyEnv[0].Kind != "environment" {
		t.Errorf("an environment only: %+v", onlyEnv)
	}
	if got, _ := json.Marshal(consoleLinks(terraform.Outputs{}, nil)); string(got) != "[]" {
		t.Errorf("JSON = %s", got)
	}
}

func TestResourcesAreBehindTheGateAndTheirJSONShapeIsWhatTheUIReads(t *testing.T) {
	r := newRig(t, nil)
	if res, _ := do(t, r.client(), "GET", r.srv.URL+"/api/resources", "", nil); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("without the cookie: %d", res.StatusCode)
	}
	c := r.signedIn(t)
	res, body := do(t, c, "GET", r.srv.URL+"/api/resources", "", nil)
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(body), &rows); err != nil || len(rows) == 0 {
		t.Fatalf("%v: %s", err, body)
	}
	for _, row := range rows {
		for _, k := range []string{"group", "name", "kind", "url", "description"} {
			if s, _ := row[k].(string); s == "" {
				t.Errorf("%v has no %s", row, k)
			}
		}
		if v, ok := row["verified"].(bool); !ok || v {
			t.Errorf("%v: verified must be present, and false until a person has opened it", row)
		}
		if len(row) != 6 {
			t.Errorf("%v has %d fields: api.ts reads exactly group, name, kind, url, description and verified", row, len(row))
		}
	}
}
