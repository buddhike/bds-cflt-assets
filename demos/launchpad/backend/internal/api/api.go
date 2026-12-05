// Package api is the HTTP API: routing, sessions and JSON, with no AWS event format in it.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"launchpad/internal/access"
	"launchpad/internal/accesslink"
	"launchpad/internal/address"
	"launchpad/internal/apperr"
	"launchpad/internal/auth"
	"launchpad/internal/catalog"
	"launchpad/internal/control"
	"launchpad/internal/credentials"
	"launchpad/internal/mail"
	"launchpad/internal/runs"
	"launchpad/internal/services"
	"launchpad/internal/users"
)

const (
	Cookie  = "lp_session"
	MaxBody = 10_000
)

// Request is an HTTP request with the /api prefix already removed.
type Request struct {
	Method  string
	Path    string
	Headers map[string]string // lower-case names
	Cookies map[string]string
	Body    []byte
}

// JSON decodes the body as a JSON object. An empty body is an empty object.
func (r *Request) JSON() (map[string]any, error) {
	if len(r.Body) > MaxBody {
		return nil, apperr.New(413, "too_large", "The request is too large")
	}
	if len(r.Body) == 0 {
		return map[string]any{}, nil
	}
	var data any
	if err := json.Unmarshal(r.Body, &data); err != nil {
		return nil, apperr.BadRequest("invalid_json", "The request is not valid JSON")
	}
	object, ok := data.(map[string]any)
	if !ok {
		return nil, apperr.BadRequest("invalid_json", "The request must be a JSON object")
	}
	return object, nil
}

// Token is the session token the request carries, or "".
func (r *Request) Token() string { return r.Cookies[Cookie] }

// Response is what a handler answers. Body is encoded as JSON.
type Response struct {
	Status int
	Body   any
	// Headers are added to the answer. Names are lower case. The answer already has content-type and
	// cache-control: no-store.
	Headers map[string]string
	Cookies []string
}

// SessionCookie is the Set-Cookie value that holds a session.
func SessionCookie(token string, maxAge int) string {
	return fmt.Sprintf("%s=%s; Max-Age=%d; Path=/api; HttpOnly; Secure; SameSite=Strict", Cookie, token, maxAge)
}

// Who may call a route. The check is made once, by dispatch, before the handler runs, so that a handler cannot
// forget it and a new route has to say.
type who int

const (
	anyone  who = iota // no session
	session            // the admin, or a user whose request is approved right now
	admin              // the admin, who is SuperUserEmail
)

func (w who) String() string { return [...]string{"anyone", "session", "admin"}[w] }

// handler answers one route. user is the caller, and is nil for a route anyone may call.
type handler func(ctx context.Context, svc *services.Services, req *Request, params map[string]string, user *users.User) (Response, error)

type route struct {
	method  string
	pattern *regexp.Regexp
	raw     string
	who     who
	handle  handler
}

var routes = []route{
	newRoute("POST", "/auth/start", anyone, startSignIn),
	newRoute("POST", "/auth/verify", anyone, verifySignIn),
	newRoute("POST", "/auth/email/start", anyone, startEmailSignIn),
	newRoute("POST", "/auth/email/verify", anyone, verifyEmailSignIn),
	newRoute("POST", "/auth/logout", anyone, signOut),
	newRoute("GET", "/me", session, me),
	newRoute("GET", "/credentials", admin, getCredentials),
	newRoute("PUT", "/credentials", admin, putCredentials),
	newRoute("DELETE", "/credentials", admin, deleteCredentials),
	newRoute("GET", "/admin/requests", admin, listRequests),
	newRoute("POST", "/admin/requests/{email}/approve", admin, approveRequest),
	newRoute("POST", "/admin/requests/{email}/deny", admin, denyRequest),
	newRoute("GET", "/demos", session, listDemos),
	newRoute("POST", "/demos/refresh", admin, refreshDemos),
	newRoute("GET", "/demos/{id}", session, getDemo),
	newRoute("GET", "/demos/{id}/open", session, openDemo),
	newRoute("POST", "/demos/{id}/launch", admin, launch),
	newRoute("POST", "/demos/{id}/update", admin, update),
	newRoute("POST", "/demos/{id}/teardown", admin, teardown),
	newRoute("POST", "/demos/{id}/instances", admin, newInstance),
	newRoute("GET", "/demos/{id}/instances/{instance}", session, getDemo),
	newRoute("GET", "/demos/{id}/instances/{instance}/open", session, openDemo),
	newRoute("POST", "/demos/{id}/instances/{instance}/launch", admin, launch),
	newRoute("POST", "/demos/{id}/instances/{instance}/update", admin, update),
	newRoute("POST", "/demos/{id}/instances/{instance}/teardown", admin, teardown),
	newRoute("POST", "/demos/{id}/instances/{instance}/control", admin, sendControl),
	newRoute("POST", "/demos/{id}/instances/{instance}/publish", admin, publish),
	newRoute("POST", "/demos/{id}/instances/{instance}/unpublish", admin, unpublish),
}

