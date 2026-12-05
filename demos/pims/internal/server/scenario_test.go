package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pims/internal/anomaly"
	"pims/internal/compose"
	"pims/internal/config"
	"pims/internal/pipeline"
	"pims/internal/query"
	"pims/internal/sim"
	"pims/internal/simstate"
	"pims/internal/terraform"
)

// scnStore plays a clinic for the scenario: patients at every practice, and a count of what is written.
type scnStore struct {
	nopStore
	appts atomic.Int32
}

func (s *scnStore) Load(context.Context, time.Time) (sim.Snapshot, error) {
	snap := sim.Snapshot{PatientPractices: map[int64]int64{}}
	id := int64(0)
	for _, pr := range sim.Practices() {
		for range 300 {
			id++
			snap.Patients = append(snap.Patients, id)
			snap.PatientPractices[id] = pr.ID
		}
	}
	return snap, nil
}

func (s *scnStore) InsertAppointment(context.Context, sim.Appointment) (int64, error) {
	return int64(s.appts.Add(1)), nil
}

func (s *scnStore) ResendReminder(context.Context, int64, time.Time, time.Time) error { return nil }

type wall struct {
	mu sync.Mutex
	t  time.Time
}

func (w *wall) now() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.t }
func (w *wall) add(d time.Duration) {
	w.mu.Lock()
	w.t = w.t.Add(d)
	w.mu.Unlock()
}

type scnRig struct {
	*rig
	state   *simstate.Memory
	store   *scnStore
	wall    *wall
	queries atomic.Int32
}

// scenarioRig is a service after setup whose history is recorded as loaded. The check's query answers
// with a flagged practice.
func scenarioRig(t *testing.T) (*scnRig, *http.Client) {
	t.Helper()
	sr := &scnRig{state: simstate.NewMemory(), store: &scnStore{}, wall: &wall{t: time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)}}
	sr.state.SetInitRecord(simstate.InitRecord{Status: simstate.InitDone, Generation: "abc123abc123", Start: "2026-12-05", Seed: 3, Months: 12, Rows: 10})
	deps := fakeDeps(nil)
	deps.SimState = sr.state
	deps.Wall = sr.wall.now
	deps.PrepareDB = func(context.Context, compose.MySQLSecrets) (pipeline.Database, error) {
		return pipeline.Database{Store: sr.store, History: &countingSink{}, Closer: closer{}}, nil
	}
	deps.Provision = func(_ context.Context, _ config.Credentials, o terraform.ApplyOptions) (terraform.Outputs, error) {
		return terraform.Outputs{KafkaClusterID: "lkc-1", Topics: []string{"patients"}, TableflowEnabled: o.EnableTableflow}, nil
	}
	deps.RunQuery = func(_ context.Context, _ terraform.Outputs, sql string) (query.Result, error) {
		sr.queries.Add(1)
		// The tables hold the whole day, as they do once Tableflow has committed it: the seed's one appointment
		// is not the scenario's.
		return padTo(flaggedRows(), int(sr.store.appts.Load())-1), nil
	}
	sr.rig = newRigWith(t, deps)
	sr.svc.Start(context.Background())
	waitFor(t, "setup", func() bool {
		st := sr.svc.State()
		return st.Busy == "" && len(st.Steps) > 0 && st.Steps[len(st.Steps)-1].Status == "done"
	})
	return sr, sr.signedIn(t)
}

// padTo adds the rest of the day's appointments to a result, in a block of another practice that is not flagged.
func padTo(res query.Result, want int) query.Result {
	s := func(v string) *string { return &v }
	have := 0
	for _, row := range res.Rows {
		if *row[0] == "block" {
			n, _ := strconv.Atoi(*row[4])
			have += n
		}
	}
	if rest := want - have; rest > 0 {
		res.Rows = append(res.Rows, []*string{s("block"), s("2"), s("Lakeshore Medical"), s("720"), s(strconv.Itoa(rest)), s(strconv.Itoa(rest * 4 / 5)), s("0.8"), s("24"), s("false"), s("false"), s("false"), nil, nil, nil, nil})
		res.TotalRows = len(res.Rows)
	}
	return res
}

