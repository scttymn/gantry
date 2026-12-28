package auth

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/token"
	"github.com/scttymn/gantry/web"
)

// Session is a signed-in browser.
type Session struct {
	ID         int64
	UserID     int64
	CreatedAt  time.Time
	LastSeenAt time.Time
}

const cookieForever = 20 * 365 * 24 * time.Hour

// StartSession records a new session for the user and sets its cookie,
// lasting for Lifetime, or until sign-out (Rails 8's permanent cookie) when
// Lifetime is NoLimit. It drops an email change that an earlier sign-in in
// this browser left pending. ErrSignInChanged: the user came from
// Authenticate or VerifyLoginCode, and their password or email has changed
// since, so what they signed in with no longer counts.
func (a *Auth) StartSession(w http.ResponseWriter, r *http.Request, u User) (Session, error) {
	key, digest := token.New("")
	now := a.now()
	s := Session{UserID: u.ID, CreatedAt: now, LastSeenAt: now}
	query, args := `INSERT INTO sessions (user_id, token_digest, ip_address, user_agent, created_at, last_seen_at) VALUES ($1, $2, $3, $4, $5, $5) RETURNING id`,
		[]any{u.ID, digest, web.ClientIP(r), r.UserAgent(), now}
	if a.Bind != nil {
		query = `INSERT INTO sessions (user_id, token_digest, ip_address, user_agent, created_at, last_seen_at, bound_to) VALUES ($1, $2, $3, $4, $5, $5, $6) RETURNING id`
		args = append(args, a.Bind(r))
	}
	err := a.DB.Tx(r.Context(), func(tx *db.Tx) error {
		if u.provedWith != "" {
			if err := a.lockEmail(r.Context(), tx, u); err != nil {
				return err
			}
		}
		return tx.QueryRowContext(r.Context(), query, args...).Scan(&s.ID)
	})
	if err != nil {
		return Session{}, err
	}
	lasts := limit(a.Lifetime, defaultLifetime)
	if lasts == 0 {
		lasts = cookieForever
	}
	web.SetCookie(w, r, a.cookie(), key, lasts)
	web.ClearCookie(w, changeCookie)
	return s, nil
}

func (a *Auth) ended(created, seen, now time.Time) bool {
	lifetime, idle := limit(a.Lifetime, defaultLifetime), limit(a.Idle, defaultIdle)
	return (lifetime > 0 && !now.Before(created.Add(lifetime))) || (idle > 0 && !now.Before(seen.Add(idle)))
}

const touchEvery = time.Hour

// ErrNoSession is a request, or a session, that isn't signed in (any more).
var ErrNoSession = errors.New("auth: not signed in")

type signedIn struct {
	by      *Auth
	user    User
	session Session
}

type signedInKey struct{}

var currentSignedIn = web.NewKey[signedIn]("auth.session")

func signedInFrom(r *http.Request) (signedIn, bool) {
	if in, ok := r.Context().Value(signedInKey{}).(signedIn); ok {
		return in, true
	}
	return web.Get(r, currentSignedIn)
}

// Session is the live session a request carries, and its user: for a
// handler that answers a visitor who isn't signed in itself, or ties a
// WebSocket to the session that opened it. ErrNoSession: there is none. Any
// other error is a lookup that failed, which says nothing of the visitor.
// After Require, Required or RequiredRecently it reads no database.
func (a *Auth) Session(r *http.Request) (User, Session, error) {
	if in, ok := signedInFrom(r); ok && in.by == a {
		return in.user, in.session, nil
	}
	c, err := r.Cookie(a.cookie())
	if err != nil || c.Value == "" {
		return User{}, Session{}, ErrNoSession
	}
	var u User
	var s Session
	bound := "''"
	if a.Bind != nil {
		bound = "s.bound_to"
	}
	var boundTo string
	err = a.DB.Read.QueryRowContext(r.Context(), `SELECT s.id, s.user_id, s.created_at, s.last_seen_at, `+bound+`, COALESCE(i.email_address, '')
		FROM sessions s LEFT JOIN auth_identities i ON i.user_id = s.user_id AND i.provider = 'email' WHERE s.token_digest = $1`, token.Digest(c.Value)).
		Scan(&s.ID, &s.UserID, &s.CreatedAt, &s.LastSeenAt, &boundTo, &u.EmailAddress)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, Session{}, ErrNoSession
	}
	if err != nil {
		return User{}, Session{}, err
	}
	u.ID = s.UserID
	if a.Bind != nil && boundTo != a.Bind(r) {
		return User{}, Session{}, ErrNoSession
	}
	now := a.now()
	if a.ended(s.CreatedAt, s.LastSeenAt, now) {
		if err := a.EndSession(r.Context(), s.ID); err != nil {
			a.logger().Error("auth: an ended session", "err", err)
		}
		return User{}, Session{}, ErrNoSession
	}
	if now.Sub(s.LastSeenAt) >= touchEvery {
		if _, err := a.DB.Write.ExecContext(r.Context(), `UPDATE sessions SET last_seen_at = $1 WHERE id = $2`, now, s.ID); err == nil {
			s.LastSeenAt = now
		}
	}
	return u, s, nil
}