// RouteInfo says who may call a route. Tests walk the table to check every route.
type RouteInfo struct {
	Method, Pattern, Who string
}

// Routes is every route, with who may call it.
func Routes() []RouteInfo {
	out := make([]RouteInfo, len(routes))
	for i, r := range routes {
		out[i] = RouteInfo{Method: r.method, Pattern: r.raw, Who: r.who.String()}
	}
	return out
}

var placeholder = regexp.MustCompile(`\{(\w+)\}`)

func newRoute(method, pattern string, w who, h handler) route {
	expr := placeholder.ReplaceAllString(pattern, `(?P<$1>[^/]+)`)
	return route{method: method, pattern: regexp.MustCompile("^" + expr + "$"), raw: pattern, who: w, handle: h}
}

type errorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func errorResponse(status int, code, message string) Response {
	var body errorBody
	body.Error.Code, body.Error.Message = code, message
	return Response{Status: status, Body: body}
}

// Dispatch runs a request. Failures become JSON error responses.
func Dispatch(ctx context.Context, svc *services.Services, req *Request) Response {
	resp, err := safeDispatch(ctx, svc, req)
	if err == nil {
		return resp
	}
	if appErr, ok := apperr.As(err); ok {
		return errorResponse(appErr.Status, appErr.Code, appErr.Message)
	}
	svc.Log.Error("Unhandled error", "method", req.Method, "path", loggablePath(req.Path), "error", err)
	return errorResponse(http.StatusInternalServerError, "internal", "Something went wrong")
}

// loggablePath is a path with a person's address taken out. The admin's routes for a request have it in the path,
// and an address is not logged.
func loggablePath(path string) string {
	if rest, ok := strings.CutPrefix(path, "/admin/requests/"); ok {
		_, action, _ := strings.Cut(rest, "/")
		return "/admin/requests/[address]/" + action
	}
	return path
}

// safeDispatch is dispatch with a panic turned into an error, which answers as a 500 with the usual body.
func safeDispatch(ctx context.Context, svc *services.Services, req *Request) (resp Response, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return dispatch(ctx, svc, req)
}

