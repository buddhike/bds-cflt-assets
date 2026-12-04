package control_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"

	"launchpad/internal/apperr"
	"launchpad/internal/control"
	"launchpad/internal/services"
	"launchpad/internal/testenv"
)

var ctx = context.Background()

func TestOnlyTheStopCommandIsValid(t *testing.T) {
	valid := control.Command{Code: "SetSimulatorState", Body: "Stopped"}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []control.Command{
		{Code: "SetSimulatorState", Body: "Started"},
		{Code: "SetSimulatorState", Body: ""},
		{Code: "SetSimulatorState", Body: "stopped"},
		{Code: "SetSimulatorState", Body: "Stopped "},
		{Code: "SetSimulatorState", Body: `{"state":"Stopped"}`},
		{Code: "setsimulatorstate", Body: "Stopped"},
		{Code: "SetSimulatorState ", Body: "Stopped"},
		{Code: "Reboot", Body: "Stopped"},
		{Code: "", Body: ""},
		{Code: "SetSimulatorState\n", Body: "Stopped"},
	} {
		err := c.Validate()
		if e, ok := apperr.As(err); !ok || e.Status != 400 || e.Code != "invalid_command" {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

func TestEachOutcomeIsTheAnswerTheDesignGives(t *testing.T) {
	long := strings.Repeat("x", 300)
	cases := []struct {
		reply  control.Reply
		status int
		code   string
	}{
		{control.Reply{Outcome: "done", Status: "applied", Message: "Stopped 2 simulations"}, 0, ""},
		{control.Reply{Outcome: "done", Status: "noop", Message: "Nothing was running"}, 0, ""},
		{control.Reply{Outcome: "done", Status: "weird"}, 502, "control_failed"},
		{control.Reply{Outcome: "done"}, 502, "control_failed"},
		{control.Reply{Outcome: "not_deployed"}, 404, "not_found"},
		{control.Reply{Outcome: "not_controllable"}, 409, "not_controllable"},
		{control.Reply{Outcome: "no_hook"}, 409, "control_not_supported"},
		{control.Reply{Outcome: "not_supported"}, 409, "control_not_supported"},
		{control.Reply{Outcome: "invalid_command"}, 400, "invalid_command"},
		{control.Reply{Outcome: "demo_failed", Message: "the engine did not stop"}, 502, "control_failed"},
		{control.Reply{Outcome: "rejected"}, 502, "control_failed"},
		{control.Reply{Outcome: "could_not_be_sent"}, 502, "control_failed"},
		{control.Reply{Outcome: "unreachable"}, 502, "control_unreachable"},
		{control.Reply{Outcome: "something new"}, 502, "control_failed"},
		{control.Reply{Outcome: "demo_failed", Message: long}, 502, "control_failed"},
	}
	for _, c := range cases {
		err := c.reply.Err()
		if c.status == 0 {
			if err != nil {
				t.Errorf("%+v: %v", c.reply, err)
			}
			continue
		}
		e, ok := apperr.As(err)
		if !ok || e.Status != c.status || e.Code != c.code {
			t.Errorf("%+v: %v", c.reply, err)
		}
	}
}

func TestADemosMessageIsCutToTwoHundredCharactersAndHasNoControlCharacters(t *testing.T) {
	err := control.Reply{Outcome: "demo_failed", Message: strings.Repeat("é", 300)}.Err()
	text := err.Error()
	prefix := "The demo could not carry out the command: "
	if !strings.HasPrefix(text, prefix) || len([]rune(strings.TrimPrefix(text, prefix))) != 200 {
		t.Fatalf("%d characters of the message: %q", len([]rune(strings.TrimPrefix(text, prefix))), text)
	}
	got := control.Clip("line one\nline two\x1b[31m red\r\x00 end \xff")
	if strings.ContainsAny(got, "\n\r\x00\x1b") || !strings.Contains(got, "line one") {
		t.Fatalf("%q", got)
	}
	if res := (control.Reply{Outcome: "done", Status: "applied", Message: strings.Repeat("y", 500)}).Result(); len(res.Message) != 200 || res.Status != "applied" {
		t.Fatalf("%+v", res)
	}
}

func asker(t *testing.T, env *testenv.Env, answer func(payload []byte) ([]byte, error)) {
	t.Helper()
	env.Lambda.Sync = func(_ context.Context, fn string, payload []byte) ([]byte, error) {
		if fn != "launchpad-runner" {
			t.Errorf("function %q", fn)
		}
		return answer(payload)
	}
}

func TestSendInvokesTheRunnerSynchronouslyWithTheCommandAndReadsTheReply(t *testing.T) {
	env := testenv.New(t)
	asker(t, env, func(payload []byte) ([]byte, error) {
		var got map[string]any
		_ = json.Unmarshal(payload, &got)
		c, _ := got["control"].(map[string]any)
		if got["demoId"] != "pims" || got["instance"] != "default" || c["code"] != "SetSimulatorState" || c["body"] != "Stopped" {
			t.Errorf("payload %s", payload)
		}
		if _, hasRun := got["runId"]; hasRun {
			t.Errorf("a control event carries a run id: %s", payload)
		}
		return []byte(`{"result":"control","control":{"outcome":"done","status":"noop","message":"Nothing was running"}}`), nil
	})
	reply, err := control.Send(ctx, env.Services, "pims", "default", control.Command{Code: "SetSimulatorState", Body: "Stopped"})
	if err != nil || reply.Outcome != "done" || reply.Status != "noop" {
		t.Fatalf("%+v, %v", reply, err)
	}
	if calls := env.Lambda.SyncCalls(); len(calls) != 1 || calls[0].Type != "RequestResponse" {
		t.Fatalf("calls %+v", calls)
	}
	if len(env.Lambda.Calls()) != 0 {
		t.Fatal("an asynchronous invoke was made")
	}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestARunnerThatDoesNotAnswerInTimeIsUnreachable(t *testing.T) {
	for name, err := range map[string]error{
		"a deadline":        context.DeadlineExceeded,
		"a wrapped one":     errors.Join(errors.New("invoke: x"), context.DeadlineExceeded),
		"a network timeout": &net.OpError{Op: "read", Err: timeoutError{}},
		"a cancel":          context.Canceled,
	} {
		env := testenv.New(t)
		env.Lambda.SyncErr = err
		reply, sendErr := control.Send(ctx, env.Services, "pims", "default", control.Command{Code: "SetSimulatorState", Body: "Stopped"})
		if sendErr != nil || reply.Outcome != "unreachable" {
			t.Errorf("%s: %+v, %v", name, reply, sendErr)
		}
	}
}

func TestARunnerThatFailsOrAnswersNonsenseIsCouldNotBeSentAndItsTextIsNotPassedOn(t *testing.T) {
	for name, answer := range map[string]func([]byte) ([]byte, error){
		"a function error":   func([]byte) ([]byte, error) { return nil, services.ErrFunction },
		"another error":      func([]byte) ([]byte, error) { return nil, errors.New("AccessDenied secret detail") },
		"not JSON":           func([]byte) ([]byte, error) { return []byte("<html>"), nil },
		"no control section": func([]byte) ([]byte, error) { return []byte(`{"result":"resumed"}`), nil },
		"null":               func([]byte) ([]byte, error) { return []byte(`null`), nil },
	} {
		env := testenv.New(t)
		asker(t, env, answer)
		reply, err := control.Send(ctx, env.Services, "pims", "default", control.Command{Code: "SetSimulatorState", Body: "Stopped"})
		if err != nil || reply.Outcome != "could_not_be_sent" {
			t.Errorf("%s: %+v, %v", name, reply, err)
		}
		if got := reply.Err().Error(); strings.Contains(got, "secret detail") {
			t.Errorf("%s: %q", name, got)
		}
	}
}