func flaggedRows() query.Result {
	s := func(v string) *string { return &v }
	cols := []string{"kind", "practice_id", "practice", "tod", "n", "confirmed", "baseline", "baseline_days", "upcoming", "watched", "flagged", "patient", "phone", "sched_min", "provider"}
	rows := [][]*string{
		{s("block"), s("1"), s("Riverside Family Practice"), s("540"), s("14"), s("4"), s("0.78"), s("24"), s("true"), s("true"), s("true"), nil, nil, nil, nil},
		{s("block"), s("1"), s("Riverside Family Practice"), s("570"), s("14"), s("5"), s("0.78"), s("24"), s("true"), s("true"), s("true"), nil, nil, nil, nil},
		{s("patient"), s("1"), s("Riverside Family Practice"), s("540"), nil, nil, nil, nil, nil, nil, nil, s("Ann Lee"), s("5035550101"), s("540"), s("Dr Amelia Hart")},
	}
	return query.Result{Columns: cols, Rows: rows, TotalRows: len(rows), ElapsedMs: 31}
}

func scenarioOf(t *testing.T, c *http.Client, base string) pipeline.ScenarioState {
	t.Helper()
	_, body := do(t, c, "GET", base+"/api/state", "", nil)
	var st struct {
		Scenario pipeline.ScenarioState `json:"scenario"`
		Anomaly  *anomaly.Report        `json:"anomaly"`
	}
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	return st.Scenario
}

func TestOpeningThePageNeverStartsTheScenario(t *testing.T) {
	r, c := scenarioRig(t)
	for _, path := range []string{"/", "/api/state", "/api/state"} {
		do(t, c, "GET", r.srv.URL+path, "", nil)
	}
	st := scenarioOf(t, c, r.srv.URL)
	if st.Status != pipeline.ScenarioIdle || st.Running || !st.Available || r.store.appts.Load() != 1 { // the seed's one is the only
		t.Fatalf("state = %+v, %d appointments", st, r.store.appts.Load())
	}
	if rec, _ := r.state.ScenarioRecord(context.Background()); rec.Status != "" {
		t.Fatalf("the claim moved: %+v", rec)
	}
	// And setup, a restart or a task start leave it idle: nothing in the service starts one.
	if got := r.svc.State(); got.Scenario.Status != pipeline.ScenarioIdle || got.Anomaly != nil {
		t.Fatalf("service state = %+v", got.Scenario)
	}
}

