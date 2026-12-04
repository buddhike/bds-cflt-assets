package server

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"
)

func newLinksSvc(env, lkc string) *Service {
	return New(Options{DemoName: "lightning-inventory-3f9a1c", Region: "us-east-1", Topic: "inventory_positions", Namespace: "ns",
		AccessToken: access, WorkerToken: wtok, EnvironmentID: env, KafkaClusterID: lkc,
		Now: func() time.Time { return time.Unix(1_000_000, 0) }})
}

// The patterns, spelled out. Confluent does not document them, so a change here is a change to a
// link nobody has opened: it must be made on purpose, and docs/specs/launchpad.md ("Console links")
// lists the same ones.
func TestTheConsoleLinksAreTheKnownPatterns(t *testing.T) {
	rs := newLinksSvc("env-abc12", "lkc-xyz98").Resources()
	want := []struct{ kind, url string }{
		{"environment", "https://confluent.cloud/environments/env-abc12/clusters"},
		{"kafka_cluster", "https://confluent.cloud/environments/env-abc12/clusters/lkc-xyz98"},
		{"topic", "https://confluent.cloud/environments/env-abc12/clusters/lkc-xyz98/topics/inventory_positions/overview"},
		// No pattern of their own: the nearest page, which is the topic's.
		{"schema_subject", "https://confluent.cloud/environments/env-abc12/clusters/lkc-xyz98/topics/inventory_positions/overview"},
		{"lightning_table", "https://confluent.cloud/environments/env-abc12/clusters/lkc-xyz98/topics/inventory_positions/overview"},
	}
	if len(rs) != len(want) {
		t.Fatalf("%d resources, want %d: %+v", len(rs), len(want), rs)
	}
	for i, w := range want {
		r := rs[i]
		if r.Kind != w.kind || r.URL != w.url {
			t.Errorf("%d: %s %s, want %s %s", i, r.Kind, r.URL, w.kind, w.url)
		}
		if r.Group == "" || r.Name == "" || r.Description == "" {
			t.Errorf("%s: group, name and description are all shown: %+v", r.Kind, r)
		}
	}
	// A kind with no pattern of its own says so, and names what it opens instead.
	for _, i := range []int{3, 4} {
		if !strings.Contains(rs[i].Description, "does not document") || !strings.Contains(rs[i].Description, "Opens the topic") {
			t.Errorf("%s does not say that it opens the nearest page: %q", rs[i].Kind, rs[i].Description)
		}
	}
}

// Nothing has been opened against a live console from here, so every link is unverified. Flip a
// constant in consolelinks.go, and this test, only after opening that pattern once.
func TestNoConsoleLinkIsVerifiedUntilSomeoneOpensIt(t *testing.T) {
	for _, r := range newLinksSvc("env-1", "lkc-1").Resources() {
		if r.Verified {
			t.Errorf("%s is marked verified: record the date it was opened in docs/specs/launchpad.md first", r.Kind)
		}
	}
}

// Every link is HTTPS on the console's host and nothing else. An id that is not an id (a dot
// segment, a slash, a query) makes no link at all, rather than a link that goes somewhere else.
func TestConsoleLinksStayOnTheConsole(t *testing.T) {
	for _, ids := range [][2]string{{"env/../x", "lkc-1"}, {"env-1", "lkc?x=1#y"}, {"..", "lkc-1"}, {"env-1", ".."}, {"env 1", "lkc-1"}, {"env-1", "lkc%2e"}, {"e\u202e", "lkc-1"}, {"env-1", "l\x00"}, {"-env", "lkc-1"}, {"env-1", strings.Repeat("a", 65)}} {
		if rs := newLinksSvc(ids[0], ids[1]).Resources(); len(rs) != 0 {
			t.Errorf("%q made %d links: %+v", ids, len(rs), rs)
		}
	}
	for _, r := range newLinksSvc("env-12ab3", "lkc-9z8y7").Resources() {
		u, err := url.Parse(r.URL)
		if err != nil || u.Scheme != "https" || u.Host != "confluent.cloud" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Contains(u.EscapedPath(), "..") {
			t.Errorf("%s: %v", r.URL, err)
		}
	}
}

func TestWithoutTheIDsThereAreNoResources(t *testing.T) {
	for _, s := range []*Service{newLinksSvc("", "lkc-1"), newLinksSvc("env-1", "")} {
		if rs := s.Resources(); rs == nil || len(rs) != 0 {
			t.Errorf("%+v", rs)
		}
	}
	// An empty list is a JSON array, not null.
	h := newHandler(t, newLinksSvc("", ""))
	if rec := do(h, "GET", "/api/resources", cookieHdr(), ""); rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("%d %q", rec.Code, rec.Body.String())
	}
}

// The endpoint is behind the gate and answers the shape the page reads.
func TestTheResourcesEndpoint(t *testing.T) {
	h := newHandler(t, newLinksSvc("env-1", "lkc-1"))
	if rec := do(h, "GET", "/api/resources", nil, ""); rec.Code != 401 {
		t.Fatalf("without the cookie: %d", rec.Code)
	}
	rec := do(h, "GET", "/api/resources", cookieHdr(), "")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	var got []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got) != 5 {
		t.Fatalf("%v %s", err, rec.Body.String())
	}
	for _, r := range got {
		for _, field := range []string{"group", "name", "kind", "url", "description", "verified"} {
			if _, ok := r[field]; !ok {
				t.Errorf("%v has no %s", r, field)
			}
		}
		if len(r) != 6 {
			t.Errorf("%v: the endpoint says more than the page needs", r)
		}
	}
	// A POST is not a read.
	if rec := do(h, "POST", "/api/resources", map[string]string{"Cookie": CookieName + "=" + cookieValue(access), CSRFHeader: "1"}, ""); rec.Code == 200 {
		t.Error("POST /api/resources answered 200")
	}
	// What the endpoint holds is links and names, never a key or a token.
	for _, secret := range []string{access, wtok} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Error("a token is in the resources")
		}
	}
}
