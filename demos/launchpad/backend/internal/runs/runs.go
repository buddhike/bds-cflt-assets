// Package runs is a demo's deployments: requests to launch or tear one down, and their outcome.
//
// A demo can have several deployments at once, called instances. One item per instance
// holds its state. Every change is a conditional write, so two clicks, or a stale runner,
// cannot start or finish the wrong run. See the state machine in docs/specs/001_design.md.
package runs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"launchpad/internal/apperr"
	"launchpad/internal/catalog"
	"launchpad/internal/credentials"
	"launchpad/internal/db"
	"launchpad/internal/services"
	"launchpad/internal/users"
)

// Statuses of a demo.
const (
	Launching      = "launching"
	Running        = "running"
	LaunchFailed   = "launch_failed"
	Updating       = "updating"
	UpdateFailed   = "update_failed"
	TearingDown    = "tearing_down"
	TeardownFailed = "teardown_failed"
)

// Actions of a run.
const (
	Apply   = "apply"
	Destroy = "destroy"
)

const (
	// Default is the instance that a deployment made before instances existed became. It keeps
	// the keys it always had, so such a demo is found, updated and destroyed as before.
	Default = "default"
	// MaxInstances is how many instances of one demo may exist, failed ones included.
	MaxInstances = 5

	maxLabel    = 40
	statePrefix = "STATE"
)

var instancePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,14}$`)

// ValidInstance reports whether s can be an instance id.
func ValidInstance(s string) bool { return instancePattern.MatchString(s) }

// Target is one deployment: an instance of a demo.
type Target struct {
	Demo string
	// Instance is Default, or "" which means the same.
	Instance string
}

// DefaultOf is the default instance of a demo.
func DefaultOf(demoID string) Target { return Target{Demo: demoID, Instance: Default} }

// ID is the instance id, with "" read as Default.
func (t Target) ID() string {
	if t.Instance == "" {
		return Default
	}
	return t.Instance
}

// IsDefault is whether this is the default instance.
func (t Target) IsDefault() bool { return t.ID() == Default }

func (t Target) pk() string { return key(t.Demo) }

func (t Target) sk() string {
	if t.IsDefault() {
		return statePrefix
	}
	return statePrefix + "#" + t.Instance
}

// StateKey is where Terraform keeps the instance's state in the state bucket. The default
// instance keeps the key it had before instances existed.
func (t Target) StateKey() string {
	if t.IsDefault() {
		return "demos/" + t.Demo + "/terraform.tfstate"
	}
	return "demos/" + t.Demo + "/instances/" + t.Instance + "/terraform.tfstate"
}

// Slug names the instance in a file name. A demo id and an instance id hold only a-z, 0-9
// and -, so the dot cannot be part of either.
func (t Target) Slug() string { return t.Demo + "." + t.ID() }

// valid is whether the instance id has the form of one Launchpad makes: "" (the default), or one
// that ValidInstance accepts. It keeps any other string out of a key.
func (t Target) valid() bool { return t.Instance == "" || ValidInstance(t.Instance) }

// State is the item that holds an instance's deployment.
type State struct {
	PK             string `dynamodbav:"pk"`
	SK             string `dynamodbav:"sk"`
	Status         string `dynamodbav:"status"`
	Action         string `dynamodbav:"action"`
	RunID          string `dynamodbav:"runId"`
	Ref            string `dynamodbav:"ref"`
	Version        string `dynamodbav:"version,omitempty"`
	Path           string `dynamodbav:"path"`
	NeedsConfluent bool   `dynamodbav:"needsConfluent"`
	LaunchedBy     string `dynamodbav:"launchedBy"`
	CredsOwner     string `dynamodbav:"credsOwner"`
	// What was applied before an update began. Nothing of it is lost until the update starts to apply.
	PrevRef            string `dynamodbav:"prevRef,omitempty"`
	PrevVersion        string `dynamodbav:"prevVersion,omitempty"`
	PrevPath           string `dynamodbav:"prevPath,omitempty"`
	PrevNeedsConfluent bool   `dynamodbav:"prevNeedsConfluent,omitempty"`
	Resumes            int64  `dynamodbav:"resumes"`
	UpdatedAt          int64  `dynamodbav:"updatedAt"`
	URL                string `dynamodbav:"url,omitempty"`
	Error              string `dynamodbav:"error,omitempty"`
	LogTail            string `dynamodbav:"logTail,omitempty"`
	// Label tells instances apart on the page. CreatedAt orders them. Items from before
	// instances existed have neither.
	Label     string `dynamodbav:"label,omitempty"`
	CreatedAt int64  `dynamodbav:"createdAt,omitempty"`
	// AccessLinks is "signed" when the demo checks the signed links Launchpad makes. Items from before
	// expiring links, and instances of a demo that does not opt in, have none, and are legacy: their url
	// carries the access token.
	AccessLinks string `dynamodbav:"accessLinks,omitempty"`
	// ControlCipher is the demo's launchpad_control output, KMS ciphertext. It is never shown. An instance
	// launched before the control hook has none, and gets one when it is next updated.
	ControlCipher []byte `dynamodbav:"controlCipher,omitempty"`
	// PublishedAt is when an admin published the instance, in Unix seconds. Members see only published
	// instances. Items from before publishing have none, so they are unpublished.
	PublishedAt int64 `dynamodbav:"publishedAt,omitempty"`
}

// Published is whether members may see and open the instance.
func (s *State) Published() bool { return s.PublishedAt != 0 }

// SignedLinks is whether the instance's link is a signed one, which Launchpad makes each time it is opened.
func (s *State) SignedLinks() bool { return s.AccessLinks == AccessSigned }

// Controllable is whether a command may be sent to the demo now: it is up, and no run is in flight.
func (s *State) Controllable() bool { return s.Status == Running || s.Status == UpdateFailed }

// AccessSigned is the value of State.AccessLinks for a demo that checks signed links.
const AccessSigned = "signed"

// Instance is the id of the instance this item holds, which its sort key says.
func (s *State) Instance() string {
	if rest, ok := strings.CutPrefix(s.SK, statePrefix+"#"); ok {
		return rest
	}
	return Default
}

// Applied is the code a demo was last applied at.
type Applied struct {
	Ref, Version, Path string
	NeedsConfluent     bool
}

// Applied is the code the state records now.
func (s *State) applied() *Applied {
	return &Applied{Ref: s.Ref, Version: s.Version, Path: s.Path, NeedsConfluent: s.NeedsConfluent}
}

// Previous is the code the demo was at before the update that is running or failed, or nil
// if there is none.
func (s *State) Previous() *Applied {
	if s.PrevRef == "" {
		return nil
	}
	return &Applied{Ref: s.PrevRef, Version: s.PrevVersion, Path: s.PrevPath, NeedsConfluent: s.PrevNeedsConfluent}
}

// Public is what the API shows of a State.
type Public struct {
	Instance   string `json:"instance"`
	Label      string `json:"label"`
	CreatedAt  int64  `json:"createdAt"`
	Status     string `json:"status"`
	URL        string `json:"url"`
	Error      string `json:"error"`
	LogTail    string `json:"logTail"`
	LaunchedBy string `json:"launchedBy"`
	UpdatedAt  int64  `json:"updatedAt"`
	Ref        string `json:"ref"`
	Version    string `json:"-"`
	// HasControl is whether a control hook is stored. The hook itself never leaves the state.
	HasControl bool `json:"-"`
	// SignedLinks is whether the instance checks signed links. If not, its URL carries the access token.
	SignedLinks bool `json:"-"`
	// Published is whether members may see and open the instance.
	Published bool `json:"published"`
}

// Public is the view of a state that the API shows.
func (s *State) Public() *Public {
	if s == nil {
		return nil
	}
	return &Public{
		Instance: s.Instance(), Label: s.Label, CreatedAt: s.CreatedAt,
		Status: s.Status, URL: s.URL, Error: s.Error, LogTail: s.LogTail,
		LaunchedBy: s.LaunchedBy, UpdatedAt: s.UpdatedAt, Ref: s.Ref, Version: s.Version,
		HasControl: len(s.ControlCipher) > 0, SignedLinks: s.SignedLinks(), Published: s.Published(),
	}
}

// Behind is whether a demo that was applied at this version and commit is older than the catalog's
// entry. It compares the demo's own version, so a commit that changes only other demos is not news. A
// demo applied before versions were recorded, or a catalog read before then, is compared by commit.
func Behind(version, ref string, demo *catalog.Demo) bool {
	if version != "" && demo.Version != "" {
		return version != demo.Version
	}
	return ref != demo.Ref
}

func key(demoID string) string { return "DEMO#" + demoID }

// GetRaw is an instance's state, or nil if it is not deployed.
func GetRaw(ctx context.Context, svc *services.Services, t Target) (*State, error) {
	if !t.valid() {
		return nil, nil
	}
	return db.GetAs[State](ctx, svc.DB, t.pk(), t.sk())
}

// Instances is every instance of a demo that is deployed, oldest first.
func Instances(ctx context.Context, svc *services.Services, demoID string) ([]State, error) {
	all, err := db.QueryAs[State](ctx, svc.DB, key(demoID), statePrefix)
	if err != nil {
		return nil, fmt.Errorf("list the instances of %s: %w", demoID, err)
	}
	// The prefix also matches a key that is not an instance's. Take only the keys that are.
	list := all[:0]
	for _, st := range all {
		if st.SK == statePrefix || strings.HasPrefix(st.SK, statePrefix+"#") {
			list = append(list, st)
		}
	}
	// A state from before instances were kept has no CreatedAt, so it sorts first.
	sort.Slice(list, func(i, j int) bool {
		if list[i].CreatedAt != list[j].CreatedAt {
			return list[i].CreatedAt < list[j].CreatedAt
		}
		return list[i].Instance() < list[j].Instance()
	})
	return list, nil
}

func newRunID() (string, error) {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("random run id: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

// newInstanceID is 6 random hex characters. It cannot be Default, which has letters outside a-f.
func newInstanceID() (string, error) {
	raw := make([]byte, 3)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("random instance id: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

type runEvent struct {
	DemoID   string `json:"demoId"`
	Instance string `json:"instance"`
	RunID    string `json:"runId"`
	Resumes  int    `json:"resumes"`
}

func invoke(ctx context.Context, svc *services.Services, t Target, runID string, resumes int) error {
	payload, err := json.Marshal(runEvent{DemoID: t.Demo, Instance: t.ID(), RunID: runID, Resumes: resumes})
	if err != nil {
		return err
	}
	_, err = svc.Lambda.Invoke(ctx, &lambda.InvokeInput{
		FunctionName:   &svc.Settings.RunnerFunction,
		InvocationType: lambdatypes.InvocationTypeEvent,
		Payload:        payload,
	})
	return err
}

// InvokeResume starts the next slice of a run that ran out of time.
func InvokeResume(ctx context.Context, svc *services.Services, t Target, runID string, resumes int) error {
	return invoke(ctx, svc, t, runID, resumes)
}

// launchMode says which instances a launch may write to.
type launchMode int

const (
	// retryOnly needs the instance to exist and to be a failed launch.
	retryOnly launchMode = iota
	// defaultOrNew is for the default instance: it may be absent, or a failed launch.
	defaultOrNew
	// freshOnly is for a new instance id: the item must be absent.
	freshOnly
)

// RequestLaunch records a launch of an instance and starts the runner. Only the default
// instance may be absent. Any other must be a failed launch that is retried.
func RequestLaunch(ctx context.Context, svc *services.Services, t Target, email string) (*Public, error) {
	mode := retryOnly
	if t.IsDefault() {
		mode = defaultOrNew
	}
	return launch(ctx, svc, t, "", email, mode)
}

// RequestNewInstance launches a new instance of a demo, under an id of Launchpad's own making.
func RequestNewInstance(ctx context.Context, svc *services.Services, demoID, label, email string) (*Public, error) {
	label, err := cleanLabel(label)
	if err != nil {
		return nil, err
	}
	// A new id is taken only if nothing has it. A clash is 1 in 16 million, and the write
	// refuses it anyway, but a retry of another instance must never pass for a new one.
	var t Target
	for attempt := 0; ; attempt++ {
		id, err := newInstanceID()
		if err != nil {
			return nil, err
		}
		t = Target{Demo: demoID, Instance: id}
		taken, err := GetRaw(ctx, svc, t)
		if err != nil {
			return nil, err
		}
		if taken == nil {
			break
		}
		if attempt == 4 {
			return nil, fmt.Errorf("no free instance id for %s after %d tries", demoID, attempt+1)
		}
	}
	out, err := launch(ctx, svc, t, label, email, freshOnly)
	if err == nil && out == nil {
		// The runner has started, and the instance is gone already: a tear down was quick. Say which it was.
		out = &Public{Instance: t.Instance, Label: label}
	}
	return out, err
}

// hidden is whether a character is a control character, a format character such as a zero width space
// or a right to left override, or a line or paragraph separator. They can hide text or change how the
// text around them reads. A few other characters still draw as blank. A label is shown as plain text
// and never reaches a key, a tag or Terraform, so this is as far as the check goes.
func hidden(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
}

// cleanLabel trims a label and refuses one that is too long or holds hidden characters.
func cleanLabel(label string) (string, error) {
	label = strings.TrimSpace(label)
	if utf8.RuneCountInString(label) > maxLabel || strings.IndexFunc(label, hidden) >= 0 {
		return "", apperr.BadRequest("invalid_label", fmt.Sprintf("A label is at most %d characters, with no control or format characters", maxLabel))
	}
	return label, nil
}

// launch writes the state of a launch.
func launch(ctx context.Context, svc *services.Services, t Target, label, email string, mode launchMode) (*Public, error) {
	if !t.valid() {
		return nil, apperr.NotFound("The demo is not deployed")
	}
	demo, err := catalog.Get(ctx, svc, t.Demo)
	if err != nil {
		return nil, err
	}
	if demo == nil {
		return nil, apperr.NotFound("No such demo")
	}
	if !demo.Valid {
		return nil, apperr.Conflict("invalid_demo", "This demo does not follow the Launchpad interface: "+strings.Join(demo.Problems, "; "))
	}
	if demo.NeedsConfluent {
		status, err := credentials.GetStatus(ctx, svc, email)
		if err != nil {
			return nil, err
		}
		if !status.Configured {
			return nil, apperr.Conflict("credentials_required", "Save your Confluent Cloud API key before launching this demo")
		}
	}

	existing, err := GetRaw(ctx, svc, t)
	if err != nil {
		return nil, err
	}
	if existing == nil && mode == retryOnly {
		return nil, apperr.NotFound("The demo is not deployed")
	}
	if existing != nil && mode == freshOnly {
		// A new id that something already has. It must never be taken for a retry of that.
		return nil, apperr.Conflict("not_launchable", "The demo is "+existing.Status)
	}
	// The write applies to the item that was read and to nothing else. If that item was torn down and
	// made again in between, the write fails, and a launch that creates is not mistaken for a retry.
	creating := existing == nil
	cond := db.Cond(db.Absent("pk"))
	if !creating {
		cond = db.And(db.Equal("status", LaunchFailed), db.Equal("runId", existing.RunID))
	}
	if creating {
		// A first look, so that a demo that is full is refused before anything is written. It
		// cannot stop launches at the same moment, which each see room. confirmRoom does.
		if err := checkRoom(ctx, svc, t); err != nil {
			return nil, err
		}
	} else if err := checkNotOver(ctx, svc, t); err != nil {
		return nil, err
	}

	runID, err := newRunID()
	if err != nil {
		return nil, err
	}
	state := State{
		PK: t.pk(), SK: t.sk(), Status: Launching, Action: Apply, RunID: runID,
		Ref: demo.Ref, Version: demo.Version, Path: demo.Path, NeedsConfluent: demo.NeedsConfluent,
		LaunchedBy: email, CredsOwner: email, Resumes: 0, UpdatedAt: svc.Now(),
		Label: label, CreatedAt: svc.Now(),
	}
	if existing != nil {
		// A retry is a new run of the same instance, which keeps its label and its place in the
		// order. A state from before instances had no creation time, and keeps having none.
		state.Label, state.CreatedAt = existing.Label, existing.CreatedAt
	}
	err = db.PutAs(ctx, svc.DB, state, cond)
	if errors.Is(err, db.ErrConditionFailed) {
		status := "busy"
		if current, getErr := GetRaw(ctx, svc, t); getErr == nil && current != nil {
			status = current.Status
		}
		return nil, apperr.Conflict("not_launchable", "The demo is "+status)
	}
	if err != nil {
		return nil, err
	}
	if creating {
		if err := confirmRoom(ctx, svc, t, runID); err != nil {
			return nil, err
		}
	}
	svc.Metrics.Count("DemoLaunchRequested", "demo", t.Demo)
	if err := start(ctx, svc, t, runID, LaunchFailed, Outcome{}); err != nil {
		return nil, err
	}
	current, err := GetRaw(ctx, svc, t)
	return current.Public(), err
}

func tooManyInstances() error {
	return apperr.Conflict("too_many_instances", fmt.Sprintf("A demo can have %d instances. Tear one down first", MaxInstances))
}

// checkRoom refuses a new instance of a demo that already has the most it may.
func checkRoom(ctx context.Context, svc *services.Services, t Target) error {
	all, err := Instances(ctx, svc, t.Demo)
	if err != nil {
		return err
	}
	if len(all) >= MaxInstances {
		return tooManyInstances()
	}
	return nil
}

// checkNotOver refuses to run again an instance of a demo that has more than it may. That is a demo
// that a launch could not take its own item back from, so the person tears one down first.
func checkNotOver(ctx context.Context, svc *services.Services, t Target) error {
	all, err := Instances(ctx, svc, t.Demo)
	if err != nil {
		return err
	}
	if len(all) > MaxInstances {
		return tooManyInstances()
	}
	return nil
}

// confirmRoom counts the instances again once a new one is written. Two launches at the same moment
// both saw room before they wrote, but each sees the other now. One that finds the demo over the
// limit takes its own item back before any runner starts, so a demo does not keep more than
// MaxInstances. If two race for the last place both may withdraw, and the person launches again.
//
// If the item cannot be taken back, it ends as a failed launch, which can be torn down, and no instance
// of the demo can be run again until the demo is back within the limit.
func confirmRoom(ctx context.Context, svc *services.Services, t Target, runID string) error {
	all, err := Instances(ctx, svc, t.Demo)
	if err == nil && len(all) <= MaxInstances {
		return nil
	}
	if delErr := svc.DB.Delete(ctx, t.pk(), t.sk(), db.Equal("runId", runID)); delErr != nil && !errors.Is(delErr, db.ErrConditionFailed) {
		svc.Log.Error("Could not take back an instance over the limit", "demo", t.Demo, "instance", t.ID(), "error", delErr)
		reason := "There was no room for this instance"
		if err != nil {
			reason = "Could not check that there was room for this instance"
		}
		// No runner was started, so it must not stay launching.
		if _, finErr := Finish(ctx, svc, t, runID, LaunchFailed, Outcome{Error: reason}); finErr != nil {
			svc.Log.Error("Could not record that there was no room", "demo", t.Demo, "instance", t.ID(), "error", finErr)
		}
	} else {
		svc.Log.Warn("Took back an instance because the demo was full", "demo", t.Demo, "instance", t.ID())
	}
	if err != nil {
		return err
	}
	return apperr.Conflict("too_many_instances", fmt.Sprintf("A demo can have %d instances, and another launch took the last place. Try again, or tear one down", MaxInstances))
}

// RequestTeardown records a teardown and starts the runner.
func RequestTeardown(ctx context.Context, svc *services.Services, t Target, user *users.User) (*Public, error) {
	state, err := GetRaw(ctx, svc, t)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, apperr.NotFound("The demo is not deployed")
	}
	// Only the admin launches, so only the admin tears down. The API checks this first, and it is checked here
	// too, so that no other caller can reach a teardown by being the person named in launchedBy.
	if user.Role != users.Admin {
		return nil, apperr.Forbidden("Only an admin can tear a demo down")
	}

	// Destroying must stay possible when the launcher's key is gone, so the requester's will do.
	owner, err := credsOwner(ctx, svc, state, []string{state.LaunchedBy, user.Email}, state.NeedsConfluent,
		"Save your Confluent Cloud API key before tearing this demo down")
	if err != nil {
		return nil, err
	}

	runID, err := newRunID()
	if err != nil {
		return nil, err
	}
	previous := state.Status
	_, err = svc.DB.Update(ctx, t.pk(), t.sk(), db.Update{Set: map[string]any{
		"status": TearingDown, "action": Destroy, "runId": runID, "credsOwner": owner,
		"resumes": 0, "updatedAt": svc.Now(), "error": "",
	}, Remove: []string{"publishedAt"}}, db.And(
		db.Equal("runId", state.RunID),
		db.Equal("status", previous),
		db.OneOf("status", Running, LaunchFailed, UpdateFailed, TeardownFailed),
	))
	if errors.Is(err, db.ErrConditionFailed) {
		return nil, apperr.Conflict("not_tearable", fmt.Sprintf("The demo is %s and cannot be torn down now", previous))
	}
	if err != nil {
		return nil, err
	}
	svc.Metrics.Count("DemoTeardownRequested", "demo", t.Demo)
	if err := start(ctx, svc, t, runID, TeardownFailed, Outcome{}); err != nil {
		return nil, err
	}
	current, err := GetRaw(ctx, svc, t)
	return current.Public(), err
}

// SetPublished publishes an instance to members, or hides it from them again.
//
// Publishing needs a running instance, and the run it read: a run that began since makes it fail. Unpublishing
// works in any status and is safe to repeat. Neither changes updatedAt, which tells when the code last changed.
func SetPublished(ctx context.Context, svc *services.Services, t Target, user *users.User, publish bool) (*Public, error) {
	if user.Role != users.Admin {
		return nil, apperr.Forbidden("Only an admin can publish a demo")
	}
	state, err := GetRaw(ctx, svc, t)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, apperr.NotFound("The demo is not deployed")
	}
	if !publish {
		if !state.Published() {
			return state.Public(), nil
		}
		if _, err := svc.DB.Update(ctx, t.pk(), t.sk(), db.Update{Remove: []string{"publishedAt"}}, db.Equal("sk", t.sk())); err != nil {
			// The condition only stops the update from creating an item. A run that began meanwhile
			// does not matter: hiding is right in every status.
			if errors.Is(err, db.ErrConditionFailed) {
				return nil, apperr.NotFound("The demo is not deployed")
			}
			return nil, err
		}
		svc.Metrics.Count("DemoUnpublished", "demo", t.Demo)
		return reread(ctx, svc, t)
	}
	if state.Status != Running {
		return nil, apperr.Conflict("not_publishable", fmt.Sprintf("The demo is %s and cannot be published now", state.Status))
	}
	if state.Published() {
		return state.Public(), nil
	}
	_, err = svc.DB.Update(ctx, t.pk(), t.sk(), db.Update{Set: map[string]any{"publishedAt": svc.Now()}}, db.And(
		db.Equal("runId", state.RunID),
		db.Equal("status", Running),
	))
	if errors.Is(err, db.ErrConditionFailed) {
		return nil, apperr.Conflict("not_publishable", "The demo changed while it was being published. Try again")
	}
	if err != nil {
		return nil, err
	}
	svc.Metrics.Count("DemoPublished", "demo", t.Demo)
	return reread(ctx, svc, t)
}

func reread(ctx context.Context, svc *services.Services, t Target) (*Public, error) {
	current, err := GetRaw(ctx, svc, t)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, apperr.NotFound("The demo is not deployed")
	}
	return current.Public(), nil
}

// credsOwner is whose Confluent Cloud key a run of a deployed demo uses: the first
// of the candidates who has saved one. Terraform needs the same Confluent Cloud
// account that created things. A demo that needs no key keeps the owner it has.
func credsOwner(ctx context.Context, svc *services.Services, state *State, candidates []string, needsConfluent bool, problem string) (string, error) {
	if !needsConfluent {
		return state.CredsOwner, nil
	}
	for _, candidate := range candidates {
		status, err := credentials.GetStatus(ctx, svc, candidate)
		if err != nil {
			return "", err
		}
		if status.Configured {
			return candidate, nil
		}
	}
	return "", apperr.Conflict("credentials_required", problem)
}

// RequestUpdate records an update of a deployed demo to the newest commit, and starts the runner.
//
// It re-reads the repository first, so a commit pushed a moment ago is the one
// that is applied, not the one the catalog cached up to CacheSeconds ago.
func RequestUpdate(ctx context.Context, svc *services.Services, t Target, user *users.User) (*Public, error) {
	state, err := GetRaw(ctx, svc, t)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, apperr.NotFound("The demo is not deployed")
	}
	if user.Role != users.Admin {
		return nil, apperr.Forbidden("Only an admin can update a demo")
	}
	if state.Status != Running && state.Status != UpdateFailed {
		return nil, apperr.Conflict("not_updatable", fmt.Sprintf("The demo is %s and cannot be updated now", state.Status))
	}

	if _, err := catalog.List(ctx, svc, true); err != nil {
		// GitHub's own failures say what went wrong, and anything else is a 500 that says nothing.
		svc.Log.Error("Could not read the repository for an update", "demo", t.Demo, "instance", t.ID(), "error", err)
		return nil, err
	}
	demo, err := catalog.Get(ctx, svc, t.Demo)
	if err != nil {
		return nil, err
	}
	if demo == nil {
		return nil, apperr.Conflict("demo_removed", "The demo is no longer in the repository, so it can only be torn down")
	}
	if !demo.Valid {
		return nil, apperr.Conflict("invalid_demo", "This demo does not follow the Launchpad interface: "+strings.Join(demo.Problems, "; "))
	}
	if state.Status == Running && !Behind(state.Version, state.Ref, demo) {
		return nil, apperr.Conflict("up_to_date", "The demo is already at the latest commit")
	}
	// The resources that exist were made with the old code, and the new code may want a key too.
	needsConfluent := state.NeedsConfluent || demo.NeedsConfluent
	// An update creates and changes things, so only the key of the Confluent Cloud account that
	// made them will do. Another person's key would be pointed at resources that are not theirs.
	owner, err := credsOwner(ctx, svc, state, []string{state.LaunchedBy}, needsConfluent,
		"The person who launched this demo must save their Confluent Cloud API key before it can be updated")
	if err != nil {
		return nil, err
	}

	runID, err := newRunID()
	if err != nil {
		return nil, err
	}
	previous := state.Status
	_, err = svc.DB.Update(ctx, t.pk(), t.sk(), db.Update{Set: map[string]any{
		"status": Updating, "action": Apply, "runId": runID, "ref": demo.Ref, "version": demo.Version, "path": demo.Path,
		"needsConfluent": needsConfluent, "credsOwner": owner, "resumes": 0,
		"prevRef": state.Ref, "prevVersion": state.Version, "prevPath": state.Path, "prevNeedsConfluent": state.NeedsConfluent,
		"updatedAt": svc.Now(), "error": "", "logTail": "",
	}}, db.And(
		db.Equal("runId", state.RunID),
		db.Equal("status", previous),
		db.OneOf("status", Running, UpdateFailed),
	))
	if errors.Is(err, db.ErrConditionFailed) {
		return nil, apperr.Conflict("not_updatable", "The demo changed while the update was being requested. Try again")
	}
	if err != nil {
		return nil, err
	}
	svc.Metrics.Count("DemoUpdateRequested", "demo", t.Demo)
	// If the runner cannot start, nothing was applied, so the demo is still at the code it was at.
	if err := start(ctx, svc, t, runID, UpdateFailed, Outcome{URL: state.URL, Restore: state.applied()}); err != nil {
		return nil, err
	}
	current, err := GetRaw(ctx, svc, t)
	return current.Public(), err
}

// start invokes the runner. If it cannot, the run ends in failedStatus with the outcome given and an error.
func start(ctx context.Context, svc *services.Services, t Target, runID, failedStatus string, outcome Outcome) error {
	err := invoke(ctx, svc, t, runID, 0)
	if err == nil {
		return nil
	}
	// The runner could not even be started.
	svc.Log.Error("Could not start the runner", "demo", t.Demo, "instance", t.ID(), "error", err)
	outcome.Error = fmt.Sprintf("Could not start the runner: %T", err)
	if _, finishErr := Finish(ctx, svc, t, runID, failedStatus, outcome); finishErr != nil {
		svc.Log.Error("Could not record that the runner did not start", "demo", t.Demo, "instance", t.ID(), "error", finishErr)
	}
	return apperr.New(502, "runner_unavailable", "The deployment worker could not be started. Try again")
}

// UpdateLog records the latest output. False means this run is no longer the current one.
func UpdateLog(ctx context.Context, svc *services.Services, t Target, runID, tail string) (bool, error) {
	return updateLog(ctx, svc, t, runID, map[string]any{"logTail": tail, "updatedAt": svc.Now()})
}

// UpdateLogAndResumes is UpdateLog that also records how many times the run has resumed.
func UpdateLogAndResumes(ctx context.Context, svc *services.Services, t Target, runID, tail string, resumes int) (bool, error) {
	return updateLog(ctx, svc, t, runID, map[string]any{"logTail": tail, "updatedAt": svc.Now(), "resumes": resumes})
}

func updateLog(ctx context.Context, svc *services.Services, t Target, runID string, set map[string]any) (bool, error) {
	_, err := svc.DB.Update(ctx, t.pk(), t.sk(), db.Update{Set: set}, db.Equal("runId", runID))
	return applied(err)
}

// Outcome is what a run ended with.
type Outcome struct {
	URL   string
	Error string
	Tail  *string // nil leaves the log as it is
	// Restore puts the state back at this code. It is for an update that failed before it applied
	// anything, so that the demo, and a teardown of it, are still at what was applied.
	Restore *Applied
	// Applied is set when an apply succeeded. It is written in the same update as the url, so the two always
	// agree. A failed run leaves it nil and so changes neither the access links nor the control hook.
	Applied *ApplyResult
}

// ApplyResult is what a successful apply says about how the demo is reached and controlled.
type ApplyResult struct {
	// SignedLinks is whether the demo was given the public key, so it checks signed links. If not, the
	// attribute is removed and the instance is legacy.
	SignedLinks bool
	// ControlCipher is the encrypted launchpad_control output. Nil removes a stored one: the demo no longer
	// has a usable hook, and an old ciphertext must not be sent to.
	ControlCipher []byte
	// KeepControl leaves the stored hook as it is, whatever ControlCipher says. It is for an output that could
	// not be read, which says nothing about whether the demo still has a hook, so one that works is not deleted.
	KeepControl bool
}

// Finish ends a run with a status. False means this run is no longer the current one.
func Finish(ctx context.Context, svc *services.Services, t Target, runID, status string, outcome Outcome) (bool, error) {
	set := map[string]any{"status": status, "url": outcome.URL, "error": outcome.Error, "updatedAt": svc.Now()}
	var remove []string
	if outcome.Tail != nil {
		set["logTail"] = *outcome.Tail
	}
	if r := outcome.Restore; r != nil {
		set["ref"], set["version"], set["path"], set["needsConfluent"] = r.Ref, r.Version, r.Path, r.NeedsConfluent
	}
	if a := outcome.Applied; a != nil {
		if a.SignedLinks {
			set["accessLinks"] = AccessSigned
		} else {
			remove = append(remove, "accessLinks")
		}
		switch {
		case a.KeepControl:
		case len(a.ControlCipher) > 0:
			set["controlCipher"] = a.ControlCipher
		default:
			remove = append(remove, "controlCipher")
		}
	}
	_, err := svc.DB.Update(ctx, t.pk(), t.sk(), db.Update{Set: set, Remove: remove}, db.Equal("runId", runID))
	return applied(err)
}

// FinishGone ends a teardown that succeeded: the instance is no longer deployed.
func FinishGone(ctx context.Context, svc *services.Services, t Target, runID string) (bool, error) {
	return applied(svc.DB.Delete(ctx, t.pk(), t.sk(), db.Equal("runId", runID)))
}

func applied(err error) (bool, error) {
	if errors.Is(err, db.ErrConditionFailed) {
		return false, nil
	}
	return err == nil, err
}

// InstancesFor is the public state of each instance of each of these demos, by demo id, oldest
// first. A demo with nothing deployed has no entry.
func InstancesFor(ctx context.Context, svc *services.Services, demoIDs []string) (map[string][]*Public, error) {
	out := map[string][]*Public{}
	for _, id := range demoIDs {
		list, err := Instances(ctx, svc, id)
		if err != nil {
			return nil, err
		}
		for i := range list {
			out[id] = append(out[id], list[i].Public())
		}
	}
	return out, nil
}