func TestTwoClientsOneStartBothSeeTheSameRun(t *testing.T) {
	r, a := scenarioRig(t)
	b := r.signedIn(t)
	// Both watch the event stream.
	stream := func(c *http.Client) chan string {
		req, _ := http.NewRequest("GET", r.srv.URL+"/api/events", nil)
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { res.Body.Close() })
		lines := make(chan string, 2000)
		go func() {
			sc := bufio.NewScanner(res.Body)
			sc.Buffer(make([]byte, 0, 1<<16), 1<<20)
			for sc.Scan() {
				lines <- sc.Text()
			}
			close(lines)
		}()
		return lines
	}
	sa, sb := stream(a), stream(b)

	res, body := do(t, a, "POST", r.srv.URL+"/api/scenario/start", `{"fail":true}`, post)
	var started pipeline.ScenarioState
	if err := json.Unmarshal([]byte(body), &started); err != nil || res.StatusCode != http.StatusOK || started.Status != pipeline.ScenarioPlaying || !started.Fail || started.Day != "2026-12-08" {
		t.Fatalf("first start: %d %s", res.StatusCode, body)
	}
	// B, who pressed after, is told, and its choice is not applied.
	res, body = do(t, b, "POST", r.srv.URL+"/api/scenario/start", `{"fail":false}`, post)
	if res.StatusCode != http.StatusConflict || !strings.Contains(body, "already running") {
		t.Fatalf("second start: %d %s, want 409 already running", res.StatusCode, body)
	}
	sa1, sb1 := scenarioOf(t, a, r.srv.URL), scenarioOf(t, b, r.srv.URL)
	if sa1.Day != sb1.Day || !sa1.Fail || !sb1.Fail || sa1.Status != pipeline.ScenarioPlaying || sb1.Status != pipeline.ScenarioPlaying || sa1.Appointments != sb1.Appointments || sa1.Appointments == 0 {
		t.Fatalf("A sees %+v, B sees %+v", sa1, sb1)
	}
	if got := int(r.store.appts.Load()); got != sa1.Appointments+1 { // the seed's one
		t.Fatalf("%d appointments written for a day of %d: two starts booked it twice?", got, sa1.Appointments)
	}
	// Both streams carry the scenario's state.
	for name, lines := range map[string]chan string{"A": sa, "B": sb} {
		deadline := time.After(5 * time.Second)
		for seen := false; !seen; {
			select {
			case l := <-lines:
				seen = l == "event: scenario"
			case <-deadline:
				t.Fatalf("%s's stream never carried a scenario event", name)
			}
		}
	}
	// Either client's failure toggle is everybody's, until 08:00.
	if res, body := do(t, b, "POST", r.srv.URL+"/api/scenario/fail", `{"fail":false}`, post); res.StatusCode != http.StatusOK {
		t.Fatalf("toggle: %d %s", res.StatusCode, body)
	}
	if scenarioOf(t, a, r.srv.URL).Fail {
		t.Error("A still sees the failure on after B turned it off")
	}

	// A check from each, within five seconds of each other: one query, one result.
	r.wall.add(6 * time.Minute)
	var reps [2]anomaly.Report
	for i, c := range []*http.Client{a, b} {
		res, body := do(t, c, "POST", r.srv.URL+"/api/anomaly/check", "", post)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("check %d: %d %s", i, res.StatusCode, body)
		}
		if err := json.Unmarshal([]byte(body), &reps[i]); err != nil {
			t.Fatal(err)
		}
	}
	if r.queries.Load() != 1 || !reps[0].CheckedAt.Equal(reps[1].CheckedAt) || reps[0].Status != "ok" || reps[0].Flagged != 1 || reps[0].Practices[0].Alert == nil {
		t.Fatalf("%d queries; reports %+v / %+v", r.queries.Load(), reps[0], reps[1])
	}
	if msg := reps[0].Practices[0].Alert.Message; !strings.HasPrefix(msg, "Confirmation rate 32% vs 78% normal; ") {
		t.Errorf("message = %q", msg)
	}
	// /api/state has the latest result, for a page opened late.
	_, body = do(t, b, "GET", r.srv.URL+"/api/state", "", nil)
	if !strings.Contains(body, `"anomaly":{"status":"ok"`) {
		t.Errorf("state lacks the check: %.300s", body)
	}
}

func TestScenarioRoutesAreBehindTheGateAndTheCSRFHeader(t *testing.T) {
	r, c := scenarioRig(t)
	anon := r.client()
	for _, route := range []string{"/api/scenario/start", "/api/scenario/fail", "/api/scenario/stop", "/api/anomaly/check"} {
		if res, _ := do(t, anon, "POST", r.srv.URL+route, `{}`, post); res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s without a session: %d, want 401", route, res.StatusCode)
		}
		if res, _ := do(t, c, "POST", r.srv.URL+route, `{}`, nil); res.StatusCode != http.StatusForbidden {
			t.Errorf("%s without the header: %d, want 403", route, res.StatusCode)
		}
	}
	if r.store.appts.Load() != 1 { // the seed's
		t.Error("a refused request booked a day")
	}
	if res, body := do(t, c, "POST", r.srv.URL+"/api/anomaly/check", "", post); res.StatusCode != http.StatusConflict || !strings.Contains(body, "no scenario") {
		t.Errorf("a check with no scenario: %d %s", res.StatusCode, body)
	}
	if res, body := do(t, c, "POST", r.srv.URL+"/api/scenario/fail", `{"fail":true}`, post); res.StatusCode != http.StatusConflict {
		t.Errorf("a toggle with no scenario: %d %s", res.StatusCode, body)
	}
	if res, body := do(t, c, "POST", r.srv.URL+"/api/scenario/start", `not json`, post); res.StatusCode != http.StatusBadRequest {
		t.Errorf("a bad body: %d %s", res.StatusCode, body)
	}
}

