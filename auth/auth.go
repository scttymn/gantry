// Package auth signs people in: email and password, sessions, and password
// reset by emailed link, or passwordless email codes (EmailCodes). It works
// on tables the app owns, as Rails 8's
// authentication generator leaves them (so a Rails app's users carry over,
// bcrypt hashes and all):
//
//	users:    id, email_address (unique, lowercased), password_digest,
//	          created_at, updated_at
//	sessions: id, user_id, token_digest (unique), ip_address, user_agent,
//	          created_at, last_seen_at (and bound_to, with Bind)
//
// A session's cookie holds a random token and the table holds its SHA-256,
// so a copy of the database signs nobody in, and ending a session is
// deleting its row. Reset links are signed with the app's key, which in
// production is SECRET_KEY, outside the database too (sign.Key). Only routes
// wrapped in Require look a session up: public pages never touch the
// sessions table.
//
// Sign-in takes as long for an email with no user as for a wrong password:
// it checks a hash made for the purpose. Sign-out is POST or DELETE, never
// GET: cross-origin protection guards only the methods that change state,
// and a link or redirect from any site could sign its visitors out. A
// password reset answers at once, and the same, whether or not the address
// is a user's, so the form can't be used to find out who has an account. Its
// link isn't queued as a job (the jobs table would keep a working link),
// stops working once the password changes, and its pages are kept out of
// caches and its token out of the Referer of anything they load, link or
// redirect to. A fixed number of reset emails are in flight at once; past
// it a request gets the usual answer and no email, so a flood can't pile up
// lookups and mail connections.
package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/mail"
	"github.com/scttymn/gantry/sign"
	"github.com/scttymn/gantry/token"
	"github.com/scttymn/gantry/web"
)

// User is someone who can sign in.
type User struct {
	ID             int64
	EmailAddress   string
	PasswordDigest string
}

// Session is a signed-in browser.
type Session struct {
	ID         int64
	UserID     int64
	CreatedAt  time.Time
	LastSeenAt time.Time
}

// Page is what gantry gives a view: the flash message for it, and where
// the sign-in pages are (for its forms' actions and links).
type Page struct {
	Notice, Alert string
	// response status for custom views; zero means 200
	Status int
	// the address a code went to; on the change-email form, the current one
	EmailAddress string
	Paths        Paths
	Social       []SocialButton
}

// Views draw the sign-in pages. Each writes the whole response, so an app
// draws them in its own layout (and may read its database to do so).
// gantry's defaults (DefaultViews) are plain forms.
type Views struct {
	Identities  func(http.ResponseWriter, *http.Request, Page) error
	Setup       func(w http.ResponseWriter, r *http.Request, p Page) error
	Login       func(w http.ResponseWriter, r *http.Request, p Page) error
	RequestCode func(w http.ResponseWriter, r *http.Request, p Page) error
	VerifyCode  func(w http.ResponseWriter, r *http.Request, p Page) error
	// the signed-in user's form for a new address (EmailAddress is the
	// current one), and the form for the code sent there
	ChangeEmail       func(w http.ResponseWriter, r *http.Request, p Page) error
	VerifyEmailChange func(w http.ResponseWriter, r *http.Request, p Page) error
	ForgotPassword    func(w http.ResponseWriter, r *http.Request, p Page) error
	EditPassword      func(w http.ResponseWriter, r *http.Request, p Page, token string) error
}

// Paths are where the sign-in pages are. Zero values take the defaults.
type Paths struct {
	// "/login": GET the form, POST to sign in
	Login string
	// "/logout": POST (or DELETE) to sign out
	Logout string
	// "/passwords": /new, POST, /{token}/edit, PUT or PATCH /{token}
	Passwords string
	// "/": where sign-in lands when nothing asked to come back
	AfterLogin string
}