func dispatch(ctx context.Context, svc *services.Services, req *Request) (Response, error) {
	pathKnown := false
	for _, r := range routes {
		m := r.pattern.FindStringSubmatch(req.Path)
		if m == nil {
			continue
		}
		pathKnown = true
		if r.method != req.Method {
			continue
		}
		// SameSite=Strict already keeps other sites from sending the cookie. Requiring a header
		// a form cannot set is a second, independent guard.
		if req.Method != http.MethodGet && req.Headers["x-launchpad"] != "1" {
			return Response{}, apperr.Forbidden("Missing request header")
		}
		params := map[string]string{}
		for i, name := range r.pattern.SubexpNames() {
			if name != "" {
				params[name] = m[i]
			}
		}
		// Who may call the route is decided here, so a person with no session is a 401 before anything
		// else is looked at, and a user on an admin route is a 403.
		var user *users.User
		switch r.who {
		case session:
			u, err := requireUser(ctx, svc, req)
			if err != nil {
				return Response{}, err
			}
			user = u
		case admin:
			u, err := requireAdmin(ctx, svc, req)
			if err != nil {
				return Response{}, err
			}
			user = u
		}
		return r.handle(ctx, svc, req, params, user)
	}
	if pathKnown {
		return Response{}, apperr.New(http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
	}
	return Response{}, apperr.NotFound()
}

func requireUser(ctx context.Context, svc *services.Services, req *Request) (*users.User, error) {
	return auth.SessionUser(ctx, svc, req.Token())
}

func requireAdmin(ctx context.Context, svc *services.Services, req *Request) (*users.User, error) {
	user, err := requireUser(ctx, svc, req)
	if err != nil {
		return nil, err
	}
	if user.Role != users.Admin {
		return nil, apperr.Forbidden("Only admins can do this")
	}
	return user, nil
}

// --- sign in -------------------------------------------------------------

func startSignIn(ctx context.Context, svc *services.Services, req *Request, _ map[string]string, _ *users.User) (Response, error) {
	body, err := req.JSON()
	if err != nil {
		return Response{}, err
	}
	if err := auth.Start(ctx, svc, body["phone"]); err != nil {
		return Response{}, err
	}
	return Response{Status: 202, Body: map[string]bool{"sent": true}}, nil // always: see auth.Start
}

func verifySignIn(ctx context.Context, svc *services.Services, req *Request, _ map[string]string, _ *users.User) (Response, error) {
	body, err := req.JSON()
	if err != nil {
		return Response{}, err
	}
	result, err := auth.Verify(ctx, svc, body["otp"])
	if err != nil {
		return Response{}, err
	}
	return signedIn(svc, result), nil
}

// startEmailSignIn answers {state}: admin, pending, denied or code_sent. See auth.StartEmail.
func startEmailSignIn(ctx context.Context, svc *services.Services, req *Request, _ map[string]string, _ *users.User) (Response, error) {
	body, err := req.JSON()
	if err != nil {
		return Response{}, err
	}
	state, err := auth.StartEmail(ctx, svc, body["email"])
	if err != nil {
		return Response{}, err
	}
	return Response{Status: 200, Body: map[string]string{"state": state}}, nil
}

func verifyEmailSignIn(ctx context.Context, svc *services.Services, req *Request, _ map[string]string, _ *users.User) (Response, error) {
	body, err := req.JSON()
	if err != nil {
		return Response{}, err
	}
	result, err := auth.VerifyEmail(ctx, svc, body["email"], body["otp"])
	if err != nil {
		return Response{}, err
	}
	return signedIn(svc, result), nil
}

// signedIn is the answer to a sign-in that worked: the user, and the session in a cookie and nowhere else.
func signedIn(svc *services.Services, result *auth.Result) Response {
	return Response{
		Status: 200,
		Body: struct {
			User *users.User `json:"user"`
		}{result.User},
		Cookies: []string{SessionCookie(result.Token, svc.Settings.SessionHours*3600)},
	}
}

func signOut(ctx context.Context, svc *services.Services, req *Request, _ map[string]string, _ *users.User) (Response, error) {
	if err := auth.Logout(ctx, svc, req.Token()); err != nil {
		return Response{}, err
	}
	return Response{Status: 200, Body: map[string]bool{"ok": true}, Cookies: []string{SessionCookie("", 0)}}, nil
}

func me(ctx context.Context, svc *services.Services, _ *Request, _ map[string]string, user *users.User) (Response, error) {
	status, err := credentials.GetStatus(ctx, svc, user.Email)
	if err != nil {
		return Response{}, err
	}
	return Response{Status: 200, Body: struct {
		*users.User
		Credentials credentials.Status `json:"credentials"`
	}{user, status}}, nil
}

// --- credentials ---------------------------------------------------------

func getCredentials(ctx context.Context, svc *services.Services, _ *Request, _ map[string]string, user *users.User) (Response, error) {
	status, err := credentials.GetStatus(ctx, svc, user.Email)
	return Response{Status: 200, Body: status}, err
}

func putCredentials(ctx context.Context, svc *services.Services, req *Request, _ map[string]string, user *users.User) (Response, error) {
	body, err := req.JSON()
	if err != nil {
		return Response{}, err
	}
	status, err := credentials.Save(ctx, svc, user.Email, body["apiKey"], body["apiSecret"])
	return Response{Status: 200, Body: status}, err
}

func deleteCredentials(ctx context.Context, svc *services.Services, _ *Request, _ map[string]string, user *users.User) (Response, error) {
	if err := credentials.Delete(ctx, svc, user.Email); err != nil {
		return Response{}, err
	}
	return Response{Status: 200, Body: credentials.Status{Configured: false}}, nil
}

// --- access requests -----------------------------------------------------

// listRequests answers {requests: [{email, status, requestedAt, decidedAt}], truncated}, newest first. It holds
// at most access.ListLimit requests, the pending ones first, and truncated says there were more.
func listRequests(ctx context.Context, svc *services.Services, _ *Request, _ map[string]string, _ *users.User) (Response, error) {
	list, truncated, err := access.List(ctx, svc)
	if err != nil {
		return Response{}, err
	}
	entries := make([]access.Entry, len(list))
	for i := range list {
		entries[i] = list[i].Entry()
	}
	return Response{Status: 200, Body: struct {
		Requests  []access.Entry `json:"requests"`
		Truncated bool           `json:"truncated"`
	}{entries, truncated}}, nil
}

// requestAddress is the address in the path of an admin route. It is percent-encoded there. An address
// that cannot be one Launchpad stores is an address with no request, which is a 404.
func requestAddress(params map[string]string) (string, error) {
	raw, err := url.PathUnescape(params["email"])
	if err != nil {
		return "", apperr.NotFound("There is no request from that address")
	}
	addr, err := address.Normalise(raw)
	if err != nil {
		return "", apperr.NotFound("There is no request from that address")
	}
	return addr, nil
}

// approveRequest sets a request approved and answers {email, status, emailed}. The email is a short note
// that the person can sign in. If it cannot be sent the approval stands and emailed is false.
func approveRequest(ctx context.Context, svc *services.Services, _ *Request, params map[string]string, _ *users.User) (Response, error) {
	addr, err := requestAddress(params)
	if err != nil {
		return Response{}, err
	}
	decision, err := access.Approve(ctx, svc, addr)
	if err != nil {
		return Response{}, err
	}
	emailed := false
	if decision.Changed {
		svc.Metrics.Count("AccessApproved")
		emailed = sendApprovalNote(ctx, svc, addr)
	}
	return Response{Status: 200, Body: map[string]any{"email": addr, "status": decision.Request.Status, "emailed": emailed}}, nil
}

// sendApprovalNote tells a person they were approved, with no link. It reports whether the mail went.
func sendApprovalNote(ctx context.Context, svc *services.Services, addr string) bool {
	if err := svc.Mail.Send(ctx, mail.ApprovedMessage(addr)); err != nil {
		reason := mail.Reason(err)
		svc.Log.Error("Approval note not sent", "reason", reason, "error", err)
		svc.Metrics.Count("EmailNotSent", "reason", reason)
		return false
	}
	return true
}

// denyRequest sets a request denied and answers {email, status}. Access ends at once.
func denyRequest(ctx context.Context, svc *services.Services, _ *Request, params map[string]string, _ *users.User) (Response, error) {
	addr, err := requestAddress(params)
	if err != nil {
		return Response{}, err
	}
	decision, err := access.Deny(ctx, svc, addr)
	if err != nil {
		return Response{}, err
	}
	if decision.Changed {
		svc.Metrics.Count("AccessDenied")
	}
	return Response{Status: 200, Body: map[string]string{"email": addr, "status": decision.Request.Status}}, nil
}

// --- demos ---------------------------------------------------------------

type stateView struct {
	// Instance and Label say which of the demo's instances this is.
	Instance    string  `json:"instance"`
	Label       string  `json:"label"`
	CreatedAt   int64   `json:"createdAt"`
	Status      string  `json:"status"`
	URL         string  `json:"url"`
	Error       string  `json:"error"`
	LogTail     *string `json:"logTail,omitempty"`
	LaunchedBy  string  `json:"launchedBy"`
	UpdatedAt   int64   `json:"updatedAt"`
	Ref         string  `json:"ref"`
	CanTearDown bool    `json:"canTearDown"`
	// CanUpdate is whether the user may update the instance. It is who may tear it down: the admin.
	CanUpdate bool `json:"canUpdate"`
	// CanControl is whether the user may send the instance a command: the admin, for an instance that is running or
	// whose update failed, and that has a stored control hook. The hook itself is never shown.
	CanControl bool `json:"canControl"`
	// Published is whether members can see and open the instance. An admin sees every instance, so it
	// says which ones members see. CanPublish is whether the admin may publish it now: it is running and not yet published.
	Published  bool `json:"published"`
	CanPublish bool `json:"canPublish"`
	// UpdateAvailable is whether a running instance, or one whose update failed, is behind the catalog.
	UpdateAvailable bool `json:"updateAvailable"`
}

type demoView struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Description    string   `json:"description"`
	Tags           []string `json:"tags"`
	Ref            string   `json:"ref"`
	Latest         bool     `json:"latest"`
	Valid          bool     `json:"valid"`
	Problems       []string `json:"problems"`
	NeedsConfluent bool     `json:"needsConfluent"`
	// State is the instance the route names, or the default one if it names none. A page opened
	// before instances existed reads only this.
	State *stateView `json:"state"`
	// Instances is every instance of the demo, oldest first, without log tails.
	Instances []stateView `json:"instances"`
}