func TestScenarioFollowsTheSimulatorsRulesOverHTTP(t *testing.T) {
	r, c := scenarioRig(t)
	if started, err := r.svc.StartSimulation(1); !started || err != nil {
		t.Fatal(started, err)
	}
	res, body := do(t, c, "POST", r.srv.URL+"/api/scenario/start", `{}`, post)
	if res.StatusCode != http.StatusConflict || !strings.Contains(body, "stop the simulation") {
		t.Fatalf("scenario beside the simulator: %d %s", res.StatusCode, body)
	}
	if st := scenarioOf(t, c, r.srv.URL); st.Available || st.Reason == "" {
		t.Fatalf("state = %+v", st)
	}
	if _, err := r.svc.StopSimulation(); err != nil {
		t.Fatal(err)
	}
	if res, body := do(t, c, "POST", r.srv.URL+"/api/scenario/start", `{}`, post); res.StatusCode != http.StatusOK {
		t.Fatalf("scenario after the stop: %d %s", res.StatusCode, body)
	}
	res, body = do(t, c, "POST", r.srv.URL+"/api/simulation/start", `{"rate":1}`, post)
	if res.StatusCode != http.StatusConflict || !strings.Contains(body, "scenario") {
		t.Fatalf("simulator beside the scenario: %d %s", res.StatusCode, body)
	}
	res, body = do(t, c, "POST", r.srv.URL+"/api/init", "", post)
	if res.StatusCode != http.StatusConflict || !strings.Contains(body, "scenario") {
		t.Fatalf("initialise beside the scenario: %d %s", res.StatusCode, body)
	}
}

func TestTheScenarioNeedsTheHistory(t *testing.T) {
	r, c := scenarioRig(t)
	r.state.SetInitRecord(simstate.InitRecord{Status: simstate.InitStopped, Generation: "abc123abc123", Start: "2026-12-05", Seed: 3, Months: 3})
	res, body := do(t, c, "POST", r.srv.URL+"/api/scenario/start", `{}`, post)
	if res.StatusCode != http.StatusConflict || !strings.Contains(body, "initialise the history first") {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
}

func TestTheStopButtonAndTheControlHookStopTheScenarioForEveryone(t *testing.T) {
	for name, stop := range map[string]func(*testing.T, *scnRig, *http.Client){
		"stop button": func(t *testing.T, r *scnRig, c *http.Client) {
			if res, body := do(t, c, "POST", r.srv.URL+"/api/simulation/stop", "", post); res.StatusCode != http.StatusOK {
				t.Fatalf("stop: %d %s", res.StatusCode, body)
			}
		},
		"scenario stop": func(t *testing.T, r *scnRig, c *http.Client) {
			if res, body := do(t, c, "POST", r.srv.URL+"/api/scenario/stop", "", post); res.StatusCode != http.StatusOK {
				t.Fatalf("stop: %d %s", res.StatusCode, body)
			}
		},
		"control hook": func(t *testing.T, r *scnRig, _ *http.Client) {
			res, body := control(t, r.rig, r.cfg.ControlToken, stopped)
			if got := answer(t, body); res.StatusCode != http.StatusOK || got["status"] != "applied" {
				t.Fatalf("control: %d %s, want 200 applied: a scenario is something stopped", res.StatusCode, body)
			}
			// Idempotent.
			res, body = control(t, r.rig, r.cfg.ControlToken, stopped)
			if got := answer(t, body); res.StatusCode != http.StatusOK || got["status"] != "noop" {
				t.Fatalf("second control: %d %s", res.StatusCode, body)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, a := scenarioRig(t)
			b := r.signedIn(t)
			if res, body := do(t, a, "POST", r.srv.URL+"/api/scenario/start", `{}`, post); res.StatusCode != http.StatusOK {
				t.Fatalf("start: %d %s", res.StatusCode, body)
			}
			stop(t, r, b)
			for _, c := range []*http.Client{a, b} {
				if st := scenarioOf(t, c, r.srv.URL); st.Running || st.Status != pipeline.ScenarioStopped {
					t.Fatalf("after the stop: %+v", st)
				}
			}
			if rec, _ := r.state.ScenarioRecord(context.Background()); rec.Status != simstate.ScenarioStopped {
				t.Fatalf("record = %+v", rec)
			}
			if res, body := do(t, a, "POST", r.srv.URL+"/api/anomaly/check", "", post); res.StatusCode != http.StatusConflict {
				t.Fatalf("a check after the stop: %d %s", res.StatusCode, body)
			}
		})
	}
}

func TestShutdownStopsTheScenarioToo(t *testing.T) {
	r, c := scenarioRig(t)
	if res, body := do(t, c, "POST", r.srv.URL+"/api/scenario/start", `{}`, post); res.StatusCode != http.StatusOK {
		t.Fatalf("start: %d %s", res.StatusCode, body)
	}
	if err := r.svc.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := r.svc.State().Scenario; st.Running {
		t.Fatalf("the scenario survived the shutdown: %+v", st)
	}
}

// scenarioEvents reads an event stream and sends each `scenario` event's state.
func scenarioEvents(t *testing.T, r *scnRig, c *http.Client) <-chan pipeline.ScenarioState {
	t.Helper()
	req, _ := http.NewRequest("GET", r.srv.URL+"/api/events", nil)
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	out := make(chan pipeline.ScenarioState, 1000)
	go func() {
		defer close(out)
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 0, 1<<16), 1<<20)
		isScenario := false
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				isScenario = line == "event: scenario"
			case isScenario && strings.HasPrefix(line, "data: "):
				var st pipeline.ScenarioState
				if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &st) == nil {
					out <- st
				}
			}
		}
	}()
	return out
}

