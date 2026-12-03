package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"pims/internal/compose"
	"pims/internal/console"
	"pims/internal/pipeline"
)

// fakeConsole answers every call at once and records what it was asked. A
// non-nil err fails the calls that can fail.
type fakeConsole struct {
	mu    sync.Mutex
	calls []string
	err   error
	// wait, if set, holds a call until its context ends, as a stalled database does.
	wait bool
	// deadline is the deadline the last call's context had.
	deadline time.Time
}

func (f *fakeConsole) record(ctx context.Context, format string, a ...any) error {
	f.mu.Lock()
	f.calls = append(f.calls, fmt.Sprintf(format, a...))
	f.deadline, _ = ctx.Deadline()
	wait, err := f.wait, f.err
	f.mu.Unlock()
	if wait {
		<-ctx.Done()
		return ctx.Err()
	}
	return err
}

func (f *fakeConsole) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return ""
	}
	return f.calls[len(f.calls)-1]
}

func (f *fakeConsole) FakePatient() console.PatientInput {
	_ = f.record(context.Background(), "fake patient")
	return console.PatientInput{FirstName: "Fakey", LastName: "McFake", Sex: "X"}
}

func (f *fakeConsole) CreatePatient(ctx context.Context, in console.PatientInput) (console.Patient, error) {
	if err := f.record(ctx, "create patient %s", in.FirstName); err != nil {
		return console.Patient{}, err
	}
	return console.Patient{ID: 7, MRN: "MC000000007", PatientInput: in}, nil
}

func (f *fakeConsole) FindPatient(ctx context.Context, mrn string) (console.Patient, error) {
	if err := f.record(ctx, "find %s", mrn); err != nil {
		return console.Patient{}, err
	}
	return console.Patient{ID: 7, MRN: mrn}, nil
}

func (f *fakeConsole) UpdatePatient(ctx context.Context, mrn string, in console.PatientInput) (console.Patient, error) {
	if err := f.record(ctx, "update patient %s %s", mrn, in.LastName); err != nil {
		return console.Patient{}, err
	}
	return console.Patient{ID: 7, MRN: mrn, PatientInput: in}, nil
}

func (f *fakeConsole) FakeAppointment(ctx context.Context, mrn string) (console.AppointmentInput, error) {
	if err := f.record(ctx, "fake appointment %s", mrn); err != nil {
		return console.AppointmentInput{}, err
	}
	return console.AppointmentInput{Provider: "Dr Test", DurationMinutes: 15}, nil
}

func (f *fakeConsole) Appointments(ctx context.Context, mrn string) ([]console.Appointment, error) {
	if err := f.record(ctx, "appointments %s", mrn); err != nil {
		return nil, err
	}
	return []console.Appointment{{ID: 3, PatientID: 7, Status: "SCHEDULED"}}, nil
}

func (f *fakeConsole) CreateAppointment(ctx context.Context, mrn string, in console.AppointmentInput) (console.Appointment, error) {
	if err := f.record(ctx, "book %s %s", mrn, in.Provider); err != nil {
		return console.Appointment{}, err
	}
	return console.Appointment{ID: 9, PatientID: 7, Provider: in.Provider, Status: "SCHEDULED"}, nil
}

func (f *fakeConsole) UpdateAppointment(ctx context.Context, id int64, in console.AppointmentInput) (console.Appointment, error) {
	if err := f.record(ctx, "update appointment %d %s", id, in.Reason); err != nil {
		return console.Appointment{}, err
	}
	return console.Appointment{ID: id, PatientID: 7, Reason: in.Reason, Status: "SCHEDULED"}, nil
}

// consoleRig is a signed-in client of a service whose database is a fakeConsole.
func consoleRig(t *testing.T, fake *fakeConsole) (*rig, *http.Client) {
	t.Helper()
	deps := fakeDeps(nil)
	deps.PrepareDB = func(context.Context, compose.MySQLSecrets) (pipeline.Database, error) {
		return pipeline.Database{Store: nopStore{}, Console: fake, Closer: closer{}}, nil
	}
	r := newRigWith(t, deps)
	r.svc.Start(context.Background())
	waitFor(t, "the schema step", func() bool {
		for _, s := range r.svc.State().Steps {
			if s.ID == pipeline.StepSchema {
				return s.Status == pipeline.StatusDone
			}
		}
		return false
	})
	return r, r.signedIn(t)
}

