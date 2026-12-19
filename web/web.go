// Package web is gantry's HTTP layer, over net/http's ServeMux. Handlers
// return an error, and one place turns errors into responses:
//
//	func (c Controller) Show(w http.ResponseWriter, r *http.Request) error {
//		post, err := c.Q.GetPost(r.Context(), web.ID(r, "id"))
//		if err != nil {
//			return err // no such row: the 404 page
//		}
//		return web.Render(w, r, http.StatusOK, show(post))
//	}
//
// Router.Handler wraps the routes in the middleware every app wants: gzip,
// panics recovered, security headers, cross-origin form protection, and
// method override for HTML forms.
//
// At start, the package tells Go's runtime four fifths of the least memory
// the process may have (its cgroup's limit, any above it the mount shows,
// and the machine's) as its memory limit. Go's collector otherwise lets the
// heap grow to twice what's live, whatever the machine has: in 2 GB, an app
// holding 1 GB live is killed for want of memory it had no use for. The
// fifth left over is for what the runtime doesn't count: the kernel's side
// of every open connection, and SQLite's own memory. GOMEMLIMIT, when it's
// set, is the operator's, and is left as it is.
package web

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/scttymn/gantry/internal/env"
)

// Handler is a request handler that can fail. An error it returns before
// writing anything becomes the error page for its status (see StatusOf).
type Handler func(w http.ResponseWriter, r *http.Request) error

// ErrorPage writes the app's page for an error status. The router calls it
// only for a browser (WantsHTML), and if it panics, serves the app's public
// <status>.html instead (Router.Public).
type ErrorPage func(w http.ResponseWriter, r *http.Request, status int)

// Error carries the status a handler wants: web.Status(422, err).
type Error struct {
	Status int
	Err    error
}

func (e *Error) Error() string {
	if e.Err == nil {
		return http.StatusText(e.Status)
	}
	return e.Err.Error()
}

func (e *Error) Unwrap() error { return e.Err }

// Status is an error answered with status. err may be nil.
func Status(status int, err error) error { return &Error{Status: status, Err: err} }

// NotFound is the 404 page.
var NotFound = Status(http.StatusNotFound, nil)

// StatusOf is the status an error is answered with:
//   - an *Error's own status
//   - 404 for a row that doesn't exist (sql.ErrNoRows)
//   - 413 for a body over its limit
//   - 422 for Invalid
//   - an error's own, when it says (an HTTPStatus method: db.ErrStale's 409)
//   - 500 for anything else
func StatusOf(err error) int {
	var e *Error
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &e):
		return e.Status
	case errors.Is(err, sql.ErrNoRows):
		return http.StatusNotFound
	case errors.As(err, &tooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.As(err, new(Invalid)):
		return http.StatusUnprocessableEntity
	}
	var own interface{ HTTPStatus() int }
	if errors.As(err, &own) {
		return own.HTTPStatus()
	}
	return http.StatusInternalServerError
}

// Router is the app's routes.
type Router struct {
	Log       *slog.Logger
	ErrorPage ErrorPage
	// for Cached routes; nil: they aren't cached
	Cache *PageCache
	// Public is the app's public folder (assets.All), where its error pages
	// are: an error is its <status>.html when the app has one.
	Public PublicFiles
	// Proxies is which peers are trusted proxies, and the header they name
	// the visitor's address in; the zero value trusts private networks.
	Proxies Proxies
	// Security is HSTS and the Content-Security-Policy, sent with the
	// headers every response gets; the zero value sends neither.
	Security Security
	// Hosts are the hosts the app answers to (Rails' config.hosts): any
	// when empty, else a request for another is refused, 403. "example.com"
	// is that host, ".example.com" it and its subdomains. /up answers any.
	Hosts []string
	// TimeZone is the app's (Rails' config.time_zone), every request's until
	// web.SetZone changes it: UTC when nil.
	TimeZone             *time.Location
	mux                  *http.ServeMux
	root                 *Scope
	routes               []Route
	constraints          []constrained
	crossOriginCallbacks []string
}

// NewRouter is an empty router. page may be nil: errors are then answered
// with their status text.
func NewRouter(log *slog.Logger, page ErrorPage) *Router {
	rt := &Router{Log: log, ErrorPage: page, mux: http.NewServeMux()}
	rt.root = &Scope{rt: rt, mux: rt.mux}
	rt.root.add("GET /up", http.HandlerFunc(Up), Route{})
	return rt
}

// Wrap makes h an http.Handler, answering its error.
func (rt *Router) Wrap(h Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tw := &trackingWriter{ResponseWriter: w}
		if err := h(tw, r); err != nil {
			rt.Fail(tw, r, err)
		}
	})
}