func newStateView(user *users.User, demo *catalog.Demo, state *runs.Public, withLog bool) *stateView {
	if state == nil {
		return nil
	}
	isAdmin := user.Role == users.Admin
	view := &stateView{
		Instance: state.Instance, Label: state.Label, CreatedAt: state.CreatedAt,
		Status: state.Status, URL: state.URL, Error: state.Error, LaunchedBy: state.LaunchedBy,
		UpdatedAt: state.UpdatedAt, Ref: state.Ref,
		CanTearDown: isAdmin,
	}
	view.CanUpdate = view.CanTearDown
	// runs.Public carries Published for the callers of runs, and the view repeats it because it is the JSON the page reads.
	view.Published = state.Published
	view.CanPublish = isAdmin && state.Status == runs.Running && !state.Published
	view.CanControl = isAdmin && state.HasControl && (state.Status == runs.Running || state.Status == runs.UpdateFailed)
	view.UpdateAvailable = (state.Status == runs.Running || state.Status == runs.UpdateFailed) && demo.Valid && runs.Behind(state.Version, state.Ref, demo)
	// The log holds Terraform's output, which only the admin may read.
	if withLog && isAdmin {
		view.LogTail = &state.LogTail
	}
	if !isAdmin {
		// A member needs to see that a demo is there and whether it is up, and to open it. The error is what a
		// run said, and can hold account details. The launcher is the admin's address. The address of an instance
		// that is not signed holds its access token, which never expires, and a member opens it through /open.
		view.Error, view.LaunchedBy = "", ""
		if !state.SignedLinks {
			view.URL = ""
		}
	}
	return view
}

