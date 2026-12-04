package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/kms"

	"launchpad/internal/control"
	"launchpad/internal/credentials"
	"launchpad/internal/runs"
	"launchpad/internal/terraform"
)

const (
	// controlOutput is the optional output through which a running demo takes commands. Its value is JSON, in the
	// shape of the shutdown output: {"url": "https://...", "token": "..."}.
	controlOutput = "launchpad_control"

	// DefaultControlTimeout is how long a control request may take.
	DefaultControlTimeout = 10 * time.Second
)

// controlContext binds the stored hook to its instance, so that a ciphertext copied to another item does not decrypt.
func controlContext(t runs.Target) map[string]string {
	return map[string]string{"launchpad:demo": t.Demo, "launchpad:instance": t.ID()}
}

// minControlToken is the shortest token a control hook may have. The demo makes it with random_password, which is
// far longer. The shutdown hook has no such rule, for the demos that already have one.
const minControlToken = 16

// parseControlHook is parseHook with the rule for a control token.
func parseControlHook(raw string) (hook, error) {
	h, err := parseHook(raw)
	if err != nil {
		return hook{}, err
	}
	if len(h.Token) < minControlToken {
		return hook{}, fmt.Errorf("the token is under %d characters", minControlToken)
	}
	return h, nil
}

// controlReadAttempts is how many times the control output is read before it is given up on.
const controlReadAttempts = 3

// readControl reads the demo's control output. read is false if Terraform could not read it at all, after
// controlReadAttempts tries, which is not the same as a demo with no hook.
func (a *slice) readControl(ctx context.Context, tf *terraform.Terraform, creds *credentials.Credentials) (value string, read bool, err error) {
	for attempt := 1; attempt <= controlReadAttempts; attempt++ {
		value, read, rerr := readOutputChecked(ctx, tf, creds, controlOutput, false)
		if rerr == nil && read {
			return value, true, nil
		}
		if attempt < controlReadAttempts {
			select {
			case <-ctx.Done():
				return "", false, ctx.Err()
			case <-time.After(a.OutputBackoff):
			}
		}
	}
	return "", false, nil
}

// storeControl reads the demo's launchpad_control output after a successful apply and returns it encrypted,
// ready to be stored on the instance.
//
//   - It returns nil if the demo has no usable hook, and says why in the log: the instance then keeps no hook, and
//     an old one is removed. That is a demo that prints nothing, or a value that is not https, has no token, or
//     has a token that is too short.
//   - If Terraform cannot read the output at all, after a few tries, it returns keep: the hook the instance
//     had is left as it is, and the log says so. A bad moment of the state backend is not a reason to lose a hook
//     that works.
//
// The token is hidden from the log before anything is written about it, and is never logged.
func (a *slice) storeControl(ctx context.Context, tf *terraform.Terraform, creds *credentials.Credentials, t runs.Target) (cipher []byte, keep bool, err error) {
	svc := a.Svc
	raw, read, err := a.readControl(ctx, tf, creds)
	if err != nil {
		return nil, false, err
	}
	if !read {
		a.tail.Add("Launchpad: could not read the " + controlOutput + " output, so the control hook the instance had is left as it is")
		svc.Log.Warn("Could not read the control output, so the stored hook is kept", "demo", a.ev.DemoID, "instance", t.ID())
		return nil, true, nil
	}
	if raw == "" {
		a.tail.Add("Launchpad: the demo declares " + controlOutput + " but prints no value for it, so simulations cannot be stopped from Launchpad")
		return nil, false, nil
	}
	h, err := parseControlHook(raw)
	if err != nil {
		a.tail.Add("Launchpad: not storing the control hook, because the " + controlOutput + " output is unusable: " + err.Error())
		svc.Log.Warn("Unusable control output", "demo", a.ev.DemoID, "instance", t.ID(), "problem", err.Error())
		return nil, false, nil
	}
	a.tail.Redact(h.Token)
	plain, err := json.Marshal(h)
	if err != nil {
		return nil, false, err
	}
	enc, err := svc.KMS.Encrypt(ctx, &kms.EncryptInput{
		KeyId:             &svc.Settings.KMSKeyID,
		Plaintext:         plain,
		EncryptionContext: controlContext(t),
	})
	if err != nil {
		// KMS's own words can hold account details, and the person sees the error.
		svc.Log.Error("Could not encrypt the control hook", "demo", a.ev.DemoID, "instance", t.ID(), "error", err)
		return nil, false, failure("Could not store the demo's control hook. Retry")
	}
	a.tail.Add("Launchpad: stored the demo's control hook")
	return enc.CiphertextBlob, false, nil
}