// Auth is an app's sign-in.
type Auth struct {
	DB     *db.DB
	Signer sign.Signer
	// EmailCodes opts into passwordless email-code login. Nil preserves
	// password login. Signup is a separate explicit option.
	EmailCodes *EmailCodes
	// optional Apple/Google identities, sharing ordinary sessions
	Social *Social
	// optional one-time installation setup for password auth
	FirstUser *FirstUser
	// Mail sends login codes or password reset links. Nil: no reset by email (an app that
	// sends no email): its pages aren't mounted, and Page.Paths.Passwords is
	// blank, so the sign-in page doesn't offer it.
	Mail mail.Sender
	// who authentication emails are from
	From string
	// URL is an absolute address on the site for path, for emailed links:
	// the app's configured host, never the request's, which whoever asks
	// could set to their own.
	URL   func(path string) string
	Views Views
	Paths Paths
	// Rules are the app's rules for a new password: none means it's
	// acceptable. DefaultRules when nil.
	Rules  func(password, confirmation string) []string
	Limits *web.Limits
	Log    *slog.Logger
	Now    func() time.Time
	// Cookie is the session cookie's name: "session" when empty.
	Cookie string
	// Idle ends a session unused this long (Devise's timeoutable), and
	// Lifetime one this long after sign-in (Phoenix's session validity,
	// Django's cookie age). Zero is 30 days unused and 90 days after
	// sign-in; NoLimit is never, as Rails 8's generator. Use is written at
	// most hourly, so Idle counts in hours. An ended session is deleted
	// when it's next shown.
	Idle, Lifetime time.Duration
	// Bind ties a session to something about the request that made it: the
	// network it came through, or its address (CodeIgniter's match_ip). A
	// session works only for requests with the same value; the value is
	// kept in the sessions table's bound_to column, which the app adds to
	// use it.
	Bind func(r *http.Request) string
	// Attempt, when set, is asked before each sign-in and each step of an
	// email change, after the per-address limit: false turns it away ("Try
	// again later."). Failed is told of each wrong password or code, with
	// the address it was for. Together they're an app's own policy: a cap
	// on failures from every address, a lockout, an audit log.
	Attempt func(r *http.Request) bool
	Failed  func(r *http.Request, email string)

	inFlight *sends
}

const (
	msgBadLogin     = "Try another email address or password."
	msgTooMany      = "Try again later."
	msgResetSent    = "Password reset instructions sent (if user with that email address exists)."
	msgResetInvalid = "Password reset link is invalid or has expired."
	msgResetDone    = "Password has been reset."
)

// ResetValidity is how long a reset link works, as Rails'.
const ResetValidity = 15 * time.Minute

// NoLimit, as Idle or Lifetime, never ends a session for that reason: any
// negative duration does the same.
const NoLimit time.Duration = -1

const (
	defaultIdle     = 30 * 24 * time.Hour
	defaultLifetime = 90 * 24 * time.Hour
)

func limit(d, fallback time.Duration) time.Duration {
	switch {
	case d == 0:
		return fallback
	case d < 0:
		return 0
	}
	return d
}

var bcryptCost = 12

func (a *Auth) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Auth) cookie() string {
	if a.Cookie != "" {
		return a.Cookie
	}
	return "session"
}

func (a *Auth) paths() Paths {
	p := a.Paths
	if p.Login == "" {
		p.Login = "/login"
	}
	if p.Logout == "" {
		p.Logout = "/logout"
	}
	if p.Passwords == "" {
		p.Passwords = "/passwords"
	}
	if p.AfterLogin == "" {
		p.AfterLogin = "/"
	}
	return p
}

func (a *Auth) views() Views {
	v, d := a.Views, DefaultViews()
	if v.Identities == nil {
		v.Identities = d.Identities
	}
	if v.Setup == nil {
		v.Setup = d.Setup
	}
	if v.Login == nil {
		v.Login = d.Login
	}
	if v.RequestCode == nil {
		v.RequestCode = d.RequestCode
	}
	if v.VerifyCode == nil {
		v.VerifyCode = d.VerifyCode
	}
	if v.ChangeEmail == nil {
		v.ChangeEmail = d.ChangeEmail
	}
	if v.VerifyEmailChange == nil {
		v.VerifyEmailChange = d.VerifyEmailChange
	}
	if v.ForgotPassword == nil {
		v.ForgotPassword = d.ForgotPassword
	}
	if v.EditPassword == nil {
		v.EditPassword = d.EditPassword
	}
	return v
}

