package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"pims/internal/pipeline"
	"pims/internal/query"
	"pims/internal/sim"
)

const (
	// CookieName holds the browser's proof that it was given the access token.
	CookieName = "pims_access"
	// AccessParam is the query parameter the Launchpad link carries the token in.
	AccessParam = "access"
	// CSRFHeader must be on every request that changes something.
	CSRFHeader     = "X-PIMS"
	maxBody        = 1 << 20
	heartbeatEvery = 15 * time.Second
	// writeTimeout bounds one write to an event stream, so a stalled peer cannot hold a goroutine.
	writeTimeout = 30 * time.Second
)

// Handler serves the API and the UI in assets (the built React app).
func (s *Service) Handler(assets fs.FS) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/state", s.handleState)
	mux.HandleFunc("GET /api/events", s.handleEvents)
	mux.HandleFunc("POST /api/setup", s.handleSetup)
	mux.HandleFunc("GET /api/resources", s.handleResources)
	mux.HandleFunc("POST /api/simulation/start", s.handleStart)
	mux.HandleFunc("POST /api/simulation/rate", s.handleRate(s.SetRate))
	mux.HandleFunc("POST /api/simulation/stop", s.handleStop)
	mux.HandleFunc("POST /api/init", s.handleInit)
	mux.HandleFunc("POST /api/scenario/start", s.handleScenarioStart)
	mux.HandleFunc("POST /api/scenario/fail", s.handleScenarioFail)
	mux.HandleFunc("POST /api/scenario/stop", s.handleStop) // the one stop: it ends the scenario too
	mux.HandleFunc("POST /api/anomaly/check", s.handleAnomalyCheck)
	mux.HandleFunc("POST /api/query", s.handleQuery)
	s.registerConsole(mux)
	// An unknown API path is an error, not the app's page: a mistyped endpoint should not
	// fail as a JSON parse error in the browser.
	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, errors.New("no such endpoint"))
	})
	mux.Handle("/", staticHandler(assets))

	gate := s.gate(mux)
	root := http.NewServeMux()
	// The load balancer's health check carries no token.
	root.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	// Launchpad calls these two. Neither has a browser session: each signs in with a bearer
	// token of its own (not the access token), and needs no CSRF header.
	root.Handle("POST /shutdown", securityHeaders(http.HandlerFunc(s.handleShutdown)))
	root.Handle("POST /control", securityHeaders(http.HandlerFunc(s.handleControl)))
	root.Handle("/", securityHeaders(gate))
	return root
}

// cookieValue is what the legacy cookie holds: not the token, so the cookie is not a copy of the link.
func cookieValue(token string) string {
	sum := sha256.Sum256([]byte("pims-session:" + token))
	return hex.EncodeToString(sum[:])
}

func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// legacyCookieLife is how long the cookie of the legacy mode lasts.
const legacyCookieLife = 7 * 24 * 3600

// sessionExpiry is the context key under which the gate leaves the expiry of a signed session.
type sessionExpiry struct{}

// session reports whether the request carries a good cookie. In the signed mode the cookie
// has an expiry, checked here on every request and returned so a stream can end at it. In
// the legacy mode it has none.
func (s *Service) session(r *http.Request, legacy string) (exp time.Time, ok bool) {
	c, err := r.Cookie(CookieName)
	if err != nil {
		return time.Time{}, false
	}
	if s.links == nil {
		return time.Time{}, equal(c.Value, legacy)
	}
	return checkSessionCookie(s.cfg.AccessToken, c.Value, s.now())
}

// accept checks the ?access= parameter and makes the cookie it earns. With a public key set
// the parameter must be a signed link, and the raw access token is refused. Without one it
// must be the access token, as it always was.
func (s *Service) accept(r *http.Request, param, legacy string) (*http.Cookie, bool) {
	c := &http.Cookie{
		Name:     CookieName,
		Path:     "/",
		HttpOnly: true,
		// Lax, not Strict: the first visit is a click from another site (Launchpad), and a
		// redirect chain that began there is cross-site, so a Strict cookie would not come
		// back on the redirected request. Everything that changes state is a non-GET and
		// needs the CSRF header as well.
		SameSite: http.SameSiteLaxMode,
		// Behind CloudFront the load balancer speaks plain HTTP, so the viewer's protocol
		// arrives in CloudFront-Forwarded-Proto. Where neither header says HTTPS (a laptop),
		// a Secure cookie would never come back.
		Secure: viaHTTPS(r),
	}
	if s.links == nil {
		if !equal(param, s.cfg.AccessToken) {
			return nil, false
		}
		c.Value, c.MaxAge = legacy, legacyCookieLife
		return c, true
	}
	now := s.now()
	exp, err := s.links.Verify(param, now)
	if err != nil {
		return nil, false
	}
	c.Value, c.MaxAge = sessionCookie(s.cfg.AccessToken, exp), int(exp.Unix()-now.Unix())
	return c, true
}