func (a *Auth) sessionOf(r *http.Request) (User, Session, bool) {
	u, s, err := a.Session(r)
	if err != nil && !errors.Is(err, ErrNoSession) {
		a.logger().Error("auth: session lookup", "err", err)
	}
	return u, s, err == nil
}

// RenewSession gives a session a new token, and this browser its cookie:
// any copy of the old cookie stops working. The session keeps its id, its
// age and whatever the app ties to it. Call it once the session's user has
// changed how they sign in (ConfirmEmailChange). ErrNoSession: the session
// ended meanwhile.
func (a *Auth) RenewSession(w http.ResponseWriter, r *http.Request, s Session) error {
	key, digest := token.New("")
	err := a.DB.Tx(r.Context(), func(tx *db.Tx) (err error) {
		if s, err = a.lockSession(r.Context(), tx, s); err != nil {
			return err
		}
		_, err = tx.ExecContext(r.Context(), `UPDATE sessions SET token_digest = $1 WHERE id = $2`, digest, s.ID)
		return err
	})
	if err != nil {
		return err
	}
	lasts := cookieForever
	if lifetime := limit(a.Lifetime, defaultLifetime); lifetime > 0 {
		lasts = s.CreatedAt.Add(lifetime).Sub(a.now())
	}
	web.SetCookie(w, r, a.cookie(), key, lasts)
	return nil
}

func (a *Auth) lockSession(ctx context.Context, tx *db.Tx, s Session) (Session, error) {
	err := tx.QueryRowContext(ctx, `UPDATE sessions SET last_seen_at = last_seen_at WHERE id = $1 AND user_id = $2 RETURNING created_at, last_seen_at`, s.ID, s.UserID).
		Scan(&s.CreatedAt, &s.LastSeenAt)
	if errors.Is(err, sql.ErrNoRows) || err == nil && a.ended(s.CreatedAt, s.LastSeenAt, a.now()) {
		return Session{}, ErrNoSession
	}
	return s, err
}

// EndSession signs one session out, wherever it is.
func (a *Auth) EndSession(ctx context.Context, id int64) error {
	return a.DB.Tx(ctx, func(tx *db.Tx) error { return a.endWhere(ctx, tx, `id = $1`, id) })
}

// EndOtherSessions signs the session's user out everywhere but there: "sign
// out my other devices". A Session with only a UserID ends them all.
func (a *Auth) EndOtherSessions(ctx context.Context, keep Session) error {
	return a.DB.Tx(ctx, func(tx *db.Tx) error { return a.endOthers(ctx, tx, keep) })
}

func (a *Auth) endOthers(ctx context.Context, tx *db.Tx, keep Session) error {
	if _, err := lockedByID(ctx, tx, keep.UserID); err != nil && !errors.Is(err, ErrNoUser) {
		return err
	}
	return a.endWhere(ctx, tx, `user_id = $1 AND id <> $2`, keep.UserID, keep.ID)
}

// SignOut ends the request's session and clears its cookies, as the logout
// route does, for an app that answers sign-out itself.
func (a *Auth) SignOut(w http.ResponseWriter, r *http.Request) error {
	if c, err := r.Cookie(a.cookie()); err == nil && c.Value != "" {
		err := a.DB.Tx(r.Context(), func(tx *db.Tx) error {
			return a.endWhere(r.Context(), tx, `token_digest = $1`, token.Digest(c.Value))
		})
		if err != nil {
			return err
		}
	}
	web.ClearCookie(w, a.cookie())
	web.ClearCookie(w, codeCookie)
	web.ClearCookie(w, changeCookie)
	return nil
}

