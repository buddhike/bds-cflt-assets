package server

// Launchpad's control hook (demos/launchpad/docs/specs/001_design.md, "Control hook"). A
// running demo takes commands from Launchpad on POST /control. The route is outside the
// cookie gate, as /shutdown is for the demos that have one, and takes only its own bearer
// token: not the access token, which opens the UI.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
)

const (
	// maxControlRequest is all the route reads of a request: more is refused with 413 before it is
	// decoded. It has room for a body of the most the spec allows, written with escapes.
	maxControlRequest = 16 << 10
	// maxControlBodyField is what a command's body may be, in bytes, as it is decoded: what the
	// JSON spent on escapes does not count.
	maxControlBodyField = 4096
)

// controlCode is the shape of a command's name: letters and digits, starting with a letter.
var controlCode = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,63}$`)

// controlResult is what a command that worked answers: status is "applied", or "noop" when
// there was nothing to do.
type controlResult struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

// invalidBodyError is what a command returns for a body it does not accept. Its text is written by
// the command and says nothing but why, so it may go to the caller.
type invalidBodyError struct{ msg string }

func (e *invalidBodyError) Error() string { return e.msg }

func invalidBody(msg string) error { return &invalidBodyError{msg} }

// errStopNotRecorded is what a stop returns when the engine stopped but the state table could not
// be told.
var errStopNotRecorded = errors.New("the simulation stopped but the state table was not updated")

// controlMessage is what the caller reads of a command that failed: one fixed sentence for each
// error listed here. It never carries the error's own text, which for an SDK error names the
// account's resources. That goes to the log, and anything not listed is "The command failed."
func controlMessage(err error) string {
	switch {
	case errors.Is(err, errStopNotRecorded):
		return "The simulation stopped, but the table that records it could not be updated. Send the command again."
	case errors.Is(err, ErrClosed):
		return "The demo is shutting down."
	default:
		return "The command failed."
	}
}

// controlCommands is the table of commands. A new code is one more entry. A command is
// idempotent: asked twice, the second is a noop.
var controlCommands = map[string]func(s *Service, body string) (controlResult, error){
	"SetSimulatorState": (*Service).setSimulatorState,
}

// setSimulatorState stops every simulation, by the path of the Stop button: the engine stops,
// then the table says so. Only Stopped is accepted, because starting is a person's action.
func (s *Service) setSimulatorState(body string) (controlResult, error) {
	if body != "Stopped" {
		return controlResult{}, invalidBody("SetSimulatorState accepts only Stopped. Starting a simulation is the user's action.")
	}
	changed, err := s.StopSimulation()
	if errors.Is(err, ErrState) {
		return controlResult{}, errStopNotRecorded
	}
	if err != nil {
		return controlResult{}, err
	}
	if !changed {
		return controlResult{Status: "noop", Message: "No simulation was running."}, nil
	}
	return controlResult{Status: "applied", Message: "The simulation is stopped."}, nil
}

// bearerOK reports whether the request carries the control token, in constant time.
func (s *Service) bearerOK(r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && s.cfg.ControlToken != "" && equal(token, s.cfg.ControlToken)
}

// handleControl answers Launchpad. It logs one line for each call: the code and what came of
// it. The token and the body are never logged, and nor is anything the caller sent but a code
// that has the shape of one.
func (s *Service) handleControl(w http.ResponseWriter, r *http.Request) {
	if !s.bearerOK(r) {
		s.log.Warn("Control request refused", "outcome", "unauthorized")
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	// refuse answers a request the demo will not run, and says so in the log. code is empty until
	// the request has been read far enough to have one.
	refuse := func(status int, code, reason, message string) {
		attrs := []any{"outcome", "refused", "reason", reason}
		if code != "" {
			attrs = append([]any{"code", code}, attrs...)
		}
		s.log.Warn("Control request refused", attrs...)
		out := map[string]string{"error": reason}
		if message != "" {
			out["message"] = message
		}
		writeJSON(w, status, out)
	}

	// The whole request is read first, through the limit, so that one that is too large is
	// refused as that, and not as whatever its first bytes happen to look like.
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxControlRequest))
	if err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			refuse(http.StatusRequestEntityTooLarge, "", "request_too_large", "")
			return
		}
		refuse(http.StatusBadRequest, "", "malformed_request", "")
		return
	}
	// One JSON object and nothing after it. A field the demo does not know is ignored, so a newer
	// Launchpad may add one.
	var req struct {
		Code string `json:"code"`
		Body string `json:"body"`
	}
	if err := json.Unmarshal(raw, &req); err != nil || !controlCode.MatchString(req.Code) {
		refuse(http.StatusBadRequest, "", "malformed_request", "")
		return
	}
	if len(req.Body) > maxControlBodyField {
		refuse(http.StatusBadRequest, req.Code, "invalid_body", "The body is longer than 4096 bytes.")
		return
	}
	cmd, ok := controlCommands[req.Code]
	if !ok {
		refuse(http.StatusNotImplemented, req.Code, "unknown_command", "")
		return
	}
	res, err := cmd(s, req.Body)
	var bad *invalidBodyError
	switch {
	case errors.As(err, &bad):
		refuse(http.StatusBadRequest, req.Code, "invalid_body", bad.msg)
	case err != nil:
		// 500, not 502 to 504: those mean "nobody answered" to Launchpad, and this demo did. What
		// the caller reads is fixed. The error itself is for the log.
		s.log.Error("Control command", "code", req.Code, "outcome", "failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": controlMessage(err)})
	default:
		s.log.Info("Control command", "code", req.Code, "outcome", res.Status)
		writeJSON(w, http.StatusOK, res)
	}
}