func (a *Auth) flash() web.Flash { return web.Flash{Signer: a.Signer} }

// Normalize is how an email is stored and looked up: trimmed, lowercased.
func Normalize(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// DefaultRules: 8 to 72 bytes (bcrypt reads no further), confirmed.
func DefaultRules(password, confirmation string) []string {
	var errs []string
	switch {
	case password == "":
		return []string{"Password can't be blank"}
	case len(password) > 72:
		errs = append(errs, "Password is too long (maximum is 72 bytes)")
	case len(password) < 8:
		errs = append(errs, "Password is too short (minimum is 8 characters)")
	}
	if confirmation != password {
		errs = append(errs, "Password confirmation doesn't match Password")
	}
	return errs
}

func (a *Auth) rules(password, confirmation string) []string {
	if a.Rules != nil {
		return a.Rules(password, confirmation)
	}
	return DefaultRules(password, confirmation)
}

// Hash is a password's bcrypt hash.
func Hash(password string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	return string(h), err
}

var dummy = sync.OnceValue(func() []byte {
	h, _ := bcrypt.GenerateFromPassword([]byte("no such user"), bcryptCost)
	return h
})

// ErrNoUser is an email or id with no user behind it.
var ErrNoUser = errors.New("auth: no such user")

func (a *Auth) findBy(ctx context.Context, q db.Querier, column string, v any) (User, error) {
	var u User
	err := q.QueryRowContext(ctx, `SELECT id, email_address, password_digest FROM users WHERE `+column+` = $1`, v).
		Scan(&u.ID, &u.EmailAddress, &u.PasswordDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNoUser
	}
	return u, err
}

// FindByEmail is the user with this email.
func (a *Auth) FindByEmail(ctx context.Context, email string) (User, error) {
	return a.findBy(ctx, a.DB.Read, "email_address", Normalize(email))
}

// Find is the user with this id.
func (a *Auth) Find(ctx context.Context, id int64) (User, error) {
	return a.findBy(ctx, a.DB.Read, "id", id)
}

// Authenticate is the user with this email and password.
func (a *Auth) Authenticate(ctx context.Context, email, password string) (User, bool) {
	u, err := a.FindByEmail(ctx, email)
	if err != nil {
		_ = bcrypt.CompareHashAndPassword(dummy(), []byte(password))
		return User{}, false
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordDigest), []byte(password)) != nil {
		return User{}, false
	}
	return u, true
}

// CreateUser adds a user with this email and password (the rules aren't
// checked: that's the caller's form).
func (a *Auth) CreateUser(ctx context.Context, email, password string) (User, error) {
	digest, err := Hash(password)
	if err != nil {
		return User{}, err
	}
	finishSetup := false
	if a.setupEnabled() {
		if err := a.DB.Read.QueryRowContext(ctx, `SELECT NOT completed FROM auth_setup WHERE id=1`).Scan(&finishSetup); err != nil {
			return User{}, err
		}
	}
	now := a.now()
	u := User{EmailAddress: Normalize(email), PasswordDigest: digest}
	err = a.DB.Tx(ctx, func(tx *db.Tx) error {
		if finishSetup {
			if _, _, err := a.setupLock(ctx, tx); err != nil {
				return err
			}
		}
		if err := tx.QueryRowContext(ctx, `INSERT INTO users (email_address, password_digest, created_at, updated_at) VALUES ($1, $2, $3, $3) RETURNING id`, u.EmailAddress, u.PasswordDigest, now).Scan(&u.ID); err != nil {
			return err
		}
		if finishSetup {
			if err := a.completeSetup(ctx, tx); err != nil {
				return err
			}
			tx.AfterCommit(a.removeSetupCode)
		}
		return nil
	})
	return u, err
}