// newDemoView is a demo with its instances. state is the one that carries the log tail if withLog.
func newDemoView(user *users.User, demo catalog.Demo, instances []*runs.Public, state *runs.Public, withLog bool) demoView {
	view := demoView{
		ID: demo.ID, Name: demo.Name, Description: demo.Description, Tags: demo.Tags, Ref: demo.Ref, Latest: demo.Latest, Valid: demo.Valid,
		Problems: demo.Problems, NeedsConfluent: demo.NeedsConfluent, Instances: []stateView{},
	}
	if view.Problems == nil {
		view.Problems = []string{}
	}
	if view.Tags == nil { // a demo cached before tags existed
		view.Tags = []string{}
	}
	for _, p := range instances {
		view.Instances = append(view.Instances, *newStateView(user, &demo, p, false))
	}
	view.State = newStateView(user, &demo, state, withLog)
	return view
}

// visible is the instances this user may see. A member sees only the published ones.
func visible(user *users.User, list []*runs.Public) []*runs.Public {
	if user.Role == users.Admin {
		return list
	}
	var out []*runs.Public
	for _, p := range list {
		if p.Published {
			out = append(out, p)
		}
	}
	return out
}

// pick is the instance of a list with this id, or nil.
func pick(list []*runs.Public, instance string) *runs.Public {
	for _, p := range list {
		if p.Instance == instance {
			return p
		}
	}
	return nil
}

func demoList(ctx context.Context, svc *services.Services, user *users.User, force bool) (Response, error) {
	demos, err := catalog.List(ctx, svc, force)
	if err != nil {
		return Response{}, err
	}
	ids := make([]string, len(demos))
	for i, d := range demos {
		ids[i] = d.ID
	}
	instances, err := runs.InstancesFor(ctx, svc, ids)
	if err != nil {
		return Response{}, err
	}
	views := make([]demoView, len(demos))
	for i, d := range demos {
		shown := visible(user, instances[d.ID])
		views[i] = newDemoView(user, d, shown, pick(shown, runs.Default), false)
	}
	return Response{Status: 200, Body: map[string][]demoView{"demos": views}}, nil
}

func listDemos(ctx context.Context, svc *services.Services, _ *Request, _ map[string]string, user *users.User) (Response, error) {
	return demoList(ctx, svc, user, false)
}

