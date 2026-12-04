package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"pims/internal/simstate"
)

func simRig(t *testing.T) (*rig, *simstate.Memory, *http.Client) {
	t.Helper()
	r, state := controlRig(t)
	return r, state, r.signedIn(t)
}

func TestManyTabsStartingAtOnceRunOneSimulationAndTellTheRest(t *testing.T) {
	r, state, c := simRig(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var started, ignored int
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, body := do(t, c, "POST", r.srv.URL+"/api/simulation/start", `{"rate":2}`, post)
			var got struct{ Started, Running bool }
			_ = json.Unmarshal([]byte(body), &got)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case res.StatusCode == http.StatusOK && got.Started && got.Running:
				started++
			case res.StatusCode == http.StatusOK && !got.Started && got.Running:
				ignored++
			default:
				t.Errorf("start: %d %s", res.StatusCode, body)
			}
		}()
	}
	wg.Wait()
	if started != 1 || ignored != 11 {
		t.Errorf("%d started and %d ignored, want 1 and 11", started, ignored)
	}
	if running, _ := state.Running(context.Background()); !running {
		t.Error("the record does not say running")
	}
}

func TestTheStopButtonWritesTheRecordToo(t *testing.T) {
	r, state, c := simRig(t)
	do(t, c, "POST", r.srv.URL+"/api/simulation/start", `{"rate":2}`, post)
	if res, _ := do(t, c, "POST", r.srv.URL+"/api/simulation/stop", "", post); res.StatusCode != http.StatusOK {
		t.Fatalf("stop: %d", res.StatusCode)
	}
	if running, _ := state.Running(context.Background()); running {
		t.Error("the Stop button left the record running")
	}
	if r.svc.State().Sim.Running {
		t.Error("the engine is running")
	}
}

func TestAStartFailsClosedWithAMessageWhenTheStateTableIsUnreachable(t *testing.T) {
	r, state, c := simRig(t)
	state.Err = errors.New("operation error DynamoDB: UpdateItem, https response error: connection refused")
	res, body := do(t, c, "POST", r.srv.URL+"/api/simulation/start", `{"rate":2}`, post)
	var got struct{ Error string }
	_ = json.Unmarshal([]byte(body), &got)
	// A fixed sentence the page can show: the cause is the store's to log, not the client's to read.
	if res.StatusCode != http.StatusServiceUnavailable || !strings.Contains(got.Error, "not started") || strings.Contains(got.Error, "connection refused") {
		t.Fatalf("%d %s, want 503 and a fixed message the page can show", res.StatusCode, body)
	}
	if r.svc.State().Sim.Running {
		t.Error("a simulation started that could not be recorded")
	}
	state.Err = nil
	if res, _ := do(t, c, "POST", r.srv.URL+"/api/simulation/start", `{"rate":2}`, post); res.StatusCode != http.StatusOK || !r.svc.State().Sim.Running {
		t.Errorf("start once the table is back: %d", res.StatusCode)
	}
}

func TestARateFromALosingStartIsNotApplied(t *testing.T) {
	r, _, c := simRig(t)
	do(t, c, "POST", r.srv.URL+"/api/simulation/start", `{"rate":3}`, post)
	do(t, c, "POST", r.srv.URL+"/api/simulation/start", `{"rate":120}`, post)
	if got := r.svc.State().Sim.Rate; got != 3 {
		t.Errorf("rate = %v, want the winner's 3", got)
	}
}
