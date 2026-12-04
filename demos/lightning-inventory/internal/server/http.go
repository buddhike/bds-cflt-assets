package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"lightninginv/internal/protocol"
)

const (
	// CookieName holds the browser's proof that it was given the access token.
	CookieName = "lightning_access"
	// AccessParam is the query parameter the Launchpad link carries the token in.
	AccessParam = "access"
	// CSRFHeader must be on every request that changes something.
	CSRFHeader = "X-LIGHTNING"
	maxBody    = 1 << 20
)

// Handler serves the UI and API in assets (the built Svelte app), the workers' heartbeat and
// Launchpad's control hook. There is no shutdown hook: Terraform owns everything the demo creates.
func (s *Service) Handler(assets fs.FS) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, s.State()) })
	mux.HandleFunc("GET /api/latency", s.handleLatency)
	mux.HandleFunc("POST /api/events", s.handleLoad(s.ApplyEvents))
	mux.HandleFunc("POST /api/queries", s.handleLoad(s.ApplyQueries))
	// The Resources page: links into the Confluent Cloud console (consolelinks.go).
	mux.HandleFunc("GET /api/resources", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, s.Resources()) })
	mux.HandleFunc("POST /api/catalogue/size", s.handleCatalogueSize)
	mux.HandleFunc("POST /api/catalogue/load", func(w http.ResponseWriter, _ *http.Request) {
		if err := s.StartSeed(); err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	// The read-after-write panel: one position at a time (inventory.go). State changes like the
	// rest: the gate's cookie and header, strict JSON, the server's own bounds.
	mux.HandleFunc("POST /api/inventory/select", s.consoleHandler(s.handleSelect))
	mux.HandleFunc("POST /api/inventory/query", s.consoleHandler(s.handleInventoryQuery))
	mux.HandleFunc("POST /api/inventory/adjust", s.consoleHandler(s.handleAdjust))
	// An unknown API path is an error, not the app's page.
	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, errors.New("no such endpoint"))
	})
	mux.Handle("/", staticHandler(assets))

	root := http.NewServeMux()
	// The load balancer's health check carries no token.
	root.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	// Workers: the worker token, and never through CloudFront, which people use.
	root.HandleFunc("POST "+protocol.HeartbeatPath, s.handleHeartbeat)
	// Launchpad's control hook: outside the cookie gate, the bearer control token only, and through
	// CloudFront (Launchpad is not on the VPC). See control.go.
	root.HandleFunc("POST "+ControlPath, s.handleControl)
	root.Handle("/", securityHeaders(s.gate(mux)))
	return recoverer(root)
}

// recoverer turns a panic in a handler into a 500, logged without the request's address or
// headers (they carry the access token), so one bad request cannot end the connection
// without an answer or leave the cause unlogged. If the response has already started there
// is no status left to change and a body written now would be appended to a half-sent one:
// the connection is aborted instead.
func recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &startedWriter{ResponseWriter: w}
		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					panic(rec)
				}
				slog.Error("A request handler panicked", "method", r.Method, "path", r.URL.Path, "panic", fmt.Sprint(rec), "stack", string(debug.Stack()))
				if sw.started {
					panic(http.ErrAbortHandler)
				}
				writeError(w, http.StatusInternalServerError, errors.New("internal error"))
			}
		}()
		next.ServeHTTP(sw, r)
	})
}

// startedWriter notes whether the response has begun.
type startedWriter struct {
	http.ResponseWriter
	started bool
}