func refreshDemos(ctx context.Context, svc *services.Services, _ *Request, _ map[string]string, user *users.User) (Response, error) {
	return demoList(ctx, svc, user, true)
}

// instanceOf is the instance a route names, or the default if it names none.
func instanceOf(params map[string]string) (string, error) {
	instance, named := params["instance"]
	if !named {
		return runs.Default, nil
	}
	if !runs.ValidInstance(instance) {
		return "", apperr.NotFound("The demo is not deployed")
	}
	return instance, nil
}

// targetOf is the deployment a route names.
func targetOf(params map[string]string) (runs.Target, error) {
	instance, err := instanceOf(params)
	return runs.Target{Demo: params["id"], Instance: instance}, err
}

// demoResponse answers with the demo, its instances, and the log of the instance asked about. It is
// a 404 if that instance is not deployed and the route named it.
func demoResponse(ctx context.Context, svc *services.Services, user *users.User, t runs.Target, named bool) (Response, error) {
	demo, err := catalog.Get(ctx, svc, t.Demo)
	if err != nil {
		return Response{}, err
	}
	if demo == nil {
		return Response{}, apperr.NotFound("No such demo")
	}
	all, err := runs.InstancesFor(ctx, svc, []string{demo.ID})
	if err != nil {
		return Response{}, err
	}
	// To a member, an unpublished instance is as good as not deployed.
	shown := visible(user, all[demo.ID])
	state := pick(shown, t.ID())
	if state == nil && named {
		return Response{}, apperr.NotFound("The demo is not deployed")
	}
	return Response{Status: 200, Body: newDemoView(user, *demo, shown, state, true)}, nil
}

func getDemo(ctx context.Context, svc *services.Services, _ *Request, params map[string]string, user *users.User) (Response, error) {
	t, err := targetOf(params)
	if err != nil {
		return Response{}, err
	}
	_, named := params["instance"]
	return demoResponse(ctx, svc, user, t, named)
}

func launch(ctx context.Context, svc *services.Services, _ *Request, params map[string]string, user *users.User) (Response, error) {
	t, err := targetOf(params)
	if err != nil {
		return Response{}, err
	}
	if _, err := runs.RequestLaunch(ctx, svc, t, user.Email); err != nil {
		return Response{}, err
	}
	return demoResponse(ctx, svc, user, t, false)
}

// newInstance launches a new instance of a demo. The body may carry a label.
func newInstance(ctx context.Context, svc *services.Services, req *Request, params map[string]string, user *users.User) (Response, error) {
	body, err := req.JSON()
	if err != nil {
		return Response{}, err
	}
	label := ""
	if v, ok := body["label"]; ok && v != nil {
		if label, ok = v.(string); !ok {
			return Response{}, apperr.BadRequest("invalid_label", "The label must be text")
		}
	}
	started, err := runs.RequestNewInstance(ctx, svc, params["id"], label, user.Email)
	if err != nil {
		return Response{}, err
	}
	return demoResponse(ctx, svc, user, runs.Target{Demo: params["id"], Instance: started.Instance}, false)
}

func teardown(ctx context.Context, svc *services.Services, _ *Request, params map[string]string, user *users.User) (Response, error) {
	t, err := targetOf(params)
	if err != nil {
		return Response{}, err
	}
	if _, err := runs.RequestTeardown(ctx, svc, t, user); err != nil {
		return Response{}, err
	}
	return demoResponse(ctx, svc, user, t, false)
}

func update(ctx context.Context, svc *services.Services, _ *Request, params map[string]string, user *users.User) (Response, error) {
	t, err := targetOf(params)
	if err != nil {
		return Response{}, err
	}
	if _, err := runs.RequestUpdate(ctx, svc, t, user); err != nil {
		return Response{}, err
	}
	return demoResponse(ctx, svc, user, t, false)
}

// publish shows an instance to members.
func publish(ctx context.Context, svc *services.Services, _ *Request, params map[string]string, user *users.User) (Response, error) {
	return setPublished(ctx, svc, params, user, true)
}

// unpublish hides an instance from members.
func unpublish(ctx context.Context, svc *services.Services, _ *Request, params map[string]string, user *users.User) (Response, error) {
	return setPublished(ctx, svc, params, user, false)
}