type call struct {
	method, path, body string
	wantStatus         int
	wantCall           string // what the console should have been asked
	wantBody           string // a fragment of the answer
}

func TestConsoleRoutesReachTheBackend(t *testing.T) {
	fake := &fakeConsole{}
	r, c := consoleRig(t, fake)
	calls := []call{
		{"GET", "/api/console/fake/patient", "", 200, "fake patient", `"firstName":"Fakey"`},
		{"POST", "/api/console/patients", `{"firstName":"Ada","lastName":"Lovelace"}`, 201, "create patient Ada", `"mrn":"MC000000007"`},
		{"GET", "/api/console/patients/mc000000007", "", 200, "find mc000000007", `"id":7`},
		{"PUT", "/api/console/patients/MC000000007", `{"lastName":"King"}`, 200, "update patient MC000000007 King", `"lastName":"King"`},
		{"GET", "/api/console/patients/MC000000007/appointments", "", 200, "appointments MC000000007", `"id":3`},
		{"GET", "/api/console/patients/MC000000007/fake-appointment", "", 200, "fake appointment MC000000007", `"provider":"Dr Test"`},
		{"POST", "/api/console/patients/MC000000007/appointments", `{"provider":"Dr Test"}`, 201, "book MC000000007 Dr Test", `"id":9`},
		{"PUT", "/api/console/appointments/9", `{"reason":"Follow-up"}`, 200, "update appointment 9 Follow-up", `"reason":"Follow-up"`},
	}
	for _, tt := range calls {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			res, body := do(t, c, tt.method, r.srv.URL+tt.path, tt.body, post)
			if res.StatusCode != tt.wantStatus {
				t.Fatalf("status %d, want %d: %s", res.StatusCode, tt.wantStatus, body)
			}
			if got := fake.last(); got != tt.wantCall {
				t.Errorf("the console was asked %q, want %q", got, tt.wantCall)
			}
			if !strings.Contains(body, tt.wantBody) {
				t.Errorf("answer %s lacks %s", body, tt.wantBody)
			}
			if ct := res.Header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q", ct)
			}
		})
	}
}

// problemLines counts what the UI shows as warnings and errors.
func problemLines(r *rig) (n int) {
	for _, e := range r.svc.State().Logs {
		if e.Level == "WARN" || e.Level == "ERROR" {
			n++
		}
	}
	return n
}

func TestConsoleErrorsMapToStatuses(t *testing.T) {
	fake := &fakeConsole{}
	r, c := consoleRig(t, fake)
	before := problemLines(r)
	tests := []struct {
		err  error
		want int
	}{
		{fmt.Errorf("%w: sex must be F, M or X", console.ErrInvalid), http.StatusBadRequest},
		{fmt.Errorf("%w: no patient has MRN X", console.ErrNotFound), http.StatusNotFound},
		{fmt.Errorf("%w: already booked", console.ErrConflict), http.StatusConflict},
		{pipeline.ErrNotReady, http.StatusConflict},
		{pipeline.ErrClosed, http.StatusServiceUnavailable},
	}
	for _, tt := range tests {
		fake.err = tt.err
		res, body := do(t, c, "GET", r.srv.URL+"/api/console/patients/MC000000007", "", nil)
		var out struct{ Error string }
		if err := json.Unmarshal([]byte(body), &out); err != nil || res.StatusCode != tt.want || out.Error != tt.err.Error() {
			t.Errorf("%v: status %d, body %s; want %d and the error's own text", tt.err, res.StatusCode, body, tt.want)
		}
	}
	// A person's mistake is not a warning or an error: the UI counts those.
	if after := problemLines(r); after != before {
		t.Errorf("%d warning or error lines were logged for requests that were the person's to fix", after-before)
	}
}

