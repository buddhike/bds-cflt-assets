// Package control is what Launchpad's API and its runner agree on about the control hook: which commands
// may be sent, the event that carries one to the runner, and the answer that comes back. See "Control hook"
// in docs/specs/001_design.md.
//
// The runner calls the demo, because only the runner decrypts the stored hook. The API asks the runner
// synchronously and turns its answer into an HTTP answer.
package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"launchpad/internal/apperr"
	"launchpad/internal/services"
)

// The one command Launchpad sends. Starting is a user's action in the demo, so it is not one.
const (
	SetSimulatorState = "SetSimulatorState"
	Stopped           = "Stopped"
)

// MaxMessage is how much of a demo's own message is passed on, in characters.
const MaxMessage = 200

// MaxBodyBytes is the longest body a command may have, which is what a demo accepts: it answers 400 invalid_body to
// a longer one, and 413 to a request of more than 16 KiB before it reads it. Launchpad sends only the body
// Stopped, so it is far inside both.
const MaxBodyBytes = 4096

// Command is what is sent to a demo.
type Command struct {
	Code string `json:"code"`
	Body string `json:"body"`
}

// Validate refuses every command but SetSimulatorState with the body Stopped, with a 400 invalid_command.
// It is checked in the API and again in the runner, before a demo is called.
func (c Command) Validate() error {
	if c.Code != SetSimulatorState || c.Body != Stopped || len(c.Body) > MaxBodyBytes {
		return apperr.BadRequest("invalid_command", "Launchpad can only send the command to stop simulations")
	}
	return nil
}

// Outcomes of a command. Done means the demo applied it.
const (
	Done             = "done"
	NotDeployed      = "not_deployed"
	NotControllable  = "not_controllable"  // not running or update_failed, so a run may be in flight
	NoHook           = "no_hook"           // the instance has no stored hook: it was launched before this release
	NotSupported     = "not_supported"     // the demo answered 501: it does not know the command
	InvalidCommand   = "invalid_command"   // not the one command Launchpad sends
	DemoFailed       = "demo_failed"       // the demo answered 500: it tried and failed
	Rejected         = "rejected"          // 400, 401, a redirect or anything else: the demo and Launchpad disagree
	Unreachable      = "unreachable"       // no answer, 502, 503, 504 or a timeout
	CouldNotBeSent   = "could_not_be_sent" // the stored hook is unusable, or the runner failed
	statusApplied    = "applied"
	statusNoop       = "noop"
	unreachableText  = "The demo did not answer"
	disagreementText = "The demo did not accept the command. It and Launchpad disagree about it"
)

// Reply is the runner's answer to a control event.
type Reply struct {
	Outcome string `json:"outcome"`
	// Status and Message are the demo's own, for Done, and its error for DemoFailed. Message is cut to MaxMessage.
	Status  string `json:"status,omitempty"`
	Message string `json:"message,omitempty"`
}

// ValidStatus reports whether a demo's status is one a 200 may carry.
func ValidStatus(status string) bool { return status == statusApplied || status == statusNoop }

// Clip cuts a message the demo wrote to MaxMessage characters and takes the control characters out,
// so that a demo cannot put a line break or a terminal sequence in what the admin reads.
func Clip(s string) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > MaxMessage {
		s = string([]rune(s)[:MaxMessage])
	}
	return s
}

// Result is what the API answers when the demo applied the command.
type Result struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

// Result is the demo's answer to a command it applied.
func (r Reply) Result() Result { return Result{Status: r.Status, Message: Clip(r.Message)} }

// Err is nil for a command the demo applied, and otherwise the failure the API answers with.
func (r Reply) Err() error {
	switch r.Outcome {
	case Done:
		if ValidStatus(r.Status) {
			return nil
		}
		return apperr.New(http.StatusBadGateway, "control_failed", disagreementText)
	case NotDeployed:
		return apperr.NotFound("The demo is not deployed")
	case NotControllable:
		return apperr.Conflict("not_controllable", "The demo is not running, so it cannot be sent a command now")
	case NoHook:
		return apperr.Conflict("control_not_supported", "This demo was launched before it could be stopped from here. Update it first")
	case NotSupported:
		return apperr.Conflict("control_not_supported", "This demo does not support that command")
	case InvalidCommand:
		return apperr.BadRequest("invalid_command", "Launchpad can only send the command to stop simulations")
	case DemoFailed:
		text := "The demo could not carry out the command"
		if msg := Clip(r.Message); msg != "" {
			text += ": " + msg
		}
		return apperr.New(http.StatusBadGateway, "control_failed", text)
	case Unreachable:
		return apperr.New(http.StatusBadGateway, "control_unreachable", unreachableText)
	case Rejected:
		return apperr.New(http.StatusBadGateway, "control_failed", disagreementText)
	default:
		return apperr.New(http.StatusBadGateway, "control_failed", "Launchpad could not send the command")
	}
}

// Request is what the runner is invoked with for a command. It is also the shape of the runner's event,
// which has more fields for a run: a runner reads its own copy.
type Request struct {
	DemoID   string  `json:"demoId"`
	Instance string  `json:"instance"`
	Control  Command `json:"control"`
}

type response struct {
	Result  string `json:"result"`
	Control *Reply `json:"control"`
}

// Send asks the runner to send cmd to the demo and returns what came of it. It waits at most
// services.SyncBudget. A runner that does not answer in time is Unreachable, and one that fails, or
// answers with something that is not a reply, is CouldNotBeSent. The error is only for a problem in this
// call: a failure of the demo is in the Reply.
func Send(ctx context.Context, svc *services.Services, demo, instance string, cmd Command) (Reply, error) {
	payload, err := json.Marshal(Request{DemoID: demo, Instance: instance, Control: cmd})
	if err != nil {
		return Reply{}, fmt.Errorf("encode the control event: %w", err)
	}
	raw, err := svc.Lambda.InvokeSync(ctx, svc.Settings.RunnerFunction, payload)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || timedOut(err) {
			svc.Log.Warn("The runner did not answer a control command in time", "demo", demo, "instance", instance)
			return Reply{Outcome: Unreachable}, nil
		}
		// What the runner printed can hold anything it knew, so it is not passed on.
		svc.Log.Error("The runner could not be asked to send a control command", "demo", demo, "instance", instance, "error", err)
		return Reply{Outcome: CouldNotBeSent}, nil
	}
	var out response
	if err := json.Unmarshal(raw, &out); err != nil || out.Control == nil {
		svc.Log.Error("The runner answered a control command with something that is not a reply", "demo", demo, "instance", instance)
		return Reply{Outcome: CouldNotBeSent}, nil
	}
	return *out.Control, nil
}

func timedOut(err error) bool {
	var t interface{ Timeout() bool }
	return errors.As(err, &t) && t.Timeout()
}
