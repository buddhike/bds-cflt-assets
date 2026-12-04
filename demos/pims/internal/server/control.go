package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"time"

	"pims/internal/pipeline"
)

// The control hook: Launchpad's way to give a running demo a command, for example to stop a
// simulation that is costing money without tearing the demo down. The contract is in
// demos/launchpad/docs/specs, "Control hook".

const (
	// controlMaxRequest is how much of a request is read, JSON and all. More is refused with 413
	// before anything is decoded.
	controlMaxRequest = 16 << 10
	// controlMaxBody is the most the command's body field may hold, in bytes, as the contract
	// says. More is 400 invalid_body, for any command.
	controlMaxBody = 4 << 10
)

// controlDeadline (a variable for tests) is how long a command may take. Launchpad waits 10
// seconds and reports "the demo did not answer" after that, so the demo answers a little sooner,
// with a 500: it tried, and did not finish.
var controlDeadline = 9 * time.Second

var controlCode = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,63}$`)

// controlResult is what a command that worked answers.
type controlResult struct {
	// Status is "applied", or "noop" when there was nothing to do.
	Status  string `json:"status"`
	Message string `json:"message"`
}

// errControlTimeout is the answer to a command that did not finish within controlDeadline.
var errControlTimeout = errors.New("the command did not finish in time")

// errInvalidBody is what a command returns for a body it does not accept.
var errInvalidBody = errors.New("the body is not valid for this command")

// commands is the table of what Launchpad can ask for. A new code is one entry: a function
// that takes the command's body and either does it, idempotently, or says why it cannot.
var commands = map[string]func(s *Service, body string) (controlResult, error){
	"SetSimulatorState": (*Service).setSimulatorState,
}

// setSimulatorState stops the simulation. Only "Stopped" is accepted: starting a billed
// simulation is something a person chooses in the demo, never something Launchpad does.
func (s *Service) setSimulatorState(body string) (controlResult, error) {
	if body != "Stopped" {
		return controlResult{}, errInvalidBody
	}
	// The same call as the Stop button, so the engine stops and then running=false is written.
	was, err := s.StopSimulation()
	switch {
	case errors.Is(err, pipeline.ErrNotReady), errors.Is(err, pipeline.ErrClosed):
		// Setup has not got as far as a simulator, or the demo is shut down: nothing runs.
		return controlResult{"noop", "No simulation was running"}, nil
	case err != nil:
		return controlResult{}, err
	case !was:
		return controlResult{"noop", "No simulation was running"}, nil
	}
	return controlResult{"applied", "The simulation was stopped"}, nil
}

// controlFailure is what a failed command tells Launchpad: one of this server's own fixed
// sentences, or a generic one. It never carries an error's text through, which could be an AWS
// error naming the role, the account and the table.
func controlFailure(err error) string {
	switch {
	case errors.Is(err, pipeline.ErrStateNotRecorded):
		return pipeline.ErrStateNotRecorded.Error()
	case errors.Is(err, errControlTimeout):
		return errControlTimeout.Error()
	}
	return "the command failed"
}

func controlError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"error": code, "message": message})
}

func (s *Service) handleControl(w http.ResponseWriter, r *http.Request) {
	// The token first, so a caller without it cannot make the demo read anything.
	if !bearerIs(r, s.cfg.ControlToken) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		controlError(w, http.StatusUnauthorized, "unauthorized", "the control token is required")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, controlMaxRequest))
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		controlError(w, http.StatusRequestEntityTooLarge, "too_large", "the request is larger than 16 KiB")
		return
	case err != nil:
		controlError(w, http.StatusBadRequest, "invalid_request", "the request could not be read")
		return
	}
	// Fields it does not know are ignored, so a newer Launchpad can add one without breaking this
	// demo. Unmarshal, not a Decoder: it refuses anything after the object, a closing brace
	// included, which a Decoder's More() would let by.
	var req struct {
		Code string `json:"code"`
		Body string `json:"body"`
	}
	if err := json.Unmarshal(raw, &req); err != nil || !controlCode.MatchString(req.Code) {
		controlError(w, http.StatusBadRequest, "invalid_request", `the request must be {"code": "...", "body": "..."}`)
		return
	}
	if len(req.Body) > controlMaxBody {
		controlError(w, http.StatusBadRequest, "invalid_body", "the body is longer than 4096 bytes")
		return
	}
	command, ok := commands[req.Code]
	if !ok {
		controlError(w, http.StatusNotImplemented, "unknown_command", "this demo does not know that command")
		return
	}
	// The command runs on its own goroutine so that a slow one cannot hold the answer past the
	// deadline. Commands are idempotent, so one that finishes after the answer was given is safe.
	type outcome struct {
		res controlResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := command(s, req.Body)
		done <- outcome{res, err}
	}()
	timer := time.NewTimer(controlDeadline)
	defer timer.Stop()
	var out outcome
	select {
	case out = <-done:
	case <-timer.C:
		out.err = errControlTimeout
	}
	res, err := out.res, out.err
	switch {
	case errors.Is(err, errInvalidBody):
		controlError(w, http.StatusBadRequest, "invalid_body", err.Error())
	case err != nil:
		// 500, never 502, 503 or 504: those mean nobody answered, and this demo did. The cause goes
		// to the process log; Launchpad shows the answer to an administrator, so it is a fixed sentence.
		s.private.Warn("A control command failed", "code", req.Code, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": controlFailure(err)})
	default:
		s.log.Info("A control command was handled", "code", req.Code, "status", res.Status)
		writeJSON(w, http.StatusOK, res)
	}
}