// Fail answers err: its error page, unless the client has gone (then
// nothing) or the response has started (then it's logged and the
// connection is cut, so the client sees an error, not a whole-looking one).
// An error that says when to come back (a RetryAfter method, as a refusal
// by auth.Throttle has) sends it as Retry-After, in whole seconds.
func (rt *Router) Fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
		return
	}
	status := StatusOf(err)
	if status >= 500 {
		rt.Log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	}
	if tw, ok := w.(*trackingWriter); ok && tw.wrote {
		if status < 500 {
			rt.Log.Warn("error after the response started", "path", r.URL.Path, "err", err)
		}
		panic(http.ErrAbortHandler)
	}
	var later interface{ RetryAfter() time.Duration }
	if errors.As(err, &later) && later.RetryAfter() > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(int64((later.RetryAfter()+time.Second-1)/time.Second), 10))
	}
	rt.answer(w, r, status, err)
}

// Error answers with status, with no error to tell (see answer): a page
// for a browser, JSON for a client asking for it, else the bare status.
func (rt *Router) Error(w http.ResponseWriter, r *http.Request, status int) {
	rt.answer(w, r, status, nil)
}

// WantsHTML: a request for a page, not a file or data. An extension other
// than .html, or an Accept header naming neither HTML nor anything, isn't.
func WantsHTML(r *http.Request) bool {
	if ext := path.Ext(r.URL.Path); ext != "" && ext != ".html" {
		return false
	}
	accept := r.Header.Get("Accept")
	return accept == "" || strings.Contains(accept, "text/html") || strings.Contains(accept, "*/*")
}

// Handler is the routes inside gantry's middleware, with the error page for
// any path nothing else matches. Outermost first:
//   - NoStoreOnErrors: an error answer is never cached
//   - compress: gzip for text
//   - in development, Reload (pages reload when the code changes) and
//     Development (source warnings), or Timing alone
//   - Recover: a panic is the 500 page, logged
//   - Current, where the request comes from (Proxies), and Hosts
//   - Headers, with Security's, and cross-origin protection: a form posted
//     from another site is refused with 422, except at a CrossOriginCallback
//   - MethodOverride: HTML forms can PUT, PATCH and DELETE, with bodies capped
//
// A WebSocket route belongs on the Router too. The wrappers pass Hijack
// through, and Proxies still records ClientIP for the upgrade request.
func (rt *Router) Handler() http.Handler {
	memory.say(rt.Log)
	rt.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { rt.Error(w, r, http.StatusNotFound) })
	var h http.Handler = http.HandlerFunc(rt.route)
	h = MethodOverride(h, DefaultBodyLimits)
	h = CrossOrigin(h, func(w http.ResponseWriter, r *http.Request) { rt.Error(w, r, http.StatusUnprocessableEntity) }, rt.crossOriginCallbacks...)
	h = rt.Security.Headers(h)
	h = rt.arrive(h)
	h = withCurrent(h)
	h = rt.Recover(h)
	if env.Development() {
		if os.Getenv("GANTRY_DEV_WARNINGS") == "false" {
			h = Timing(h, rt.Log)
		} else {
			h = Development(h, ".", rt.Log)
		}
		if os.Getenv("GANTRY_DEV_RELOAD") != "false" {
			h = Reload(h)
		}
	}
	return NoStoreOnErrors(compressHandler(h))
}

// NoStoreOnErrors marks every answer of 400 or more Cache-Control: no-store.
// During a deploy two versions serve at once, each with its own
// fingerprinted assets, so a request for the new stylesheet can land on the
// old version and 404; with no Cache-Control a CDN (Cloudflare) keeps that
// 404 at its edge long after the deploy.
func NoStoreOnErrors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&noStoreWriter{ResponseWriter: w}, r)
	})
}

type noStoreWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *noStoreWriter) WriteHeader(status int) {
	if !w.wrote && status >= 400 {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.wrote = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *noStoreWriter) Write(b []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the connection (flushes, and
// write deadlines for a stream).
func (w *noStoreWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// ID is the path value name as an int64: 0 when it isn't one, which no row
// has, so a lookup finds nothing and the page is a 404.
func ID(r *http.Request, name string) int64 {
	id, _ := strconv.ParseInt(r.PathValue(name), 10, 64)
	return id
}

// Up answers a health check without touching the database.
func Up(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte("up\n"))
}

type trackingWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *trackingWriter) WriteHeader(code int) {
	w.wrote = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *trackingWriter) Write(b []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(b)
}

func (w *trackingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// IDText is an id for a path: "7".
func IDText(id int64) string { return strconv.FormatInt(id, 10) }
