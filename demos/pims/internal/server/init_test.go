package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pims/internal/compose"
	"pims/internal/history"
	"pims/internal/pipeline"
	"pims/internal/simstate"
)

// countingSink is a history.Sink that counts what it is given, and waits for gate if set.
type countingSink struct {
	rows atomic.Int64
	gate chan struct{}
	// earliestErr is what Earliest returns, when set.
	earliestErr error
}

func (s *countingSink) wait(ctx context.Context) error {
	if s.gate == nil {
		return nil
	}
	select {
	case <-s.gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (s *countingSink) EnsurePractices(context.Context) error { return nil }
func (s *countingSink) WritePatients(ctx context.Context, r []history.Patient) error {
	s.rows.Add(int64(len(r)))
	return s.wait(ctx)
}
func (s *countingSink) WriteAppointments(ctx context.Context, r []history.Appointment) error {
	s.rows.Add(int64(len(r)))
	return s.wait(ctx)
}
func (s *countingSink) WriteVisits(ctx context.Context, r []history.Visit) error {
	s.rows.Add(int64(len(r)))
	return s.wait(ctx)
}
func (s *countingSink) ReserveIDs(context.Context, int64, int64, int64) error { return nil }
func (s *countingSink) CountRows(_ context.Context, p, a, v int64) (history.RowCounts, error) {
	return history.RowCounts{Patients: p, Appointments: a, Visits: v}, nil
}
func (s *countingSink) Earliest(context.Context) (time.Time, error) {
	return time.Time{}, s.earliestErr
}

// initRig is a rig after setup whose history sink waits for gate, if there is one.
func initRig(t *testing.T, gate chan struct{}) (*rig, *simstate.Memory, *http.Client, *countingSink) {
	t.Helper()
	state := simstate.NewMemory()
	sink := &countingSink{gate: gate}
	deps := fakeDeps(nil)
	deps.SimState = state
	deps.PrepareDB = func(context.Context, compose.MySQLSecrets) (pipeline.Database, error) {
		return pipeline.Database{Store: nopStore{}, History: sink, Closer: closer{}}, nil
	}
	r := newRigWith(t, deps)
	r.svc.Start(context.Background())
	waitFor(t, "setup", func() bool {
		st := r.svc.State()
		return st.Busy == "" && len(st.Steps) > 0 && st.Steps[len(st.Steps)-1].Status == "done"
	})
	return r, state, r.signedIn(t), sink
}

func initState(t *testing.T, r *rig, c *http.Client) pipeline.InitState {
	t.Helper()
	_, body := do(t, c, "GET", r.srv.URL+"/api/state", "", nil)
	var st struct{ Init pipeline.InitState }
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	return st.Init
}

func TestInitNeedsTheGateAndTheHeader(t *testing.T) {
	r, _, c, sink := initRig(t, nil)
	if res, _ := do(t, r.client(), "POST", r.srv.URL+"/api/init", "", post); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("without the access token: %d", res.StatusCode)
	}
	if res, _ := do(t, c, "POST", r.srv.URL+"/api/init", "", nil); res.StatusCode != http.StatusForbidden {
		t.Errorf("without the request header: %d", res.StatusCode)
	}
	if res, _ := do(t, c, "GET", r.srv.URL+"/api/init", "", nil); res.StatusCode == http.StatusOK || res.StatusCode == http.StatusAccepted {
		t.Errorf("a GET started something: %d", res.StatusCode)
	}
	time.Sleep(20 * time.Millisecond)
	if n := sink.rows.Load(); n != 0 {
		t.Fatalf("%d rows written without a valid press", n)
	}
}

func TestInitIsNothingUntilAPersonPressesIt(t *testing.T) {
	r, state, c, sink := initRig(t, nil)
	time.Sleep(50 * time.Millisecond)
	st := initState(t, r, c)
	if st.Status != pipeline.InitNotStarted || !st.Ready || sink.rows.Load() != 0 {
		t.Fatalf("after setup: %+v, %d rows", st, sink.rows.Load())
	}
	if rec, _ := state.InitRecord(context.Background()); rec.Status != "" {
		t.Fatalf("setup claimed the step: %+v", rec)
	}
	// Loading the page and its events starts nothing either.
	do(t, c, "GET", r.srv.URL+"/", "", nil)
	do(t, c, "GET", r.srv.URL+"/api/state", "", nil)
	if sink.rows.Load() != 0 {
		t.Fatal("reading the state started the load")
	}
}

func TestInitBeforeSetupIsFinishedIsRefused(t *testing.T) {
	block := make(chan struct{})
	r := newRig(t, block)
	r.svc.Start(context.Background())
	c := r.signedIn(t)
	res, body := do(t, c, "POST", r.srv.URL+"/api/init", "", post)
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("%d %s, want 409", res.StatusCode, body)
	}
	if st := initState(t, r, c); st.Ready {
		t.Fatalf("ready before setup: %+v", st)
	}
	close(block)
}

