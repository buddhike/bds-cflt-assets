package server

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
)

// Launchpad's control hook (demos/launchpad/docs/specs/001_design.md, "Control hook"): a running
// demo takes a command from Launchpad. Today there is one, and it stops the simulations without
// a teardown: a billed load nobody is watching should not need one.
//
//	POST /control   Authorization: Bearer <control token>   {"code": "SetSimulatorState", "body": "Stopped"}
//
// The route is outside the cookie gate, as the workers' heartbeat is, and takes only the bearer
// token, compared in constant time. Unlike /internal/*, it is reachable through CloudFront: that
// is how Launchpad, which is not in the demo's VPC, reaches it. The control token is its own
// secret: a leaked one can stop the simulations and do nothing else.

const (
	// ControlPath is the route Launchpad posts commands to.
	ControlPath = "/control"
	// maxControlRequest is the most the route reads of a request: 16 KiB, a command's body field at
	// its largest and the room for what the JSON adds (escapes, the code, fields a newer Launchpad
	// may send). More is 413, and is never decoded.
	maxControlRequest = 16 << 10
	// maxControlBodyField is the longest a command's body may be, in bytes once decoded: 4 KiB. A
	// longer one is 400 invalid_body, whatever the command.
	maxControlBodyField = 4 << 10
)

// codePattern is what a command code looks like (the contract's).
var codePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,63}$`)

// Errors a command answers with. Their text is the code the answer carries.
var (
	// ErrInvalidBody is a body that is not valid for the command: 400 invalid_body.
	ErrInvalidBody = errors.New("invalid_body")
	// ErrUnknownCommand is a code this demo does not have: 501 unknown_command. A newer Launchpad
	// can add codes without breaking an older demo.
	ErrUnknownCommand = errors.New("unknown_command")
)

// ControlAnswer is what a command did: Status is "applied" or "noop" (there was nothing to do).
type ControlAnswer struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

// Status values of a ControlAnswer.
const (
	StatusApplied = "applied"
	StatusNoop    = "noop"
)

// command runs one code. It returns ErrInvalidBody for a body it does not accept.
type command func(s *Service, body string) (ControlAnswer, error)

// commands is the table of commands: a new code is one entry. Launchpad sends only the ones it
// knows, and checks the code and the body itself before it calls a demo.
var commands = map[string]command{
	"SetSimulatorState": (*Service).setSimulatorState,
}

// controlRequest is the body of the request. Fields this demo does not know are ignored, so a
// newer Launchpad can add one without this demo answering 400 where the others answer 200.
type controlRequest struct {
	Code string `json:"code"`
	Body string `json:"body"`
}

// Control runs the command code with body, as the hook does.
func (s *Service) Control(code, body string) (ControlAnswer, error) {
	run, ok := commands[code]
	if !ok {
		return ControlAnswer{}, ErrUnknownCommand
	}
	return run(s, body)
}

// setSimulatorState is the one command. Only "Stopped" is accepted: starting is a person's
// action, in the demo. It stops the live events and every query scenario by the same path as the
// Stop buttons, and leaves the catalogue load alone (that is seeding the table, not simulating).
// Sent twice, the second is a noop.
func (s *Service) setSimulatorState(body string) (ControlAnswer, error) {
	if body != "Stopped" {
		return ControlAnswer{}, ErrInvalidBody
	}
	events, queries := s.StopSimulation()
	stopped := stoppedNames(events, queries)
	if len(stopped) == 0 {
		return ControlAnswer{Status: StatusNoop, Message: "Nothing was running: the inventory events and the queries were already stopped."}, nil
	}
	msg := "Stopped " + strings.Join(stopped, " and ") + "."
	s.mu.Lock()
	loading := s.seed.active && !s.seedFinishedLocked()
	s.mu.Unlock()
	if loading {
		msg += " The catalogue load is not a simulation and carries on."
	}
	return ControlAnswer{Status: StatusApplied, Message: msg}, nil
}

func (s *Service) handleControl(w http.ResponseWriter, r *http.Request) {
	// Never cached or shared, whatever the proxies in front do with a POST.
	w.Header().Set("Cache-Control", "no-store")
	if s.o.ControlToken == "" || !bearer(r, s.o.ControlToken) {
		writeError(w, http.StatusUnauthorized, errors.New("not allowed"))
		return
	}
	// The request is limited as it is read: more than 16 KiB is 413 and is never decoded.
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxControlRequest))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "too_large", "message": fmt.Sprintf("a request is at most %d bytes", maxControlRequest)})
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request", "message": "the request could not be read"})
		}
		return
	}
	var req controlRequest
	if err := lenientJSON(b, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request", "message": "the request is not JSON of the shape {code, body}"})
		return
	}
	if !codePattern.MatchString(req.Code) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request", "message": "the code is not a command code"})
		return
	}
	if len(req.Body) > maxControlBodyField {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_body", "message": fmt.Sprintf("a body is at most %d bytes", maxControlBodyField)})
		return
	}
	ans, err := s.Control(req.Code, req.Body)
	switch {
	case errors.Is(err, ErrUnknownCommand):
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "unknown_command", "message": "this demo has no such command"})
	case errors.Is(err, ErrInvalidBody):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_body", "message": "that body is not valid for " + req.Code})
	case err != nil:
		// The demo tried and failed. The cause is in the log, not in the answer.
		slog.Error("A control command failed", "code", req.Code, "error", oneLine(err.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "the command could not be applied; see the demo's log"})
	default:
		slog.Info("A control command was applied", "code", req.Code, "status", ans.Status)
		writeJSON(w, http.StatusOK, ans)
	}
}