// SetPassword saves a new password and ends every session the user had, so
// a reset locks out whoever else was signed in.
func (a *Auth) SetPassword(ctx context.Context, userID int64, password string) error {
	digest, err := Hash(password)
	if err != nil {
		return err
	}
	return a.DB.Tx(ctx, func(tx *db.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET password_digest = $1, updated_at = $2 WHERE id = $3`, digest, a.now(), userID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = $1`, userID)
		return err
	})
}

// StartSession records a new session for the user and sets its cookie,
// lasting for Lifetime, or until sign-out (Rails 8's permanent cookie) when
// Lifetime is NoLimit. It drops an email change that an earlier sign-in in
// this browser left pending.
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
	if err := a.DB.Write.QueryRowContext(r.Context(), query, args...).Scan(&s.ID); err != nil {
		return Session{}, err
	}
	lasts := limit(a.Lifetime, defaultLifetime)
	if lasts == 0 {
		lasts = 20 * 365 * 24 * time.Hour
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

func (a *Auth) sessionOf(r *http.Request) (User, Session, bool) {
	c, err := r.Cookie(a.cookie())
	if err != nil || c.Value == "" {
		return User{}, Session{}, false
	}
	var u User
	var s Session
	bound := "''"
	if a.Bind != nil {
		bound = "s.bound_to"
	}
	var boundTo string
	err = a.DB.Read.QueryRowContext(r.Context(), `SELECT s.id, s.user_id, s.created_at, s.last_seen_at, `+bound+`, u.email_address, u.password_digest
		FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.token_digest = $1`, token.Digest(c.Value)).
		Scan(&s.ID, &s.UserID, &s.CreatedAt, &s.LastSeenAt, &boundTo, &u.EmailAddress, &u.PasswordDigest)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) && a.Log != nil {
			a.Log.Error("auth: session lookup", "err", err)
		}
		return User{}, Session{}, false
	}
	u.ID = s.UserID
	if a.Bind != nil && boundTo != a.Bind(r) {
		return User{}, Session{}, false
	}
	now := a.now()
	if a.ended(s.CreatedAt, s.LastSeenAt, now) {
		if _, err := a.DB.Write.ExecContext(r.Context(), `DELETE FROM sessions WHERE id = $1`, s.ID); err != nil && a.Log != nil {
			a.Log.Error("auth: an ended session", "err", err)
		}
		return User{}, Session{}, false
	}
	if now.Sub(s.LastSeenAt) >= touchEvery {
		if _, err := a.DB.Write.ExecContext(r.Context(), `UPDATE sessions SET last_seen_at = $1 WHERE id = $2`, now, s.ID); err == nil {
			s.LastSeenAt = now
		}
	}
	return u, s, true
}

type userKey struct{}

var currentUser = web.NewKey[User]("auth.user")

// Current is the signed-in user of a request that went through Require,
// Required or RequiredRecently.
func Current(r *http.Request) (User, bool) {
	if u, ok := r.Context().Value(userKey{}).(User); ok {
		return u, true
	}
	return web.Get(r, currentUser)
}

// SignedIn reports whether the request carries a live session, for a page
// that looks different to someone signed in but doesn't need them (the
// sign-in page's own layout, say). It reads the sessions table.
func (a *Auth) SignedIn(r *http.Request) bool {
	if _, ok := Current(r); ok {
		return true
	}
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
		u, _, ok := a.sessionOf(r)
		if !ok {
			web.SetCookie(w, r, returnToCookie, a.Signer.Sign(returnToCookie, r.URL.RequestURI()), time.Hour)
			http.Redirect(w, r, a.paths().Login, http.StatusFound)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, u)))
	})
}