func TestConsoleSaysWhenTheDatabaseIsBusy(t *testing.T) {
	driver := func(n uint16) error {
		return fmt.Errorf("update appointment: %w", &mysql.MySQLError{Number: n, Message: "Deadlock found when trying to get lock; try restarting transaction on `pims`.`appointments`"})
	}
	fake := &fakeConsole{}
	r, c := consoleRig(t, fake)
	for name, err := range map[string]error{
		"a lock wait timeout":        driver(mysqlLockWaitTimeout),
		"a deadlock":                 driver(mysqlDeadlock),
		"the console's own deadline": fmt.Errorf("check the provider's time: %w", context.DeadlineExceeded),
	} {
		fake.err = err
		res, body := do(t, c, "PUT", r.srv.URL+"/api/console/appointments/9", `{"reason":"x"}`, post)
		var out struct{ Error string }
		if e := json.Unmarshal([]byte(body), &out); e != nil || res.StatusCode != http.StatusServiceUnavailable || out.Error != "the database is busy; try again" {
			t.Errorf("%s: status %d, body %s; want 503 and a retry hint", name, res.StatusCode, body)
		}
	}
	// It is worth noticing, but it is not a failure of the console: a warning, not an error.
	var warned, errored bool
	for _, e := range r.svc.State().Logs {
		warned = warned || (e.Level == "WARN" && e.Message == "Console request timed out or was blocked")
		errored = errored || e.Level == "ERROR"
	}
	if !warned || errored {
		t.Errorf("warned = %v, errored = %v; want a warning and no error", warned, errored)
	}
}

// What the database says can name tables and keys, or repeat what was typed: the
// client learns only that it failed, and the log gets the error's number and a
// fixed name, not its message.
func TestConsoleDatabaseErrorsStayOutOfTheAnswerAndTheLog(t *testing.T) {
	driver := &mysql.MySQLError{Number: 1366, SQLState: [5]byte{'2', '2', '0', '0', '7'},
		Message: "Incorrect string value 'Lovelace-Secret' for column `pims`.`patients`.`last_name` at row 1"}
	fake := &fakeConsole{err: fmt.Errorf("insert patient: %w", driver)}
	r, c := consoleRig(t, fake)

	res, body := do(t, c, "POST", r.srv.URL+"/api/console/patients", `{"firstName":"Ada"}`, post)
	if res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", res.StatusCode)
	}
	if want := `{"error":"the request could not be completed; the activity log has the details"}`; strings.TrimSpace(body) != want {
		t.Errorf("body = %s, want exactly %s", body, want)
	}
	var logged bool
	for _, e := range r.svc.State().Logs {
		if strings.Contains(e.Message+e.Attrs, "Lovelace-Secret") || strings.Contains(e.Attrs, "last_name") || strings.Contains(e.Attrs, "`pims`") {
			t.Errorf("a log line repeats what the database said: %+v", e)
		}
		if e.Message == "Console request failed" && e.Level == "ERROR" &&
			strings.Contains(e.Attrs, "1366") && strings.Contains(e.Attrs, "incorrect value") && strings.Contains(e.Attrs, "insert patient") {
			logged = true
		}
	}
	if !logged {
		t.Error("the failure did not reach the activity log with its number, name and step")
	}
}