func setPublished(ctx context.Context, svc *services.Services, params map[string]string, user *users.User, visible bool) (Response, error) {
	t, err := targetOf(params)
	if err != nil {
		return Response{}, err
	}
	if _, err := runs.SetPublished(ctx, svc, t, user, visible); err != nil {
		return Response{}, err
	}
	return demoResponse(ctx, svc, user, t, false)
}

// --- opening a demo ------------------------------------------------------

// openable is whether a demo can be opened: it is up, or being updated, or its update failed, and its address is https.
func openable(state *runs.State) (*url.URL, bool) {
	switch state.Status {
	case runs.Running, runs.Updating, runs.UpdateFailed:
	default:
		return nil, false
	}
	u, err := url.Parse(state.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, false
	}
	return u, true
}

// openDemo takes a person to a demo with a 303. For an instance that checks signed links it makes a new link, good for 24
// hours, each time. For a legacy one it goes to the address as it was stored, which carries the access
// token and never expires. The link and the Location are never logged, and the answer is not cached or
// passed on in a Referer.
func openDemo(ctx context.Context, svc *services.Services, _ *Request, params map[string]string, user *users.User) (Response, error) {
	t, err := targetOf(params)
	if err != nil {
		return Response{}, err
	}
	state, err := runs.GetRaw(ctx, svc, t)
	if err != nil {
		return Response{}, err
	}
	// To a member, an unpublished instance is as good as not deployed. This comes before any link is made.
	if state == nil || (user.Role != users.Admin && !state.Published()) {
		return Response{}, apperr.NotFound("The demo is not deployed")
	}
	u, ok := openable(state)
	if !ok {
		return Response{}, apperr.Conflict("not_openable", "The demo cannot be opened now")
	}
	// The address that is sent is the one that was parsed, so what was checked is what is sent, for a legacy
	// instance as for a signed one.
	location := u.String()
	if state.SignedLinks() {
		token, err := accesslink.Mint(ctx, svc.Signer, svc.Settings.AccessSigningKeyID, t.Demo, t.ID(), svc.Now())
		if err != nil {
			svc.Log.Error("Could not make a link to open a demo", "demo", t.Demo, "instance", t.ID(), "error", err)
			return Response{}, apperr.New(http.StatusBadGateway, "link_unavailable", "Could not make a link to the demo. Try again")
		}
		q := u.Query()
		q.Set("access", token)
		u.RawQuery = q.Encode()
		location = u.String()
	}
	svc.Metrics.Count("DemoOpened")
	return Response{Status: http.StatusSeeOther, Headers: map[string]string{
		"location":        location,
		"cache-control":   "no-store",
		"referrer-policy": "no-referrer",
	}}, nil
}

// --- control -------------------------------------------------------------

// sendControl sends a command to a running demo, through the runner, which holds the hook. The answer is
// {status, message} as the demo gave them. See package control for what each failure is.
func sendControl(ctx context.Context, svc *services.Services, req *Request, params map[string]string, _ *users.User) (Response, error) {
	body, err := req.JSON()
	if err != nil {
		return Response{}, err
	}
	// A code or a body that is not text cannot be the command Launchpad sends.
	code, _ := body["code"].(string)
	text := ""
	if v, ok := body["body"]; ok && v != nil {
		var isText bool
		if text, isText = v.(string); !isText {
			text = "\x00not text"
		}
	}
	cmd := control.Command{Code: code, Body: text}
	if err := cmd.Validate(); err != nil {
		return Response{}, err
	}
	t, err := targetOf(params)
	if err != nil {
		return Response{}, err
	}
	state, err := runs.GetRaw(ctx, svc, t)
	if err != nil {
		return Response{}, err
	}
	// The runner looks again, since it is the one that sends. These answers need no call to it.
	var reply control.Reply
	switch {
	case state == nil:
		reply = control.Reply{Outcome: control.NotDeployed}
	case !state.Controllable():
		reply = control.Reply{Outcome: control.NotControllable}
	case len(state.ControlCipher) == 0:
		reply = control.Reply{Outcome: control.NoHook}
	default:
		if reply, err = control.Send(ctx, svc, t.Demo, t.ID(), cmd); err != nil {
			return Response{}, err
		}
	}
	if err := reply.Err(); err != nil {
		svc.Metrics.Count("ControlFailed")
		return Response{}, err
	}
	svc.Metrics.Count("ControlSent")
	return Response{Status: 200, Body: reply.Result()}, nil
}
