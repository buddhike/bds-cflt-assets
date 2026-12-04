package api_test

import (
	"encoding/json"
	"strings"
	"testing"

	"launchpad/internal/runs"
	"launchpad/internal/testenv"
)

const (
	legacyToken = "legacy-access-token-0123456789"
	legacyURL   = "https://legacy.example/?access=" + legacyToken
)

// shapes deploys three instances of the plain demo: a legacy one that is running, a signed one that is running, and
// one whose launch failed with an error. It returns each instance's id.
func (a *app) shapes() (legacy, signed, failed string) {
	a.t.Helper()
	l := a.deployed("default", runs.Running, legacyURL, nil)
	s := a.deployed("abc123", runs.Running, "https://signed.example/", &runs.ApplyResult{SignedLinks: true})
	f := a.deployed("fed456", runs.LaunchFailed, "", nil)
	run, _ := runs.GetRaw(ctx, a.Services, f)
	if ok, err := runs.Finish(ctx, a.Services, f, run.RunID, runs.LaunchFailed, runs.Outcome{Error: "terraform apply failed: arn:aws:iam::123456789012:role/x"}); !ok || err != nil {
		a.t.Fatal(ok, err)
	}
	return l.Instance, s.Instance, f.Instance
}

// states is every instance state in a response, wherever it is: the demo's state, and each of its instances.
func states(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	var out []map[string]any
	collect := func(demo map[string]any) {
		if st, ok := demo["state"].(map[string]any); ok {
			out = append(out, st)
		}
		for _, inst := range demo["instances"].([]any) {
			out = append(out, inst.(map[string]any))
		}
	}
	if list, ok := body["demos"].([]any); ok {
		for _, d := range list {
			if d.(map[string]any)["id"] == "plain" {
				collect(d.(map[string]any))
			}
		}
	} else {
		collect(body)
	}
	return out
}

func TestAMemberSeesNeitherTheErrorNorTheLauncherNorTheAddressOfALegacyInstance(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	member := a.userToken(ana)
	legacy, signed, failed := a.shapes()

	paths := []string{
		"/demos", "/demos/plain", "/demos/plain/instances/" + legacy, "/demos/plain/instances/" + signed, "/demos/plain/instances/" + failed,
	}
	for _, path := range paths {
		r := a.call("GET", path, nil, member)
		if r.Status != 200 {
			t.Fatalf("%s: %d %v", path, r.Status, r.body)
		}
		all := states(t, r.body)
		if len(all) == 0 {
			t.Fatalf("%s: no state in %v", path, r.body)
		}
		for _, st := range all {
			if st["error"] != "" || st["launchedBy"] != "" {
				t.Errorf("%s: a member sees error %q and launchedBy %q in %v", path, st["error"], st["launchedBy"], st["instance"])
			}
			switch st["instance"] {
			case legacy:
				if st["url"] != "" {
					t.Errorf("%s: a member is given the legacy address %q", path, st["url"])
				}
			case signed:
				if st["url"] != "https://signed.example/" {
					t.Errorf("%s: the signed instance's address is %q", path, st["url"])
				}
			}
			// What a member needs to show and open the row is all there.
			if st["status"] == nil || st["instance"] == nil || st["ref"] == nil || st["label"] == nil || st["updatedAt"] == nil || st["createdAt"] == nil {
				t.Errorf("%s: the state lacks a field a member needs: %v", path, st)
			}
		}
		encoded, _ := json.Marshal(r.body)
		for _, secret := range []string{legacyToken, "123456789012", testenv.OwnerEmail} {
			if strings.Contains(string(encoded), secret) {
				t.Errorf("%s: a member's response holds %q", path, secret)
			}
		}
	}
	// A member still opens the legacy instance through /open, which keeps its old link working.
	if r, headers := a.open("/demos/plain/instances/"+legacy+"/open", member); r.Status != 303 || headers["location"] != legacyURL {
		t.Fatalf("open: %d %q", r.Status, headers["location"])
	}
	_ = admin
}

func TestTheAdminsResponsesAreUnchanged(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	legacy, signed, failed := a.shapes()
	for _, path := range []string{"/demos", "/demos/plain", "/demos/plain/instances/" + legacy, "/demos/plain/instances/" + signed, "/demos/plain/instances/" + failed} {
		r := a.call("GET", path, nil, admin)
		for _, st := range states(t, r.body) {
			switch st["instance"] {
			case legacy:
				if st["url"] != legacyURL || st["launchedBy"] != testenv.OwnerEmail {
					t.Errorf("%s: legacy %v", path, st)
				}
			case signed:
				if st["url"] != "https://signed.example/" || st["launchedBy"] != testenv.OwnerEmail {
					t.Errorf("%s: signed %v", path, st)
				}
			case failed:
				if !strings.Contains(st["error"].(string), "terraform apply failed") || st["launchedBy"] != testenv.OwnerEmail {
					t.Errorf("%s: failed %v", path, st)
				}
			}
		}
	}
}

func TestTheActionAnswersOfTheAdminKeepTheirFields(t *testing.T) {
	a := newApp(t)
	admin := a.token()
	r := a.call("POST", "/demos/plain/launch", nil, admin)
	st, _ := r.body["state"].(map[string]any)
	if r.Status != 200 || st["launchedBy"] != testenv.OwnerEmail || st["error"] != "" || st["status"] != "launching" {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	r = a.call("POST", "/demos/plain/instances", map[string]string{"label": "second"}, admin)
	if r.Status != 200 {
		t.Fatalf("%d %v", r.Status, r.body)
	}
	for _, inst := range r.body["instances"].([]any) {
		if inst.(map[string]any)["launchedBy"] != testenv.OwnerEmail {
			t.Fatalf("an instance in an action answer lost its launcher: %v", inst)
		}
	}
}