// A person who closes the tab while a call is running has not hit a failure.
func TestConsoleDoesNotLogAnErrorForAClosedTab(t *testing.T) {
	fake := &fakeConsole{wait: true}
	r, _ := consoleRig(t, fake)
	before := problemLines(r)

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", "/api/console/patients/MC000000007", nil).WithContext(ctx)
	req.SetPathValue("mrn", "MC000000007")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { r.svc.handleFindPatient(rec, req); close(done) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done
	if after := problemLines(r); after != before {
		t.Errorf("%d warning or error lines were logged for a request the client abandoned", after-before)
	}
}

func TestConsoleCallsHaveADeadline(t *testing.T) {
	fake := &fakeConsole{}
	r, c := consoleRig(t, fake)
	start := time.Now()
	do(t, c, "GET", r.srv.URL+"/api/console/patients/MC000000007", "", nil)
	fake.mu.Lock()
	d := fake.deadline
	fake.mu.Unlock()
	if d.IsZero() || d.After(start.Add(consoleTimeout+time.Second)) || d.Before(start.Add(consoleTimeout-5*time.Second)) {
		t.Errorf("the call's deadline was %v, want about %v after the request", d, consoleTimeout)
	}
}

// The server hands the console the MRN as it was typed, decoded but not tidied:
// tidying, and refusing what is not an MRN, is the console's.
func TestConsolePassesTheMRNThroughAsTyped(t *testing.T) {
	fake := &fakeConsole{}
	r, c := consoleRig(t, fake)
	for path, want := range map[string]string{
		"/api/console/patients/%20mc1%20": "find  mc1 ",
		"/api/console/patients/a%2Fb":     "find a/b",
		"/api/console/patients/%2e%2e":    "find ..",
	} {
		do(t, c, "GET", r.srv.URL+path, "", nil)
		if got := fake.last(); got != want {
			t.Errorf("%s: the console was asked %q, want %q", path, got, want)
		}
	}
}

func TestConsoleBodiesAreReadStrictly(t *testing.T) {
	fake := &fakeConsole{}
	r, c := consoleRig(t, fake)
	for _, tt := range []struct {
		name, method, path, body string
		want                     int
		says                     string
	}{
		{"one object", "POST", "/api/console/patients", `{"firstName":"Ada"}`, 201, ""},
		{"trailing object", "POST", "/api/console/patients", `{"firstName":"A"}{"firstName":"B"}`, 400, "more than one JSON value"},
		{"trailing text", "POST", "/api/console/patients", `{"firstName":"A"} xyz`, 400, "more than one JSON value"},
		{"unknown field", "POST", "/api/console/patients", `{"firstName":"A","frstName":"B"}`, 400, `unknown field "frstName"`},
		{"misspelled field on a replace", "PUT", "/api/console/patients/MC000000007", `{"firstName":"A","phone_number":"1"}`, 400, `unknown field "phone_number"`},
		{"wrong type", "POST", "/api/console/patients/MC000000007/appointments", `{"durationMinutes":"15"}`, 400, "durationMinutes has the wrong type: it must be a number"},
		{"wrong type, text", "POST", "/api/console/patients", `{"firstName":7}`, 400, "firstName has the wrong type: it must be a string"},
		{"not JSON", "POST", "/api/console/patients", `nope`, 400, "not valid JSON"},
		{"too large", "POST", "/api/console/patients", `{"firstName":"` + strings.Repeat("a", 2<<20) + `"}`, 413, "too large"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := len(fake.calls)
			res, body := do(t, c, tt.method, r.srv.URL+tt.path, tt.body, post)
			var out struct{ Error string }
			_ = json.Unmarshal([]byte(body), &out) // a created patient has no "error"
			if res.StatusCode != tt.want || !strings.Contains(out.Error, tt.says) {
				t.Errorf("status %d, error %q; want %d saying %q", res.StatusCode, out.Error, tt.want, tt.says)
			}
			if tt.want != 201 && len(fake.calls) != before {
				t.Error("a refused body reached the console")
			}
		})
	}
}

func TestConsoleLogsSayWhatHappenedWithoutNamingAnyone(t *testing.T) {
	fake := &fakeConsole{}
	r, c := consoleRig(t, fake)
	const person = `"firstName":"Zelda","lastName":"Zelmanovich","dateOfBirth":"1971-03-09","phone":"5550100","email":"zelda@example.com","address":"9 Quillon Road","city":"Quillon","state":"Qalif","postcode":"Q9 9QQ"`
	do(t, c, "POST", r.srv.URL+"/api/console/patients", `{`+person+`}`, post)
	do(t, c, "PUT", r.srv.URL+"/api/console/patients/MC000000007", `{`+person+`}`, post)
	do(t, c, "POST", r.srv.URL+"/api/console/patients/MC000000007/appointments", `{"provider":"Dr Test","reason":"Zelda's rash"}`, post)
	do(t, c, "PUT", r.srv.URL+"/api/console/appointments/9", `{"reason":"Zelda's rash"}`, post)

	want := map[string]bool{"Registered a patient": false, "Updated a patient": false, "Booked an appointment": false, "Updated an appointment": false}
	for _, e := range r.svc.State().Logs {
		for _, personal := range []string{"Zel", "1971", "5550100", "example.com", "Quillon", "Qalif", "Q9 9QQ", "rash"} {
			if strings.Contains(e.Message+e.Attrs, personal) {
				t.Errorf("a log line carries %q: %+v", personal, e)
			}
		}
		if _, ok := want[e.Message]; ok {
			want[e.Message] = true
		}
	}
	for msg, seen := range want {
		if !seen {
			t.Errorf("no %q line in the activity log", msg)
		}
	}
}