func TestManyPressesLoadOnceAndTheRestAreTold(t *testing.T) {
	gate := make(chan struct{})
	r, state, c, sink := initRig(t, gate)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var accepted int
	var told []string
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, body := do(t, c, "POST", r.srv.URL+"/api/init", "", post)
			mu.Lock()
			defer mu.Unlock()
			switch res.StatusCode {
			case http.StatusAccepted:
				accepted++
			case http.StatusConflict:
				told = append(told, body)
			default:
				t.Errorf("press: %d %s", res.StatusCode, body)
			}
		}()
	}
	wg.Wait()
	if accepted != 1 || len(told) != 11 {
		t.Fatalf("%d accepted and %d refused, want 1 and 11", accepted, len(told))
	}
	for _, b := range told {
		if !strings.Contains(b, "already loading") {
			t.Errorf("a refused press said %q", b)
		}
	}
	if st := initState(t, r, c); st.Status != pipeline.InitLoading {
		t.Fatalf("state while loading: %+v", st)
	}
	close(gate)
	waitFor(t, "the load", func() bool { return initState(t, r, c).Status == pipeline.InitDone })
	st := initState(t, r, c)
	if st.Rows == 0 || st.Rows != st.Total || sink.rows.Load() != st.Rows {
		t.Fatalf("state %+v, %d rows written", st, sink.rows.Load())
	}
	res, body := do(t, c, "POST", r.srv.URL+"/api/init", "", post)
	if res.StatusCode != http.StatusConflict || !strings.Contains(body, "already initialised") {
		t.Fatalf("a press after the load: %d %s", res.StatusCode, body)
	}
	if rec, _ := state.InitRecord(context.Background()); rec.Status != simstate.InitDone {
		t.Fatalf("record = %+v", rec)
	}
}

func TestInitProgressAndDoneReachTheBrowserAsEvents(t *testing.T) {
	r, _, c, _ := initRig(t, nil)
	req, _ := http.NewRequest("GET", r.srv.URL+"/api/events", nil)
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	lines := make(chan string, 1000)
	go func() {
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 0, 1<<16), 1<<20)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	if res, body := do(t, c, "POST", r.srv.URL+"/api/init", "", post); res.StatusCode != http.StatusAccepted {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	var sawProgress, sawDone bool
	var last pipeline.InitState
	deadline := time.After(20 * time.Second)
	for event := ""; !sawDone; {
		select {
		case l := <-lines:
			switch {
			case strings.HasPrefix(l, "event: "):
				event = strings.TrimPrefix(l, "event: ")
			case strings.HasPrefix(l, "data: ") && strings.HasPrefix(event, "init:"):
				if err := json.Unmarshal([]byte(strings.TrimPrefix(l, "data: ")), &last); err != nil {
					t.Fatal(err)
				}
				sawProgress = sawProgress || (event == pipeline.EventInitProgress && last.Status == pipeline.InitLoading)
				sawDone = event == pipeline.EventInitDone
			}
		case <-deadline:
			t.Fatalf("progress %v done %v last %+v", sawProgress, sawDone, last)
		}
	}
	if !sawProgress || last.Status != pipeline.InitDone || last.Rows != last.Total || last.Total == 0 {
		t.Fatalf("progress %v, final %+v", sawProgress, last)
	}
}

func TestTheStopButtonAndTheControlHookStopTheLoad(t *testing.T) {
	for name, stop := range map[string]func(*testing.T, *rig, *http.Client){
		"stop button": func(t *testing.T, r *rig, c *http.Client) {
			if res, _ := do(t, c, "POST", r.srv.URL+"/api/simulation/stop", "", post); res.StatusCode != http.StatusOK {
				t.Fatalf("stop: %d", res.StatusCode)
			}
		},
		"control hook": func(t *testing.T, r *rig, _ *http.Client) {
			res, body := control(t, r, r.cfg.ControlToken, stopped)
			if res.StatusCode != http.StatusOK || answer(t, body)["status"] != "applied" {
				t.Fatalf("control: %d %s, want it to have stopped the load", res.StatusCode, body)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, state, c, _ := initRig(t, make(chan struct{})) // the sink never lets a write finish
			if res, body := do(t, c, "POST", r.srv.URL+"/api/init", "", post); res.StatusCode != http.StatusAccepted {
				t.Fatalf("%d %s", res.StatusCode, body)
			}
			begun := time.Now()
			stop(t, r, c)
			if time.Since(begun) > 5*time.Second {
				t.Errorf("the stop took %v", time.Since(begun))
			}
			st := initState(t, r, c)
			if st.Status != pipeline.InitStopped || !strings.Contains(st.Message, "Press Initialise") {
				t.Fatalf("after the stop: %+v", st)
			}
			if rec, _ := state.InitRecord(context.Background()); rec.Status != simstate.InitStopped {
				t.Fatalf("record = %+v, want stopped so a press resumes it", rec)
			}
		})
	}
}

func TestTheSimulatorIsRefusedWhileTheHistoryLoads(t *testing.T) {
	r, _, c, _ := initRig(t, make(chan struct{}))
	do(t, c, "POST", r.srv.URL+"/api/init", "", post)
	res, body := do(t, c, "POST", r.srv.URL+"/api/simulation/start", `{"rate":2}`, post)
	if res.StatusCode != http.StatusConflict || !strings.Contains(body, "loading") {
		t.Fatalf("a start during the load: %d %s", res.StatusCode, body)
	}
	do(t, c, "POST", r.srv.URL+"/api/simulation/stop", "", post)
}

func TestInitFailsClosedWhenTheStateTableIsUnreachable(t *testing.T) {
	r, state, c, sink := initRig(t, nil)
	state.Err = errors.New("operation error DynamoDB: UpdateItem, https response error: connection refused")
	res, body := do(t, c, "POST", r.srv.URL+"/api/init", "", post)
	if res.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "not loaded") || strings.Contains(body, "connection refused") {
		t.Fatalf("%d %s, want 503 and a fixed sentence", res.StatusCode, body)
	}
	if sink.rows.Load() != 0 {
		t.Fatal("rows were written without a claim")
	}
}