// Required is Require as a filter, for a scope's pipeline (Rails'
// before_action :require_authentication): signed-in users go on, their
// user in Current; anyone else goes to sign in, and comes back after.
//
//	rt.Scope("/admin", web.Pipeline{a.Auth.Required}, func(s *web.Scope) { ... })
func (a *Auth) Required(w http.ResponseWriter, r *http.Request) error {
	u, _, ok := a.sessionOf(r)
	if !ok {
		web.SetCookie(w, r, returnToCookie, a.Signer.Sign(returnToCookie, r.URL.RequestURI()), time.Hour)
		http.Redirect(w, r, a.paths().Login, http.StatusFound)
		return nil
	}
	web.Set(r, currentUser, u)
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
	web.Set(r, currentUser, u)
	return nil
}

func (a *Auth) signInAgain(w http.ResponseWriter, r *http.Request, back, alert string, signedIn bool) {
	web.SetCookie(w, r, returnToCookie, a.Signer.Sign(returnToCookie, back), time.Hour)
	if signedIn {
		a.flash().Set(w, r, "alert", alert)
	}
	http.Redirect(w, r, a.paths().Login, http.StatusSeeOther)
}

// Routes mounts the sign-in pages on rt: the router, or a scope whose
// filters run first.
func (a *Auth) Routes(rt web.Routes) {
	p := a.paths()
	a.socialRoutes(rt)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.PrepareFirstUser(ctx); err != nil {
		panic(err)
	}
	if a.EmailCodes != nil {
		if err := a.ValidateEmailCodes(); err != nil {
			panic(err)
		}
		for _, query := range []string{`SELECT bucket, hits, last_at, expires_at FROM auth_rate_limits LIMIT 0`, `SELECT user_id, challenge_digest, email_address, code_digest, expires_at, attempts FROM auth_email_changes LIMIT 0`} {
			if _, err := a.DB.Read.ExecContext(ctx, query); err != nil {
				panic(fmt.Sprintf("auth: email codes need the auth_rate_limits and auth_email_changes tables (docs/auth.md, Upgrading email codes): %v", err))
			}
		}
		rt.Handle("GET "+p.Login, a.requestCodePage)
		rt.Handle("POST "+p.Login, a.sendCode)
		rt.Handle("GET "+p.Login+"/verify", a.verifyCodePage)
		rt.Handle("POST "+p.Login+"/verify", a.confirmCode)
		if a.EmailCodes.ChangeEmail {
			rt.Handle("GET "+p.Login+"/email", a.changeEmailPage)
			rt.Handle("POST "+p.Login+"/email", a.requestChange)
			rt.Handle("GET "+p.Login+"/email/verify", a.verifyChangePage)
			rt.Handle("POST "+p.Login+"/email/verify", a.confirmChange)
		}
	} else {
		rt.Handle("GET "+p.Login, a.loginPage)
		rt.Handle("POST "+p.Login, a.login)
		if a.FirstUser != nil {
			rt.Handle("POST "+p.Login+"/setup", a.setupUser)
		}
	}
	rt.Handle("POST "+p.Logout, a.logout)
	rt.Handle("DELETE "+p.Logout, a.logout)
	if a.inFlight == nil {
		a.inFlight = newSends()
	}
	if a.Mail == nil || a.EmailCodes != nil {
		return
	}
	rt.Handle("GET "+p.Passwords+"/new", a.forgotPassword)
	rt.Handle("POST "+p.Passwords, a.sendReset)
	rt.Handle("GET "+p.Passwords+"/{token}/edit", a.editPassword)
	rt.Handle("PUT "+p.Passwords+"/{token}", a.updatePassword)
	rt.Handle("PATCH "+p.Passwords+"/{token}", a.updatePassword)
}

func (a *Auth) page(w http.ResponseWriter, r *http.Request) Page {
	p := Page{Paths: a.paths(), Social: a.socialButtons()}
	if a.Mail == nil || a.EmailCodes != nil {
		p.Paths.Passwords = ""
	}
	if kind, msg, ok := a.flash().Take(w, r); ok {
		if kind == "alert" {
			p.Alert = msg
		} else {
			p.Notice = msg
		}
	}
	return p
}