// Control sends a command to a running demo and says what came of it. It never changes the instance's status
// and never writes to the table.
//
// It does nothing unless the instance is running or its update failed, which is when no run is in flight, and
// it refuses every command but the one Launchpad sends. It decrypts the stored hook, which only the runner may
// do, and calls the demo with the shared client: HTTPS only, no redirect, 10 seconds. An error is only for
// Launchpad's own failure to read the instance. Whatever the demo does is in the Reply.
//
// The token is in no log and no reply, and neither is the demo's address.
func (r *Runner) Control(ctx context.Context, ev Event) (control.Reply, error) {
	svc := r.Svc
	target := ev.Target()
	if ev.Control == nil {
		return control.Reply{Outcome: control.InvalidCommand}, nil
	}
	cmd := *ev.Control
	if cmd.Validate() != nil {
		return control.Reply{Outcome: control.InvalidCommand}, nil
	}
	state, err := runs.GetRaw(ctx, svc, target)
	if err != nil {
		return control.Reply{}, err
	}
	switch {
	case state == nil:
		return control.Reply{Outcome: control.NotDeployed}, nil
	case !state.Controllable():
		return control.Reply{Outcome: control.NotControllable}, nil
	case len(state.ControlCipher) == 0:
		return control.Reply{Outcome: control.NoHook}, nil
	}

	h, err := r.storedHook(ctx, state, target)
	if err != nil {
		svc.Log.Error("The stored control hook cannot be used", "demo", ev.DemoID, "instance", target.ID(), "error", err)
		return control.Reply{Outcome: control.CouldNotBeSent}, nil
	}
	reply := r.sendCommand(ctx, h, cmd)
	svc.Log.Info("Sent a control command", "demo", ev.DemoID, "instance", target.ID(), "outcome", reply.Outcome)
	return reply, nil
}

// storedHook decrypts the hook of an instance and checks it again: https only, with a token.
func (r *Runner) storedHook(ctx context.Context, state *runs.State, t runs.Target) (hook, error) {
	svc := r.Svc
	dec, err := svc.KMS.Decrypt(ctx, &kms.DecryptInput{
		CiphertextBlob:    state.ControlCipher,
		KeyId:             &svc.Settings.KMSKeyID,
		EncryptionContext: controlContext(t),
	})
	if err != nil {
		return hook{}, fmt.Errorf("decrypt: %w", err)
	}
	h, err := parseHook(string(dec.Plaintext))
	if err != nil {
		// parseHook's reasons never quote the value, so the token is not in this error.
		return hook{}, err
	}
	return h, nil
}

// sendCommand makes the request and turns the demo's answer into a Reply.
func (r *Runner) sendCommand(ctx context.Context, h hook, cmd control.Command) control.Reply {
	timeout := r.ControlTimeout
	if timeout <= 0 {
		timeout = DefaultControlTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	body, err := json.Marshal(cmd)
	if err != nil {
		return control.Reply{Outcome: control.CouldNotBeSent}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(body))
	if err != nil {
		return control.Reply{Outcome: control.CouldNotBeSent}
	}
	req.Header.Set("Authorization", "Bearer "+h.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "launchpad")

	res, err := r.hookClient(timeout).Do(req)
	if err != nil {
		// No connection, a certificate that does not verify, a timeout. All of them: the demo did not answer.
		return control.Reply{Outcome: control.Unreachable}
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, maxHookReply))

	switch {
	case res.StatusCode == http.StatusOK:
		var answer struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &answer) != nil || !control.ValidStatus(answer.Status) {
			return control.Reply{Outcome: control.Rejected}
		}
		return control.Reply{Outcome: control.Done, Status: answer.Status, Message: hideToken(answer.Message, h.Token)}
	case res.StatusCode == http.StatusNotImplemented:
		return control.Reply{Outcome: control.NotSupported}
	case res.StatusCode == http.StatusInternalServerError:
		var answer struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &answer)
		return control.Reply{Outcome: control.DemoFailed, Message: hideToken(answer.Error, h.Token)}
	case notThere(res.StatusCode):
		return control.Reply{Outcome: control.Unreachable}
	default:
		// 400, 401, a redirect that was not followed, and anything else: the demo and Launchpad disagree.
		return control.Reply{Outcome: control.Rejected}
	}
}

// hideToken is the demo's own words, cut to size, with the token taken out in case the demo quotes it.
func hideToken(message, token string) string {
	return control.Clip(strings.ReplaceAll(message, token, "***"))
}
