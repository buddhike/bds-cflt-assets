package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/go-sql-driver/mysql"

	"pims/internal/compose"
	"pims/internal/logging"
	"pims/internal/pipeline"
	"pims/internal/simstate"
)

// A DynamoDB AccessDenied names the role, the account and the table.
const accessDenied = "operation error DynamoDB: UpdateItem, https response error StatusCode: 400, RequestID: 0F, api error AccessDeniedException: " +
	"User: arn:aws:sts::123456789012:assumed-role/pims-abc123-task/9f is not authorized to perform: dynamodb:UpdateItem on resource: " +
	"arn:aws:dynamodb:us-east-1:123456789012:table/pims-abc123-state because no identity-based policy allows the dynamodb:UpdateItem action"

type deniedAPI struct{}

func (deniedAPI) GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return nil, errors.New(accessDenied)
}

func (deniedAPI) UpdateItem(context.Context, *dynamodb.UpdateItemInput, ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	return nil, errors.New(accessDenied)
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

var awsSecrets = []string{"arn:", "123456789012", "pims-abc123-state", "pims-abc123-task", "AccessDenied", "assumed-role", "RequestID", "identity-based policy"}

// The pipeline's errors reach the browser (the start and stop answers, the log panel) and
// Launchpad (the control hook's answer). AWS text must reach none of them: it goes to the process
// log, which only the account's owner reads.
func TestNoAWSErrorTextReachesAClientOrTheLogPanel(t *testing.T) {
	process := &lockedBuffer{}
	deps := fakeDeps(nil)
	svc, err := New(testConfig(t), slog.NewTextHandler(process, nil), func(l *slog.Logger) (pipeline.Deps, error) {
		deps.SimState = &simstate.Dynamo{API: deniedAPI{}, Table: "pims-abc123-state", Log: logging.ProcessOnly(l)}
		// A store the scenario can play on, so its start reaches the state table.
		deps.PrepareDB = func(context.Context, compose.MySQLSecrets) (pipeline.Database, error) {
			return pipeline.Database{Store: &scnStore{}, History: &countingSink{}, Closer: closer{}}, nil
		}
		return deps, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(svc.Handler(assets))
	t.Cleanup(func() { srv.Close(); svc.Close(5 * time.Second) })
	r := &rig{svc: svc, srv: srv, cfg: svc.cfg, tok: svc.cfg.AccessToken}
	svc.Start(context.Background())
	waitFor(t, "setup", func() bool { st := svc.State(); return st.Busy == "" && st.Steps[len(st.Steps)-1].Status == "done" })
	c := r.signedIn(t)

	checks := map[string]string{}
	res, body := do(t, c, "POST", srv.URL+"/api/scenario/start", `{"fail":true}`, post)
	checks["scenario start"] = body
	if res.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "not started") {
		t.Errorf("scenario start: %d %s, want 503 and a fixed sentence the page can show", res.StatusCode, body)
	}
	_, checks["scenario stop"] = do(t, c, "POST", srv.URL+"/api/scenario/stop", "", post)
	_, checks["scenario toggle"] = do(t, c, "POST", srv.URL+"/api/scenario/fail", `{"fail":true}`, post)
	_, checks["anomaly check"] = do(t, c, "POST", srv.URL+"/api/anomaly/check", "", post)
	res, body = do(t, c, "POST", srv.URL+"/api/simulation/start", `{"rate":2}`, post)
	checks["start"] = body
	if res.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "not started") {
		t.Errorf("start: %d %s, want 503 and a fixed sentence the page can show", res.StatusCode, body)
	}
	_, checks["stop"] = do(t, c, "POST", srv.URL+"/api/simulation/stop", "", post)
	res, checks["control stop"] = control(t, r, r.cfg.ControlToken, stopped)
	if res.StatusCode != http.StatusInternalServerError {
		t.Errorf("control stop: %d %s, want 500", res.StatusCode, checks["control stop"])
	}
	res, checks["init"] = do(t, c, "POST", srv.URL+"/api/init", "", post)
	if res.StatusCode != http.StatusServiceUnavailable || !strings.Contains(checks["init"], "not loaded") {
		t.Errorf("init: %d %s, want 503 and a fixed sentence the page can show", res.StatusCode, checks["init"])
	}
	_, checks["state"] = do(t, c, "GET", srv.URL+"/api/state", "", nil)

	for name, text := range checks {
		for _, secret := range awsSecrets {
			if strings.Contains(text, secret) {
				t.Errorf("%s: the answer carries %q: %s", name, secret, text)
			}
		}
	}
	// The log panel shows every record to every approved user, so it is checked as they see it.
	st := svc.State()
	panel := st.LastError
	for _, e := range st.Logs {
		panel += "\n" + e.Message + " " + e.Attrs
	}
	for _, secret := range awsSecrets {
		if strings.Contains(panel, secret) {
			t.Errorf("the log panel carries %q:\n%s", secret, panel)
		}
	}
	// The cause is not thrown away: the process log has it, for whoever runs the account.
	if got := process.String(); !strings.Contains(got, "arn:aws:dynamodb:us-east-1:123456789012:table/pims-abc123-state") {
		t.Errorf("the process log lost the cause:\n%s", got)
	}
}

// A database error can quote what it was given (a host, a user, a value). The tables are read before
// the history's first claim, and that error must reach the log panel as a number only.
func TestADatabaseErrorBeforeTheLoadReachesThePanelAsANumberOnly(t *testing.T) {
	const quoted = "Access denied for user 'root'@'10.0.0.5' (using password: YES) for patient Jane Quotedname"
	process := &lockedBuffer{}
	sink := &countingSink{earliestErr: fmt.Errorf("read the earliest appointment: %w", &mysql.MySQLError{Number: 1045, Message: quoted})}
	deps := fakeDeps(nil)
	svc, err := New(testConfig(t), slog.NewTextHandler(process, nil), func(l *slog.Logger) (pipeline.Deps, error) {
		deps.SimState = simstate.NewMemory()
		deps.PrivateLog = logging.ProcessOnly(l)
		deps.PrepareDB = func(context.Context, compose.MySQLSecrets) (pipeline.Database, error) {
			return pipeline.Database{Store: nopStore{}, History: sink, Closer: closer{}}, nil
		}
		return deps, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(svc.Handler(assets))
	t.Cleanup(func() { srv.Close(); svc.Close(5 * time.Second) })
	r := &rig{svc: svc, srv: srv, cfg: svc.cfg, tok: svc.cfg.AccessToken}
	svc.Start(context.Background())
	waitFor(t, "setup", func() bool { st := svc.State(); return st.Busy == "" && st.Steps[len(st.Steps)-1].Status == "done" })
	c := r.signedIn(t)

	res, body := do(t, c, "POST", srv.URL+"/api/init", "", post)
	if res.StatusCode != http.StatusServiceUnavailable || strings.Contains(body, "Quotedname") || strings.Contains(body, "10.0.0.5") {
		t.Errorf("init: %d %s, want 503 and a fixed sentence", res.StatusCode, body)
	}
	st := svc.State()
	panel := st.LastError
	for _, e := range st.Logs {
		panel += "\n" + e.Message + " " + e.Attrs
	}
	for _, secret := range []string{"Quotedname", "10.0.0.5", "Access denied", "password"} {
		if strings.Contains(panel, secret) {
			t.Errorf("the log panel carries %q:\n%s", secret, panel)
		}
	}
	if !strings.Contains(panel, "Could not read the tables") || !strings.Contains(panel, "1045") {
		t.Errorf("the log panel lost the step or the error number:\n%s", panel)
	}
	if got := process.String(); !strings.Contains(got, "Quotedname") {
		t.Errorf("the process log lost the cause:\n%s", got)
	}
}