func (w *startedWriter) WriteHeader(code int) {
	w.started = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *startedWriter) Write(b []byte) (int, error) {
	w.started = true
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the real writer (flushing, deadlines).
func (w *startedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// bearer reports whether the request carries token as a bearer token.
func bearer(r *http.Request, token string) bool {
	h := r.Header.Get("Authorization")
	const p = "Bearer "
	return len(h) > len(p) && strings.EqualFold(h[:len(p)], p) && equal(h[len(p):], token)
}

// viaCloudFront reports whether the request came through CloudFront (people) rather than
// straight to the load balancer (workers).
func viaCloudFront(r *http.Request) bool {
	return r.Header.Get("X-Amz-Cf-Id") != "" || r.Header.Get("CloudFront-Forwarded-Proto") != ""
}

func (s *Service) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	if viaCloudFront(r) || !bearer(r, s.o.WorkerToken) {
		writeError(w, http.StatusUnauthorized, errors.New("not allowed"))
		return
	}
	var hb protocol.Heartbeat
	// Lenient about unknown fields, for this endpoint only: during a rolling deploy a worker
	// of the next version may send a field this control does not know yet. Everything else
	// (trailing data, bounds in Heartbeat.Valid) is as strict as elsewhere.
	if !decodeJSON(w, r, &hb, false) {
		return
	}
	plan, err := s.Heartbeat(hb)
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func (s *Service) handleLatency(w http.ResponseWriter, r *http.Request) {
	minutes, err := strconv.Atoi(r.URL.Query().Get("minutes"))
	if err != nil {
		minutes = 5
	}
	series, err := s.Latency(r.Context(), minutes)
	if err != nil {
		code := statusFor(err)
		if r.Context().Err() != nil {
			return // the viewer went away
		}
		if code == http.StatusInternalServerError {
			slog.Warn("Could not read the latency metrics", "error", err)
			err = errors.New("could not read the latency metrics from CloudWatch")
			code = http.StatusBadGateway
		}
		writeError(w, code, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"series": series, "now": s.o.Now().Unix()})
}

// loadResponse is what a start or stop answers: the state, which the page shows, and what the
// request did. A start that lost (another user's started the load first) is 200 with started
// false and running true, and what it asked for was not applied.
type loadResponse struct {
	State
	LoadResult
}

func (s *Service) handleLoad(apply func(LoadChange) (LoadResult, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var c LoadChange
		if !decode(w, r, &c) {
			return
		}
		res, err := apply(c)
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		writeJSON(w, http.StatusOK, loadResponse{State: s.State(), LoadResult: res})
	}
}

func (s *Service) handleCatalogueSize(w http.ResponseWriter, r *http.Request) {
	var c SizeChange
	if !decode(w, r, &c) {
		return
	}
	if err := s.ChangeCatalogueSize(c); err != nil {
		if errors.Is(err, ErrTooMany) {
			w.Header().Set("Retry-After", "1")
		}
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, s.State())
}

func statusFor(err error) int {
	switch {
	case errors.Is(err, ErrInvalid):
		return http.StatusBadRequest
	case errors.Is(err, ErrConflict):
		return http.StatusConflict
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrTooMany):
		return http.StatusTooManyRequests
	case errors.Is(err, ErrUpstream):
		return http.StatusBadGateway
	case errors.Is(err, ErrTimeout):
		return http.StatusGatewayTimeout
	}
	return http.StatusInternalServerError
}

// cookieValue is what the cookie holds in the legacy mode: not the token, so the cookie is not a
// copy of the link.
func cookieValue(token string) string {
	sum := sha256.Sum256([]byte("lightning-session:" + token))
	return hex.EncodeToString(sum[:])
}

// gate lets a request through only if it carries the access cookie. A request with the
// access link in its address is given the cookie and sent to the same page without it.
//
// There are two modes, chosen by whether Launchpad gave the demo a public key (Options.Links):
//
//   - No key (legacy): the link carries the raw access token, and the cookie is a hash of it that
//     never expires (7 days). Exactly what the demo did before signed links.
//   - A key: the link is signed by Launchpad and expires. The raw token is refused. The cookie is
//     "<exp>.<mac>", checked on every request, and a response that is still being written when it
//     ends is cut at exp (the request's context ends then).
func (s *Service) gate(next http.Handler) http.Handler {
	legacy := cookieValue(s.o.AccessToken)
	links := s.o.Links
	// openWithLink gives the cookie a valid ?access= earns and sends the person to the same page
	// without it. It reports whether it did, and has then answered.
	openWithLink := func(w http.ResponseWriter, r *http.Request) bool {
		token := r.URL.Query().Get(AccessParam)
		if token == "" || r.Method != http.MethodGet {
			return false
		}
		value, maxAge, ok := s.exchange(token)
		if !ok {
			return false
		}
		http.SetCookie(w, &http.Cookie{
			Name: CookieName, Value: value, Path: "/", HttpOnly: true,
			// Lax: the first visit is a click from Launchpad, a cross-site redirect chain.
			// Every state change is a non-GET and needs the header as well.
			SameSite: http.SameSiteLaxMode,
			Secure:   viaHTTPS(r),
			MaxAge:   maxAge,
		})
		q := r.URL.Query()
		q.Del(AccessParam)
		dest := url.URL{Path: r.URL.Path, RawQuery: q.Encode()}
		http.Redirect(w, r, dest.String(), http.StatusSeeOther)
		return true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Signed links: the link is looked at first. A valid one is exchanged for a fresh cookie and
		// the person is sent to the clean address even when a valid cookie is already there, so a live
		// link never stays in the address bar or the history. An invalid one is not a reason to refuse
		// a valid cookie. (Legacy: the cookie first, as the demo always did.)
		if links != nil && openWithLink(w, r) {
			return
		}
		if c, err := r.Cookie(CookieName); err == nil {
			var until time.Time
			ok := false
			if links == nil {
				ok = equal(c.Value, legacy)
			} else if exp, err := links.Session(s.o.AccessToken, c.Value, s.o.Now()); err == nil {
				ok, until = true, time.Unix(exp, 0)
			}
			if ok {
				if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get(CSRFHeader) != "1" {
					writeError(w, http.StatusForbidden, errors.New("missing request header"))
					return
				}
				if !until.IsZero() {
					ctx, cancel := context.WithDeadline(r.Context(), until)
					defer cancel()
					r = r.WithContext(ctx)
				}
				next.ServeHTTP(w, r)
				return
			}
		}
		if links == nil && openWithLink(w, r) {
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeError(w, http.StatusUnauthorized, errors.New("open the demo from the link Launchpad shows"))
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		if links != nil {
			_, _ = io.WriteString(w, "This demo needs a link from Launchpad. A link expires after 24 hours: open the demo from Launchpad again.\n")
			return
		}
		_, _ = io.WriteString(w, "This demo needs the link Launchpad shows, which carries its access token.\n")
	})
}

// exchange turns the ?access= value into the cookie it earns, and how long that cookie lives.
// Legacy: the raw access token earns the hash, for 7 days. Signed: only a link that verifies
// earns a cookie, which lives until the link expires.
func (s *Service) exchange(token string) (value string, maxAge int, ok bool) {
	if s.o.Links == nil {
		if !equal(token, s.o.AccessToken) {
			return "", 0, false
		}
		return cookieValue(s.o.AccessToken), 7 * 24 * 3600, true
	}
	now := s.o.Now()
	exp, err := s.o.Links.Link(token, now)
	if err != nil {
		return "", 0, false
	}
	left := exp - now.Unix()
	if left <= 0 {
		return "", 0, false
	}
	return SessionCookie(s.o.AccessToken, exp), int(left), true
}

// viaHTTPS reports whether the viewer used HTTPS, as the proxies in front say.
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

// decode reads one JSON value into v. Unknown fields (unless strict is false) and anything
// after the value are refused: the browser and the workers have a fixed vocabulary, and an extra field is a
// mistake or an attempt to set what is not theirs to set.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeJSON(w, r, v, true)
}

// lenientJSON reads one JSON value from b into v. Fields v does not have are ignored (the control
// hook's, so that a newer Launchpad can add one), and anything after the value is refused.
func lenientJSON(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("data after the JSON value")
	}
	return nil
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any, strict bool) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, errors.New("the request is not valid JSON of the expected shape"))
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, errors.New("the request has data after the JSON value"))
		return false
	}
	return true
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
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		files.ServeHTTP(w, r)
	})
}