func waitScenarioEvent(t *testing.T, ch <-chan pipeline.ScenarioState, what string, ok func(pipeline.ScenarioState) bool) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case st, open := <-ch:
			if !open {
				t.Fatalf("the stream ended before %s", what)
			}
			if ok(st) {
				return
			}
		case <-deadline:
			t.Fatalf("no scenario event for %s", what)
		}
	}
}

// Whether Start Tuesday is available follows the simulator, and another browser hears of it: the
// scenario's state is republished when only Available and Reason change.
func TestAnotherBrowserHearsThatTheSimulatorStartedAndStopped(t *testing.T) {
	r, a := scenarioRig(t)
	b := r.signedIn(t)
	events := scenarioEvents(t, r, b)
	waitScenarioEvent(t, events, "the first state", func(st pipeline.ScenarioState) bool { return st.Available })

	if res, body := do(t, a, "POST", r.srv.URL+"/api/simulation/start", `{"rate":1}`, post); res.StatusCode != http.StatusOK {
		t.Fatalf("start the simulator: %d %s", res.StatusCode, body)
	}
	waitScenarioEvent(t, events, "the simulator starting", func(st pipeline.ScenarioState) bool {
		return !st.Available && st.Status == pipeline.ScenarioIdle && strings.Contains(st.Reason, "stop the simulation")
	})
	if res, body := do(t, a, "POST", r.srv.URL+"/api/simulation/stop", "", post); res.StatusCode != http.StatusOK {
		t.Fatalf("stop the simulator: %d %s", res.StatusCode, body)
	}
	waitScenarioEvent(t, events, "the simulator stopping", func(st pipeline.ScenarioState) bool { return st.Available && st.Reason == "" })
}

// An error the pipeline does not name is answered with a fixed sentence on the scenario routes; the named ones
// keep their own.
func TestScenarioRoutesAnswerAnUnnamedErrorWithAFixedSentence(t *testing.T) {
	w := httptest.NewRecorder()
	writeScenarioError(w, errors.New("IO Error: https://s3.amazonaws.com/arn:aws:s3:::bucket-123456789012 403"))
	if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "arn:") || !strings.Contains(w.Body.String(), errUnexpected.Error()) {
		t.Fatalf("unnamed error: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	writeScenarioError(w, pipeline.ErrCheckFailed)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), pipeline.ErrCheckFailed.Error()) {
		t.Fatalf("ErrCheckFailed: %d %s", w.Code, w.Body.String())
	}
	for err, status := range map[error]int{pipeline.ErrScenarioDatabase: http.StatusServiceUnavailable, pipeline.ErrScenarioStateUnavailable: http.StatusServiceUnavailable} {
		w = httptest.NewRecorder()
		writeScenarioError(w, err)
		if w.Code != status || !strings.Contains(w.Body.String(), err.Error()) {
			t.Fatalf("%v: %d %s, want %d with its own sentence", err, w.Code, w.Body.String(), status)
		}
	}
	w = httptest.NewRecorder()
	writeScenarioError(w, fmt.Errorf("wrapped: %w", pipeline.ErrScenarioRunning))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "already running") {
		t.Fatalf("named error: %d %s", w.Code, w.Body.String())
	}
}