func (a *Auth) allow(r *http.Request, action string) bool {
	if a.Limits == nil {
		return true
	}
	return a.Limits.Allow(action+":"+web.ClientIP(r), 10, 3*time.Minute, a.now())
}

func (a *Auth) loginPage(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	pending, err := a.FirstUserPending(r.Context())
	if err != nil {
		return err
	}
	if pending {
		return a.setupPage(w, r, "", "", http.StatusOK)
	}
	return a.views().Login(w, r, a.page(w, r))
}

func (a *Auth) login(w http.ResponseWriter, r *http.Request) error {
	p := a.paths()
	if !a.allow(r, "login") || (a.Attempt != nil && !a.Attempt(r)) {
		a.flash().Redirect(w, r, p.Login, "alert", msgTooMany)
		return nil
	}
	u, ok := a.Authenticate(r.Context(), r.PostFormValue("email_address"), r.PostFormValue("password"))
	if !ok {
		if a.Failed != nil {
			a.Failed(r, r.PostFormValue("email_address"))
		}
		a.flash().Redirect(w, r, p.Login, "alert", msgBadLogin)
		return nil
	}
	if _, err := a.StartSession(w, r, u); err != nil {
		return err
	}
	a.afterLogin(w, r, http.StatusFound)
	return nil
}

func (a *Auth) afterLogin(w http.ResponseWriter, r *http.Request, status int) {
	to := a.paths().AfterLogin
	if back, ok := web.SignedCookie(r, a.Signer, returnToCookie); ok && strings.HasPrefix(back, "/") && !strings.HasPrefix(back, "//") && !strings.HasPrefix(back, "/\\") {
		to = back
	}
	web.ClearCookie(w, returnToCookie)
	http.Redirect(w, r, to, status)
}

func (a *Auth) logout(w http.ResponseWriter, r *http.Request) error {
	if c, err := r.Cookie(a.cookie()); err == nil && c.Value != "" {
		if _, err := a.DB.Write.ExecContext(r.Context(), `DELETE FROM sessions WHERE token_digest = $1`, token.Digest(c.Value)); err != nil {
			return err
		}
	}
	web.ClearCookie(w, a.cookie())
	web.ClearCookie(w, codeCookie)
	web.ClearCookie(w, changeCookie)
	http.Redirect(w, r, a.paths().Login, http.StatusSeeOther)
	return nil
}

func (a *Auth) forgotPassword(w http.ResponseWriter, r *http.Request) error {
	resetHeaders(w)
	return a.views().ForgotPassword(w, r, a.page(w, r))
}

func fingerprint(u User) string {
	sum := sha256.Sum256([]byte(u.PasswordDigest))
	return hex.EncodeToString(sum[:])[:10]
}

// ResetToken is a password reset token for the user, good for
// ResetValidity and until the password changes.
func (a *Auth) ResetToken(u User) string {
	return a.Signer.Sign("password_reset", fmt.Sprintf("%d|%d|%s", u.ID, a.now().Add(ResetValidity).Unix(), fingerprint(u)))
}

// ErrBadToken is a reset token that's forged, expired, or used.
var ErrBadToken = errors.New("auth: password reset link is invalid or has expired")

// UserByResetToken is the user the token was made for, if it's still good.
func (a *Auth) UserByResetToken(ctx context.Context, token string) (User, error) {
	value, ok := a.Signer.Verify("password_reset", token)
	if !ok {
		return User{}, ErrBadToken
	}
	parts := strings.Split(value, "|")
	if len(parts) != 3 {
		return User{}, ErrBadToken
	}
	id, err1 := strconv.ParseInt(parts[0], 10, 64)
	expires, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || a.now().Unix() > expires {
		return User{}, ErrBadToken
	}
	u, err := a.Find(ctx, id)
	if err != nil || fingerprint(u) != parts[2] {
		return User{}, ErrBadToken
	}
	return u, nil
}

const maxResetSends = 100