// gate lets a request through only if it carries the access cookie. A request with a good
// link in its address is given the cookie and sent to the same page without the link, so
// the link does not stay in the address bar, history or a Referer header.
//
// In the signed mode the link is looked at first: a valid link is redirected away even if the
// browser already has a cookie, so a live link never stays in the address bar. A link that is
// not valid beside a valid cookie is ignored, and the cookie serves the request. In the legacy
// mode the cookie comes first, as it always did.
func (s *Service) gate(next http.Handler) http.Handler {
	legacy := cookieValue(s.cfg.AccessToken)
	signIn := func(w http.ResponseWriter, r *http.Request) bool {
		param := r.URL.Query().Get(AccessParam)
		if param == "" || r.Method != http.MethodGet {
			return false
		}
		cookie, ok := s.accept(r, param, legacy)
		if !ok {
			return false
		}
		http.SetCookie(w, cookie)
		q := r.URL.Query()
		q.Del(AccessParam)
		dest := url.URL{Path: r.URL.Path, RawQuery: q.Encode()}
		http.Redirect(w, r, dest.String(), http.StatusSeeOther)
		return true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.links != nil && signIn(w, r) {
			return
		}
		if exp, ok := s.session(r, legacy); ok {
			if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get(CSRFHeader) != "1" {
				writeError(w, http.StatusForbidden, errors.New("missing request header"))
				return
			}
			if !exp.IsZero() {
				r = r.WithContext(context.WithValue(r.Context(), sessionExpiry{}, exp))
			}
			next.ServeHTTP(w, r)
			return
		}
		if s.links == nil && signIn(w, r) {
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeError(w, http.StatusUnauthorized, errors.New("open PIMS from the link Launchpad shows"))
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "PIMS needs the link Launchpad shows. Open it again from Launchpad.\n")
	})
}

// shutdownTimeout keeps the call inside the load balancer's idle timeout, which would
// otherwise cut it off and leave Launchpad guessing.
const shutdownTimeout = 50 * time.Second

// bearerIs reports whether the request carries want as its bearer token, comparing in constant time.
func bearerIs(r *http.Request, want string) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && want != "" && equal(token, want)
}

func (s *Service) handleShutdown(w http.ResponseWriter, r *http.Request) {
	// The shutdown token, not the access token: the access token can be in a link people share.
	if !bearerIs(r, s.cfg.ShutdownToken) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, http.StatusUnauthorized, errors.New("the shutdown token is required"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), shutdownTimeout)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		// 500, not 502: the gateways in front answer 502 and 504 when the app is not there at
		// all, and Launchpad must tell "tried and failed" from "nobody to ask".
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// viaHTTPS reports whether the viewer used HTTPS, as the proxies in front say. A viewer
// that lies only makes its own cookie Secure or not.
func viaHTTPS(r *http.Request) bool {
	return r.Header.Get("CloudFront-Forwarded-Proto") == "https" || r.Header.Get("X-Forwarded-Proto") == "https"
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy",
			"default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// errUnexpected is what a scenario route says of an error it has no fixed text for.
var errUnexpected = errors.New("the request could not be completed")

// writeScenarioError answers a scenario route's error. The errors the pipeline names have fixed texts and are
// sent as they are; anything else (a wrapped cause that could name a database or a bucket) gets a fixed sentence.
func writeScenarioError(w http.ResponseWriter, err error) {
	status := statusFor(err)
	if status == http.StatusBadGateway && !errors.Is(err, pipeline.ErrCheckFailed) {
		err = errUnexpected
	}
	writeError(w, status, err)
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, errors.New("the request is not valid JSON"))
		return false
	}
	return true
}

// statusFor maps the pipeline's sentinel errors to HTTP statuses.
func statusFor(err error) int {
	switch {
	case errors.Is(err, pipeline.ErrNotReady), errors.Is(err, ErrNotStarted):
		return http.StatusConflict
	case errors.Is(err, pipeline.ErrInitialised), errors.Is(err, pipeline.ErrInitRunning), errors.Is(err, pipeline.ErrInitNotReady), errors.Is(err, pipeline.ErrSimulationRunning), errors.Is(err, pipeline.ErrInitUnfinished):
		return http.StatusConflict
	case errors.Is(err, pipeline.ErrScenarioRunning), errors.Is(err, pipeline.ErrScenarioActive), errors.Is(err, pipeline.ErrScenarioSimulating),
		errors.Is(err, pipeline.ErrScenarioNoHistory), errors.Is(err, pipeline.ErrNoScenario), errors.Is(err, pipeline.ErrCheckCancelled), errors.Is(err, sim.ErrScenarioTooLate), errors.Is(err, sim.ErrScenarioNoRoom):
		return http.StatusConflict
	case errors.Is(err, pipeline.ErrInitStateUnavailable), errors.Is(err, pipeline.ErrInitDatabase),
		errors.Is(err, pipeline.ErrScenarioStateUnavailable), errors.Is(err, pipeline.ErrScenarioDatabase), errors.Is(err, pipeline.ErrScenarioUnavailable):
		return http.StatusServiceUnavailable
	case errors.Is(err, pipeline.ErrBusy), errors.Is(err, pipeline.ErrQueryBusy), errors.Is(err, sim.ErrAlreadyRunning), errors.Is(err, pipeline.ErrStartCancelled):
		// ErrAlreadyRunning is what a start meets while setup's one-shot seed holds the
		// generator, for a moment. A second start of a running simulation never gets here: it
		// loses the claim first and is answered 200.
		return http.StatusConflict
	case errors.Is(err, pipeline.ErrStateUnavailable):
		return http.StatusServiceUnavailable
	case errors.Is(err, query.ErrEmpty), errors.Is(err, query.ErrDotCommand), errors.Is(err, query.ErrTooLarge):
		return http.StatusBadRequest
	}
	return http.StatusBadGateway
}