func TestConsoleRefusesBadRequests(t *testing.T) {
	fake := &fakeConsole{}
	r, c := consoleRig(t, fake)
	for _, tt := range []struct{ method, path, body string }{
		{"POST", "/api/console/patients", "not json"},
		{"PUT", "/api/console/patients/MC000000007", ""},
		{"POST", "/api/console/patients/MC000000007/appointments", "[1]"},
		{"PUT", "/api/console/appointments/9", "not json"},
		{"PUT", "/api/console/appointments/abc", `{}`},
		{"PUT", "/api/console/appointments/0", `{}`},
		{"PUT", "/api/console/appointments/-4", `{}`},
		{"PUT", "/api/console/appointments/99999999999999999999", `{}`},
	} {
		res, body := do(t, c, tt.method, r.srv.URL+tt.path, tt.body, post)
		if res.StatusCode != http.StatusBadRequest {
			t.Errorf("%s %s %q: status %d, want 400 (%s)", tt.method, tt.path, tt.body, res.StatusCode, body)
		}
	}
	if got := fake.last(); got != "" {
		t.Errorf("a refused request reached the console: %q", got)
	}
}

func TestConsoleNeedsTheTokenAndTheHeader(t *testing.T) {
	fake := &fakeConsole{}
	r, c := consoleRig(t, fake)
	stranger := r.client()
	for _, tt := range []struct{ method, path string }{
		{"GET", "/api/console/fake/patient"},
		{"GET", "/api/console/patients/MC000000007"},
		{"POST", "/api/console/patients"},
		{"PUT", "/api/console/patients/MC000000007"},
		{"PUT", "/api/console/appointments/9"},
	} {
		if res, _ := do(t, stranger, tt.method, r.srv.URL+tt.path, `{}`, post); res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s without the token: %d, want 401", tt.method, tt.path, res.StatusCode)
		}
	}
	for _, tt := range []struct{ method, path string }{
		{"POST", "/api/console/patients"},
		{"PUT", "/api/console/patients/MC000000007"},
		{"POST", "/api/console/patients/MC000000007/appointments"},
		{"PUT", "/api/console/appointments/9"},
	} {
		if res, _ := do(t, c, tt.method, r.srv.URL+tt.path, `{}`, map[string]string{"Content-Type": "application/json"}); res.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s without the CSRF header: %d, want 403", tt.method, tt.path, res.StatusCode)
		}
	}
	if got := fake.last(); got != "" {
		t.Errorf("a refused request reached the console: %q", got)
	}
}

func TestConsoleWaitsForTheSchemaAndStopsWithTheDemo(t *testing.T) {
	// Before setup has installed the schema, there is no database to write to.
	block := make(chan struct{})
	r := newRig(t, block)
	r.svc.Start(context.Background())
	c := r.signedIn(t)
	res, body := do(t, c, "GET", r.srv.URL+"/api/console/patients/MC000000007", "", nil)
	if res.StatusCode != http.StatusConflict || !strings.Contains(body, "run setup first") {
		t.Errorf("before setup: %d %s", res.StatusCode, body)
	}
	close(block)

	// And once Launchpad shuts the demo down, the database is gone.
	fake := &fakeConsole{}
	r2, c2 := consoleRig(t, fake)
	if err := r2.svc.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if res, _ := do(t, c2, "GET", r2.srv.URL+"/api/console/patients/MC000000007", "", nil); res.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("after shutdown: %d, want 503", res.StatusCode)
	}
}

func TestStateListsTheProvidersTheConsoleBooksWith(t *testing.T) {
	r := newRig(t, nil)
	c := r.signedIn(t)
	_, body := do(t, c, "GET", r.srv.URL+"/api/state", "", nil)
	var st State
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Providers) == 0 || st.Providers[0].Name == "" || st.Providers[0].Department == "" {
		t.Errorf("providers = %+v", st.Providers)
	}
	for _, p := range st.Providers {
		if p.Name == "Dr Elena Petrova" {
			t.Error("the emergency desk takes no appointments")
		}
	}
}