type sends struct {
	mu   sync.Mutex
	idle sync.Cond
	n    int
}

func newSends() *sends {
	s := &sends{}
	s.idle.L = &s.mu
	return s
}

func (s *sends) start() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n >= maxResetSends {
		return false
	}
	s.n++
	return true
}

func (s *sends) done() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n--; s.n == 0 {
		s.idle.Broadcast()
	}
}

func (s *sends) wait() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.n > 0 {
		s.idle.Wait()
	}
}

// Wait waits for the emails Auth sends after answering (password resets and
// email-change notices): for a test that reads them, or a server shutting
// down (after http.Server.Shutdown, before the database closes). Each takes
// a minute at most.
func (a *Auth) Wait() {
	if a.inFlight != nil {
		a.inFlight.wait()
	}
}

func (a *Auth) sendReset(w http.ResponseWriter, r *http.Request) error {
	resetHeaders(w)
	p := a.paths()
	if !a.allow(r, "passwords") {
		a.flash().Redirect(w, r, p.Passwords+"/new", "alert", msgTooMany)
		return nil
	}
	if a.inFlight.start() {
		email := r.PostFormValue("email_address")
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Minute)
		go func() {
			defer a.inFlight.done()
			defer cancel()
			a.mailReset(ctx, email)
		}()
	} else {
		a.logger().Warn("auth: password reset email dropped: too many in flight")
	}
	a.flash().Redirect(w, r, p.Login, "notice", msgResetSent)
	return nil
}

func (a *Auth) logger() *slog.Logger {
	if a.Log != nil {
		return a.Log
	}
	return slog.Default()
}

func (a *Auth) mailReset(ctx context.Context, email string) {
	defer func() {
		if p := recover(); p != nil {
			a.logger().Error("auth: password reset email panicked", "panic", p)
		}
	}()
	if a.URL == nil {
		a.logger().Error("auth: password reset emails need Auth.URL")
		return
	}
	u, err := a.FindByEmail(ctx, email)
	if err != nil {
		if !errors.Is(err, ErrNoUser) {
			a.logger().Error("auth: password reset lookup", "err", err)
		}
		return
	}
	link := a.URL(a.paths().Passwords + "/" + url.PathEscape(a.ResetToken(u)) + "/edit")
	msg := mail.Message{From: a.From, To: u.EmailAddress, Subject: "Reset your password",
		Text: fmt.Sprintf("You can reset your password on\n%s\n\nThis link will expire in %d minutes.\n", link, int(ResetValidity/time.Minute))}
	if err := a.Mail.Send(ctx, msg); err != nil {
		a.logger().Error("auth: password reset email", "err", err)
	}
}

func resetHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func (a *Auth) editPassword(w http.ResponseWriter, r *http.Request) error {
	resetHeaders(w)
	token := r.PathValue("token")
	if _, err := a.UserByResetToken(r.Context(), token); err != nil {
		a.flash().Redirect(w, r, a.paths().Passwords+"/new", "alert", msgResetInvalid)
		return nil
	}
	return a.views().EditPassword(w, r, a.page(w, r), token)
}

func (a *Auth) updatePassword(w http.ResponseWriter, r *http.Request) error {
	resetHeaders(w)
	p := a.paths()
	token := r.PathValue("token")
	u, err := a.UserByResetToken(r.Context(), token)
	if err != nil {
		a.flash().Redirect(w, r, p.Passwords+"/new", "alert", msgResetInvalid)
		return nil
	}
	password, confirmation := r.PostFormValue("password"), r.PostFormValue("password_confirmation")
	if errs := a.rules(password, confirmation); len(errs) > 0 {
		a.flash().Redirect(w, r, p.Passwords+"/"+url.PathEscape(token)+"/edit", "alert", sentence(errs))
		return nil
	}
	if err := a.SetPassword(r.Context(), u.ID, password); err != nil {
		return err
	}
	a.flash().Redirect(w, r, p.Login, "notice", msgResetDone)
	return nil
}

func sentence(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	}
	return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
}