func (s *Service) handleState(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.State())
}

func (s *Service) handleSetup(w http.ResponseWriter, _ *http.Request) {
	if err := s.Setup(); err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"started": true})
}

func (s *Service) handleRate(fn func(float64) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Rate float64 `json:"rate"`
		}
		if !decode(w, r, &body) {
			return
		}
		if err := fn(body.Rate); err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

// handleStart answers 200 whether or not this call started the simulator: started says which,
// and running is true either way, since a loser lost to a simulation that is running.
func (s *Service) handleStart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Rate float64 `json:"rate"`
	}
	if !decode(w, r, &body) {
		return
	}
	started, err := s.StartSimulation(body.Rate)
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"started": started, "running": true})
}

// handleInit starts the Initialise step: a person's press, once. It answers 202 with the state
// the load begins in, 409 (already initialised, in progress, not ready, or the simulator is
// running) when it starts nothing, and 503 when the claim could not be recorded.
func (s *Service) handleInit(w http.ResponseWriter, _ *http.Request) {
	if err := s.StartInit(); err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusAccepted, s.pipe.InitState())
}

// handleScenarioStart starts the scenario: a person's press of Start Tuesday. It answers 200 with the
// state of the run it started, 409 when one is already playing (the one run is everybody's: the
// answer says so) or when the history or the simulator forbids it, and 503 when the claim could not be
// recorded. Opening the page never calls it.
func (s *Service) handleScenarioStart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Fail  bool    `json:"fail"`
		Speed float64 `json:"speed"`
	}
	if !decode(w, r, &body) {
		return
	}
	st, err := s.StartScenario(body.Fail, body.Speed)
	if err != nil {
		writeScenarioError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Service) handleScenarioFail(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Fail bool `json:"fail"`
	}
	if !decode(w, r, &body) {
		return
	}
	st, err := s.SetScenarioFail(body.Fail)
	if err != nil {
		writeScenarioError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// handleAnomalyCheck answers a "Check now": the cached result if it is under a few seconds old, a
// fresh one otherwise. 409 when no scenario runs, or the DuckDB page's query is running.
func (s *Service) handleAnomalyCheck(w http.ResponseWriter, _ *http.Request) {
	rep, err := s.CheckAnomaly()
	if err != nil {
		writeScenarioError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func (s *Service) handleResources(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.resources)
}

func (s *Service) handleStop(w http.ResponseWriter, _ *http.Request) {
	if _, err := s.StopSimulation(); err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Service) handleQuery(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SQL string `json:"sql"`
	}
	if !decode(w, r, &body) {
		return
	}
	res, err := s.RunQuery(body.SQL)
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleEvents streams server-sent events. A comment line every few seconds keeps the
// load balancer from closing a connection that has been quiet.
func (s *Service) handleEvents(w http.ResponseWriter, r *http.Request) {
	f, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, errors.New("streaming is not supported"))
		return
	}
	events, cancel := s.hub.subscribe()
	defer cancel()
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "retry: 3000\n\n")
	f.Flush()

	rc := http.NewResponseController(w)
	beat := time.NewTicker(heartbeatEvery)
	defer beat.Stop()
	// A signed session ends at its expiry, and so does the stream it opened: a stream that
	// outlived its link would keep sending the demo's state to someone who no longer has it.
	var expired <-chan time.Time
	if exp, ok := r.Context().Value(sessionExpiry{}).(time.Time); ok {
		t := time.NewTimer(exp.Sub(s.now()))
		defer t.Stop()
		expired = t.C
	}
	for {
		_ = rc.SetWriteDeadline(time.Now().Add(heartbeatEvery + writeTimeout)) // unsupported on some writers: then no deadline
		select {
		case <-r.Context().Done():
			return
		case <-expired:
			return
		case <-beat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
		case e, open := <-events:
			if !open {
				return
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.name, e.data); err != nil {
				return
			}
		}
		f.Flush()
	}
}

// staticHandler serves the built UI. A path that is not a file is the app's own page.
func staticHandler(assets fs.FS) http.Handler {
	files := http.FileServerFS(assets)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if name == "" {
			name = "index.html"
		}
		if st, err := fs.Stat(assets, name); err != nil || st.IsDir() {
			r.URL.Path = "/"
		} else if strings.HasPrefix(name, "assets/") {
			// Built file names carry a content hash.
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		files.ServeHTTP(w, r)
	})
}