func (a *Auth) endWhere(ctx context.Context, tx *db.Tx, where string, args ...any) error {
	rows, err := tx.QueryContext(ctx, `DELETE FROM sessions WHERE `+where+` RETURNING id, user_id, created_at, last_seen_at`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ended []Session
	for rows.Next() {
		var s Session
		if err := rows.Scan(&s.ID, &s.UserID, &s.CreatedAt, &s.LastSeenAt); err != nil {
			return err
		}
		ended = append(ended, s)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(ended) > 0 && a.SessionsEnded != nil {
		tx.AfterCommit(func() { a.SessionsEnded(ended) })
	}
	return nil
}

const sessionsPerQuery = 500

// LiveSessions is which of these sessions are signed in still, by id. Ask it
// now and then for the sessions an app holds connections open for: it finds
// the ones that ran out, or that another process ended, which SessionsEnded
// says nothing of.
func (a *Auth) LiveSessions(ctx context.Context, ids []int64) (map[int64]bool, error) {
	now, live := a.now(), make(map[int64]bool, len(ids))
	for some := range slices.Chunk(ids, sessionsPerQuery) {
		if err := a.addLive(ctx, some, now, live); err != nil {
			return nil, err
		}
	}
	return live, nil
}

func (a *Auth) addLive(ctx context.Context, ids []int64, now time.Time, live map[int64]bool) error {
	places, args := make([]string, len(ids)), make([]any, len(ids))
	for i, id := range ids {
		places[i], args[i] = "$"+strconv.Itoa(i+1), id
	}
	rows, err := a.DB.Read.QueryContext(ctx, `SELECT id, created_at, last_seen_at FROM sessions WHERE id IN (`+strings.Join(places, ", ")+`)`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var s Session
		if err := rows.Scan(&s.ID, &s.CreatedAt, &s.LastSeenAt); err != nil {
			return err
		}
		if !a.ended(s.CreatedAt, s.LastSeenAt, now) {
			live[s.ID] = true
		}
	}
	return rows.Err()
}

// Current is the signed-in user of a request that went through Require,
// Required or RequiredRecently.
func Current(r *http.Request) (User, bool) {
	in, ok := signedInFrom(r)
	return in.user, ok
}

// CurrentSession is the session of such a request.
func CurrentSession(r *http.Request) (Session, bool) {
	in, ok := signedInFrom(r)
	return in.session, ok
}

// SignedIn reports whether the request carries a live session, for a page
// that looks different to someone signed in but doesn't need them (the
// sign-in page's own layout, say). It reads the sessions table.
func (a *Auth) SignedIn(r *http.Request) bool {
	_, _, ok := a.sessionOf(r)
	return ok
}

// HasSessionCookie reports whether the request carries a session cookie,
// live or not, without reading the database: cheap enough for every
// request, as web.PageCache.Skip is asked.
func (a *Auth) HasSessionCookie(r *http.Request) bool {
	c, err := r.Cookie(a.cookie())
	return err == nil && c.Value != ""
}

const returnToCookie = "return_to"

// Require lets signed-in users through, with their user in the request
// (Current). Anyone else goes to sign in, and comes back here after.
func (a *Auth) Require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, s, ok := a.sessionOf(r)
		if !ok {
			web.SetCookie(w, r, returnToCookie, a.Signer.Sign(returnToCookie, r.URL.RequestURI()), time.Hour)
			http.Redirect(w, r, a.paths().Login, http.StatusFound)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), signedInKey{}, signedIn{a, u, s})))
	})
}

// Required is Require as a filter, for a scope's pipeline (Rails'
// before_action :require_authentication): signed-in users go on, their
// user in Current; anyone else goes to sign in, and comes back after.
//
//	rt.Scope("/admin", web.Pipeline{a.Auth.Required}, func(s *web.Scope) { ... })
func (a *Auth) Required(w http.ResponseWriter, r *http.Request) error {
	u, s, ok := a.sessionOf(r)
	if !ok {
		web.SetCookie(w, r, returnToCookie, a.Signer.Sign(returnToCookie, r.URL.RequestURI()), time.Hour)
		http.Redirect(w, r, a.paths().Login, http.StatusFound)
		return nil
	}
	web.Set(r, currentSignedIn, signedIn{a, u, s})
	return nil
}

// RequiredRecently is Required for a page that changes how its user signs
// in, as the change-email pages do: the session must also have started in
// the last ten minutes, so a stolen session cookie alone can't use the
// page. Anyone else signs in (again), and comes back after.
func (a *Auth) RequiredRecently(w http.ResponseWriter, r *http.Request) error {
	u, s, ok := a.sessionOf(r)
	if !ok || !a.recent(s.CreatedAt) {
		a.signInAgain(w, r, r.URL.RequestURI(), "Sign in again to continue.", ok)
		return nil
	}
	web.Set(r, currentSignedIn, signedIn{a, u, s})
	return nil
}

func (a *Auth) signInAgain(w http.ResponseWriter, r *http.Request, back, alert string, signedIn bool) {
	web.SetCookie(w, r, returnToCookie, a.Signer.Sign(returnToCookie, back), time.Hour)
	if signedIn {
		a.flash().Set(w, r, "alert", alert)
	}
	http.Redirect(w, r, a.paths().Login, http.StatusSeeOther)
}
