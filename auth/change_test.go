package auth

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/scttymn/gantry/mail"
	"github.com/scttymn/gantry/web"
)

func newChangeApp(t *testing.T, engine string, emails ...string) (*Auth, *codeMail, *time.Time, []User) {
	t.Helper()
	a, m, now := newCodeApp(t, engine)
	var users []User
	for _, email := range emails {
		u, err := a.CreateUser(t.Context(), email, "unused password")
		if err != nil {
			t.Fatal(err)
		}
		users = append(users, u)
	}
	return a, m, now, users
}

func (m *codeMail) last(t *testing.T) mailSent {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.sent) == 0 {
		t.Fatal("no email")
	}
	msg := m.sent[len(m.sent)-1]
	return mailSent{to: msg.To, subject: msg.Subject, text: msg.Text}
}

type mailSent struct{ to, subject, text string }

type heldMail struct {
	*codeMail
	release chan struct{}
}

func (h heldMail) Send(ctx context.Context, msg mail.Message) error {
	if msg.Subject == "Your email address was changed" {
		<-h.release
	}
	return h.codeMail.Send(ctx, msg)
}

var sixDigits = regexp.MustCompile(`\b[0-9]{6}\b`)

func TestEmailChange(t *testing.T) {
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			t.Run("proof of the new address moves the account and tells the old one", func(t *testing.T) {
				a, m, now, users := newChangeApp(t, engine, "old@example.com")
				u := users[0]
				if _, err := a.DB.Write.Exec(`INSERT INTO sessions (user_id, token_digest, ip_address, user_agent, created_at, last_seen_at) VALUES ($1, 'elsewhere', '', '', $2, $2)`, u.ID, *now); err != nil {
					t.Fatal(err)
				}
				c, err := a.RequestEmailChange(t.Context(), u.ID, " New@Example.com ", "ip")
				if err != nil {
					t.Fatal(err)
				}
				sent := m.last(t)
				if sent.to != "new@example.com" || sixDigits.FindString(sent.text) == "" {
					t.Fatalf("the code went to %q: %q", sent.to, sent.text)
				}
				if got, err := a.FindByEmail(t.Context(), "old@example.com"); err != nil || got.ID != u.ID {
					t.Fatalf("changed before proof: %+v %v", got, err)
				}
				code := m.code(t)
				changed, err := a.ConfirmEmailChange(t.Context(), Session{UserID: u.ID}, c, " "+code+" ", "ip")
				if err != nil || changed.ID != u.ID || changed.EmailAddress != "new@example.com" {
					t.Fatalf("confirm: %+v %v", changed, err)
				}
				notice := m.last(t)
				if notice.to != "old@example.com" || sixDigits.MatchString(notice.text) || strings.Contains(notice.text, "new@") {
					t.Fatalf("the old address's notice: %+v", notice)
				}
				var sessions int
				a.DB.Read.QueryRow(`SELECT COUNT(*) FROM sessions WHERE user_id = $1`, u.ID).Scan(&sessions)
				if sessions != 0 {
					t.Fatal("sessions outlived the change")
				}
				if _, err := a.ConfirmEmailChange(t.Context(), Session{UserID: u.ID}, c, code, "ip"); !errors.Is(err, ErrBadCode) {
					t.Fatalf("replay: %v", err)
				}
				a.EmailCodes.Signup = false
				*now = now.Add(time.Minute)
				old, err := a.RequestLoginCode(t.Context(), "old@example.com", "ip")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := a.VerifyLoginCode(t.Context(), old, m.code(t), "ip"); !errors.Is(err, ErrBadCode) {
					t.Fatalf("the old address still signs in: %v", err)
				}
				*now = now.Add(time.Minute)
				fresh, err := a.RequestLoginCode(t.Context(), "new@example.com", "ip")
				if err != nil {
					t.Fatal(err)
				}
				if got, err := a.VerifyLoginCode(t.Context(), fresh, m.code(t), "ip"); err != nil || got.ID != u.ID {
					t.Fatalf("the new address signs in: %+v %v", got, err)
				}
			})
			t.Run("a challenge is its user's, single use, capped and short lived", func(t *testing.T) {
				a, m, now, users := newChangeApp(t, engine, "a@example.com", "b@example.com")
				alice, bob := users[0], users[1]
				request := func(email string) (string, string) {
					t.Helper()
					c, err := a.RequestEmailChange(t.Context(), alice.ID, email, "ip")
					if err != nil {
						t.Fatal(err)
					}
					*now = now.Add(time.Minute)
					return c, m.code(t)
				}
				c, code := request("x@example.com")
				for range CodeAttempts {
					if _, err := a.ConfirmEmailChange(t.Context(), Session{UserID: bob.ID}, c, code, "ip"); !errors.Is(err, ErrBadCode) {
						t.Fatalf("another user's challenge: %v", err)
					}
				}
				if _, err := a.ConfirmEmailChange(t.Context(), Session{UserID: alice.ID}, c, code, "ip"); err != nil {
					t.Fatalf("another user's tries used up the challenge: %v", err)
				}
				c, code = request("y@example.com")
				for range CodeAttempts {
					if _, err := a.ConfirmEmailChange(t.Context(), Session{UserID: alice.ID}, c, "000000x", "ip"); !errors.Is(err, ErrBadCode) {
						t.Fatalf("wrong code: %v", err)
					}
				}
				if _, err := a.ConfirmEmailChange(t.Context(), Session{UserID: alice.ID}, c, code, "ip"); !errors.Is(err, ErrBadCode) {
					t.Fatalf("exhausted: %v", err)
				}
				replaced, code := request("z@example.com")
				request("w@example.com")
				if _, err := a.ConfirmEmailChange(t.Context(), Session{UserID: alice.ID}, replaced, code, "ip"); !errors.Is(err, ErrBadCode) {
					t.Fatalf("a replaced challenge: %v", err)
				}
				c, code = request("v@example.com")
				*now = now.Add(CodeValidity - time.Minute)
				if _, err := a.ConfirmEmailChange(t.Context(), Session{UserID: alice.ID}, c, code, "ip"); !errors.Is(err, ErrBadCode) {
					t.Fatalf("expired: %v", err)
				}
				if got, _ := a.Find(t.Context(), alice.ID); got.EmailAddress != "x@example.com" {
					t.Fatalf("changed to %s", got.EmailAddress)
				}
			})
			t.Run("another account's address is told only to whoever reads it", func(t *testing.T) {
				a, m, _, users := newChangeApp(t, engine, "a@example.com", "b@example.com", "c@example.com")
				taken, err := a.RequestEmailChange(t.Context(), users[0].ID, "b@example.com", "ip")
				if err != nil {
					t.Fatalf("a taken address answered differently: %v", err)
				}
				toTaken := m.last(t)
				code := m.code(t)
				if _, err := a.RequestEmailChange(t.Context(), users[2].ID, "free@example.com", "other-ip"); err != nil {
					t.Fatal(err)
				}
				toFree := m.last(t)
				if toTaken.subject != toFree.subject || sixDigits.ReplaceAllString(toTaken.text, "") != sixDigits.ReplaceAllString(toFree.text, "") {
					t.Fatalf("the emails differ:\n%+v\n%+v", toTaken, toFree)
				}
				if _, err := a.ConfirmEmailChange(t.Context(), Session{UserID: users[0].ID}, taken, code, "ip"); !errors.Is(err, ErrEmailTaken) {
					t.Fatalf("taken: %v", err)
				}
				if _, err := a.ConfirmEmailChange(t.Context(), Session{UserID: users[0].ID}, taken, code, "ip"); !errors.Is(err, ErrBadCode) {
					t.Fatalf("a taken address's code was kept: %v", err)
				}
				for i, want := range []string{"a@example.com", "b@example.com"} {
					if got, _ := a.Find(t.Context(), users[i].ID); got.EmailAddress != want {
						t.Fatalf("user %d is %s", i, got.EmailAddress)
					}
				}
			})
			t.Run("simultaneous confirmations to one address: one account gets it", func(t *testing.T) {
				a, m, now, users := newChangeApp(t, engine, "u0@example.com", "u1@example.com", "u2@example.com")
				b := independentAuth(t, a)
				challenges, codes := make([]string, len(users)), make([]string, len(users))
				for i, u := range users {
					c, err := a.RequestEmailChange(t.Context(), u.ID, "shared@example.com", "ip")
					if err != nil {
						t.Fatal(err)
					}
					challenges[i], codes[i] = c, m.code(t)
					*now = now.Add(time.Minute)
				}
				var wg sync.WaitGroup
				var won, lost atomic.Int32
				for i, u := range users {
					client := a
					if i%2 == 0 {
						client = b
					}
					wg.Go(func() {
						_, err := client.ConfirmEmailChange(t.Context(), Session{UserID: u.ID}, challenges[i], codes[i], "ip"+strconv.Itoa(i))
						switch {
						case err == nil:
							won.Add(1)
						case errors.Is(err, ErrEmailTaken):
							lost.Add(1)
						default:
							t.Errorf("confirm: %v", err)
						}
					})
				}
				wg.Wait()
				var owners, pending int
				if err := a.DB.Read.QueryRow(`SELECT (SELECT COUNT(*) FROM auth_identities WHERE subject = 'shared@example.com'), (SELECT COUNT(*) FROM auth_email_changes)`).Scan(&owners, &pending); err != nil {
					t.Fatal(err)
				}
				if won.Load() != 1 || lost.Load() != 2 || owners != 1 || pending != 0 {
					t.Fatalf("won %d, lost %d, owners %d, codes left %d", won.Load(), lost.Load(), owners, pending)
				}
			})
			t.Run("only one simultaneous use of a code succeeds", func(t *testing.T) {
				a, m, _, users := newChangeApp(t, engine, "race@example.com")
				c, err := a.RequestEmailChange(t.Context(), users[0].ID, "raced@example.com", "ip")
				if err != nil {
					t.Fatal(err)
				}
				code := m.code(t)
				var wg sync.WaitGroup
				var successes atomic.Int32
				for i := range 8 {
					wg.Go(func() {
						if _, err := a.ConfirmEmailChange(t.Context(), Session{UserID: users[0].ID}, c, code, "ip"+strconv.Itoa(i)); err == nil {
							successes.Add(1)
						} else if !errors.Is(err, ErrBadCode) {
							t.Errorf("confirm: %v", err)
						}
					})
				}
				wg.Wait()
				if successes.Load() != 1 {
					t.Fatalf("successes: %d", successes.Load())
				}
			})
			t.Run("requests are checked and limited with login codes", func(t *testing.T) {
				a, m, now, users := newChangeApp(t, engine, "me@example.com")
				me := users[0].ID
				for email, want := range map[string]error{" ME@example.com ": ErrEmailUnchanged, "bad": ErrCodeEmail, "Name <x@example.com>": ErrCodeEmail} {
					if _, err := a.RequestEmailChange(t.Context(), me, email, "ip"); !errors.Is(err, want) {
						t.Errorf("%q: %v, want %v", email, err, want)
					}
				}
				if _, err := a.RequestEmailChange(t.Context(), me, "fine@example.com", ""); err == nil {
					t.Error("no client IP accepted")
				}
				if _, err := a.RequestEmailChange(t.Context(), 999, "fine@example.com", "ip"); !errors.Is(err, ErrNoUser) {
					t.Errorf("no such user: %v", err)
				}
				if _, err := a.RequestLoginCode(t.Context(), "spammed@example.com", "ip"); err != nil {
					t.Fatal(err)
				}
				_, err := a.RequestEmailChange(t.Context(), me, "spammed@example.com", "other-ip")
				var refused *Limited
				if !errors.As(err, &refused) || refused.RetryAfter() != time.Minute {
					t.Fatalf("an address's login and change codes share a cooldown: %v", err)
				}
				for i := range 5 {
					if _, err := a.RequestEmailChange(t.Context(), me, string(rune('a'+i))+"@example.com", "ip"); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := a.RequestEmailChange(t.Context(), me, "sixth@example.com", "ip"); !errors.As(err, &refused) {
					t.Fatalf("a user's sixth change in 15 minutes: %v", err)
				}
				*now = now.Add(codeWindow)
				m.fail = true
				if _, err := a.RequestEmailChange(t.Context(), me, "unsent@example.com", "ip"); !errors.Is(err, ErrCodeDelivery) {
					t.Fatalf("delivery: %v", err)
				}
				var pending int
				a.DB.Read.QueryRow(`SELECT COUNT(*) FROM auth_email_changes`).Scan(&pending)
				if pending != 0 {
					t.Fatal("an undelivered change stayed pending")
				}
				if _, err := a.ConfirmEmailChange(t.Context(), Session{UserID: me}, "c", "123456", ""); err == nil {
					t.Error("confirmation without a client IP accepted")
				}
			})
		})
	}
}

func TestEmailChangeMovesSocialProof(t *testing.T) {
	f := newSocialFixture(t, "sqlite", "google")
	m := f.a.Mail.(*codeMail)
	c, err := f.a.RequestLoginCode(t.Context(), "proved@example.com", "ip")
	if err != nil {
		t.Fatal(err)
	}
	u, err := f.a.VerifyLoginCode(t.Context(), c, m.code(t), "ip")
	if err != nil {
		t.Fatal(err)
	}
	c, err = f.a.RequestEmailChange(t.Context(), u.ID, "moved@example.com", "ip")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.a.ConfirmEmailChange(t.Context(), Session{UserID: u.ID}, c, m.code(t), "ip"); err != nil {
		t.Fatal(err)
	}
	rows, err := f.a.DB.Read.Query(`SELECT subject FROM auth_identities WHERE provider = 'email' AND user_id = $1`, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var subjects []string
	for rows.Next() {
		var s string
		rows.Scan(&s)
		subjects = append(subjects, s)
	}
	if err := rows.Err(); err != nil || len(subjects) != 1 || subjects[0] != "moved@example.com" {
		t.Fatalf("email proofs: %v %v", subjects, err)
	}
}

func TestEmailChangeRoutes(t *testing.T) {
	a, m, now := newCodeApp(t, "sqlite")
	a.Paths = Paths{Login: "/sign-in"}
	var failed []string
	a.Failed = func(_ *http.Request, email string) { failed = append(failed, email) }
	off := web.NewRouter(slog.New(slog.DiscardHandler), nil)
	a.Routes(off)
	without := off.Handler()
	for _, path := range []string{"/sign-in/email", "/sign-in/email/verify"} {
		rec := httptest.NewRecorder()
		without.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s without ChangeEmail: %d", path, rec.Code)
		}
	}
	a.EmailCodes.ChangeEmail = true
	rt := web.NewRouter(slog.New(slog.DiscardHandler), nil)
	a.Routes(rt)
	rt.Mount("GET /account", a.Require(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { u, _ := Current(r); io.WriteString(w, u.EmailAddress) })))
	h := rt.Handler()
	signIn := func(b *app, email string) string {
		t.Helper()
		b.do("POST", "/sign-in", url.Values{"email_address": {email}})
		rec := b.do("POST", "/sign-in/verify", url.Values{"code": {m.code(t)}})
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("sign in as %s: %d", email, rec.Code)
		}
		return rec.Header().Get("Location")
	}
	page := func(b *app, path string) string {
		t.Helper()
		return b.do("GET", path, nil).Body.String()
	}

	browser := &app{t: t, auth: a, h: h}
	if rec := browser.do("GET", "/sign-in/email", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/sign-in" {
		t.Fatalf("signed out: %d %v", rec.Code, rec.Header())
	}
	if back := signIn(browser, "rider@example.com"); back != "/sign-in/email" {
		t.Fatalf("signing in went to %s, not back to the change form", back)
	}
	if browser.do("GET", "/account", nil).Body.String() != "rider@example.com" {
		t.Fatal("not signed in")
	}
	if body := page(browser, "/sign-in/email"); !strings.Contains(body, "rider@example.com") || !strings.Contains(body, `action="/sign-in/email"`) {
		t.Fatalf("change form: %s", body)
	}
	*now = now.Add(time.Minute)
	phone := &app{t: t, auth: a, h: h}
	signIn(phone, "rider@example.com")

	r := httptest.NewRequest("POST", "https://example.com/sign-in/email", strings.NewReader("email_address=evil%40example.com"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	for _, c := range browser.jar {
		r.AddCookie(c)
	}
	sent := len(m.sent)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnprocessableEntity || len(m.sent) != sent {
		t.Fatalf("cross-site change: %d, %d emails", w.Code, len(m.sent)-sent)
	}

	if rec := browser.do("POST", "/sign-in/email", url.Values{"email_address": {"Rider.New@example.com"}}); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/sign-in/email/verify" {
		t.Fatalf("request: %d %v", rec.Code, rec.Header())
	}
	if c := browser.cookie(changeCookie); c == nil || !c.HttpOnly || !c.Secure {
		t.Fatal("the change challenge's cookie isn't protected")
	}
	if body := page(browser, "/sign-in/email/verify"); !strings.Contains(body, "rider.new@example.com") || !strings.Contains(body, `autocomplete="one-time-code"`) {
		t.Fatalf("code form: %s", body)
	}
	code := m.code(t)

	thief := &app{t: t, auth: a, h: h}
	*now = now.Add(time.Minute)
	signIn(thief, "thief@example.com")
	thief.jar = append(thief.jar, browser.cookie(changeCookie))
	thief.do("POST", "/sign-in/email/verify", url.Values{"code": {code}})
	if thief.do("GET", "/account", nil).Body.String() != "thief@example.com" {
		t.Fatal("another user used the pending change")
	}

	if rec := browser.do("POST", "/sign-in/email/verify", url.Values{"code": {"000000x"}}); rec.Header().Get("Location") != "/sign-in/email/verify" || !strings.Contains(page(browser, "/sign-in/email/verify"), `role="alert"`) {
		t.Fatalf("wrong code: %v", rec.Header())
	}
	if want := []string{"rider.new@example.com", "rider.new@example.com"}; !slices.Equal(failed, want) {
		t.Fatalf("Failed was told %q, want the thief's try and the wrong code", failed)
	}
	old := browser.cookie("session").Value
	before := sessionID(t, browser)
	held := heldMail{m, make(chan struct{})}
	a.Mail = held
	answered := make(chan *httptest.ResponseRecorder)
	go func() { answered <- browser.do("POST", "/sign-in/email/verify", url.Values{"code": {code}}) }()
	select {
	case rec := <-answered:
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/sign-in/email" {
			t.Fatalf("confirm: %d %v", rec.Code, rec.Header())
		}
	case <-time.After(10 * time.Second):
		close(held.release)
		t.Fatal("the answer waited for the old address's notice")
	}
	close(held.release)
	a.Wait()
	a.Mail = m
	if browser.cookie(changeCookie) != nil || browser.cookie("session") == nil || browser.cookie("session").Value == old {
		t.Fatal("cookies after the change")
	}
	if after := sessionID(t, browser); after != before {
		t.Fatalf("the change replaced session %d with %d", before, after)
	}
	stolen := &app{t: t, auth: a, h: h, jar: []*http.Cookie{{Name: "session", Value: old}}}
	if rec := stolen.do("GET", "/account", nil); rec.Code == http.StatusOK {
		t.Fatal("a copy of the old cookie outlived the change")
	}
	if got := browser.do("GET", "/account", nil).Body.String(); got != "rider.new@example.com" {
		t.Fatalf("account: %s", got)
	}
	if body := page(browser, "/sign-in/email"); !strings.Contains(body, "Your email address is now rider.new@example.com.") {
		t.Fatalf("notice: %s", body)
	}
	if rec := phone.do("GET", "/account", nil); rec.Code == http.StatusOK {
		t.Fatal("another session survived the change")
	}
	if notice := m.last(t); notice.to != "rider@example.com" {
		t.Fatalf("the old address wasn't told: %+v", notice)
	}

	*now = now.Add(recentSignIn + time.Second)
	if rec := browser.do("GET", "/sign-in/email", nil); rec.Header().Get("Location") != "/sign-in" || !strings.Contains(page(browser, "/sign-in"), "Sign in again") {
		t.Fatalf("a stale session may change its email: %v", rec.Header())
	}
	sent = len(m.sent)
	if rec := browser.do("POST", "/sign-in/email", url.Values{"email_address": {"later@example.com"}}); rec.Header().Get("Location") != "/sign-in" || len(m.sent) != sent {
		t.Fatalf("a stale session requested a change: %v", rec.Header())
	}
	if back := signIn(browser, "rider.new@example.com"); back != "/sign-in/email" {
		t.Fatalf("signing in again went to %s", back)
	}
	if rec := browser.do("GET", "/sign-in/email", nil); rec.Code != http.StatusOK {
		t.Fatalf("after signing in again: %d", rec.Code)
	}

	browser.do("POST", "/sign-in/email", url.Values{"email_address": {"third@example.com"}})
	browser.cookie(changeCookie).Value += "tampered"
	if rec := browser.do("POST", "/sign-in/email/verify", url.Values{"code": {m.code(t)}}); rec.Header().Get("Location") != "/sign-in/email" {
		t.Fatalf("tampered challenge: %v", rec.Header())
	}
	browser.do("POST", "/sign-in/email", url.Values{"email_address": {"thief@example.com"}})
	if rec := browser.do("POST", "/sign-in/email/verify", url.Values{"code": {m.code(t)}}); rec.Header().Get("Location") != "/sign-in/email" || !strings.Contains(page(browser, "/sign-in/email"), "belongs to another account") {
		t.Fatalf("taken: %v", rec.Header())
	}
	*now = now.Add(time.Minute)
	browser.do("POST", "/sign-in/email", url.Values{"email_address": {"fourth@example.com"}})
	if browser.do("POST", "/logout", nil); browser.cookie(changeCookie) != nil {
		t.Fatal("sign-out kept the change challenge")
	}
}

func TestPendingCodesFollowTheBrowser(t *testing.T) {
	a, m, now := newCodeApp(t, "sqlite")
	a.EmailCodes.ChangeEmail = true
	rt := web.NewRouter(slog.New(slog.DiscardHandler), nil)
	a.Routes(rt)
	b := &app{t: t, auth: a, h: rt.Handler()}
	undelivered := func(path, email, cookie string) {
		t.Helper()
		*now = now.Add(time.Minute)
		m.fail = true
		rec := b.do("POST", path, url.Values{"email_address": {email}})
		m.fail = false
		if rec.Header().Get("Location") != path || b.cookie(cookie) != nil {
			t.Fatalf("a resend that wasn't delivered went to %s, cookie %v", rec.Header().Get("Location"), b.cookie(cookie))
		}
	}
	b.do("POST", "/login", url.Values{"email_address": {"me@example.com"}})
	undelivered("/login", "me@example.com", codeCookie)
	*now = now.Add(time.Minute)
	b.do("POST", "/login", url.Values{"email_address": {"me@example.com"}})
	b.do("POST", "/login/verify", url.Values{"code": {m.code(t)}})
	b.do("POST", "/login/email", url.Values{"email_address": {"new@example.com"}})
	undelivered("/login/email", "new@example.com", changeCookie)

	b.do("POST", "/login/email", url.Values{"email_address": {"other@example.com"}})
	if b.cookie(changeCookie) == nil {
		t.Fatal("no pending change")
	}
	b.do("POST", "/login", url.Values{"email_address": {"someone@example.com"}})
	b.do("POST", "/login/verify", url.Values{"code": {m.code(t)}})
	if b.cookie(changeCookie) != nil {
		t.Fatal("the next user to sign in here inherits a pending change")
	}
}

func TestRequiredRecently(t *testing.T) {
	a, m, now := newCodeApp(t, "sqlite")
	rt := web.NewRouter(slog.New(slog.DiscardHandler), nil)
	a.Routes(rt)
	rt.Scope("/settings", web.Pipeline{a.RequiredRecently}, func(s *web.Scope) {
		s.Handle("GET /security", func(w http.ResponseWriter, r *http.Request) error {
			u, _ := Current(r)
			_, err := io.WriteString(w, "hello "+u.EmailAddress)
			return err
		})
	})
	b := &app{t: t, auth: a, h: rt.Handler()}
	if rec := b.do("GET", "/settings/security?tab=1", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" || strings.Contains(b.do("GET", "/login", nil).Body.String(), "Sign in again") {
		t.Fatalf("signed out: %d %v", rec.Code, rec.Header())
	}
	b.do("POST", "/login", url.Values{"email_address": {"me@example.com"}})
	if back := b.do("POST", "/login/verify", url.Values{"code": {m.code(t)}}).Header().Get("Location"); back != "/settings/security?tab=1" {
		t.Fatalf("signing in went to %s", back)
	}
	*now = now.Add(recentSignIn)
	if body := b.do("GET", "/settings/security", nil).Body.String(); body != "hello me@example.com" {
		t.Fatalf("a recent sign-in: %q", body)
	}
	*now = now.Add(time.Second)
	if rec := b.do("GET", "/settings/security", nil); rec.Header().Get("Location") != "/login" || !strings.Contains(b.do("GET", "/login", nil).Body.String(), "Sign in again to continue.") {
		t.Fatalf("an old sign-in: %d %v", rec.Code, rec.Header())
	}
}

func TestWaitWording(t *testing.T) {
	for wait, want := range map[time.Duration]string{
		time.Second: "in a second", 1500 * time.Millisecond: "in 2 seconds", 45 * time.Second: "in 45 seconds",
		time.Minute: "in a minute", 90 * time.Second: "in 2 minutes", time.Hour: "in an hour", 24 * time.Hour: "in 24 hours",
	} {
		if got := later(&Limited{wait: wait}); got != want {
			t.Errorf("%v: %q, want %q", wait, got, want)
		}
	}
	if got := later(errors.New("other")); got != "later" {
		t.Errorf("another error: %q", got)
	}
}

const codesBeforeEmailChanges = `-- migrate:up
CREATE TABLE auth_login_codes (
  challenge_digest text PRIMARY KEY,
  email_address text NOT NULL UNIQUE,
  code_digest text NOT NULL,
  expires_at bigint NOT NULL,
  attempts integer NOT NULL DEFAULT 0
);
CREATE INDEX auth_login_codes_expiry ON auth_login_codes (expires_at);
CREATE TABLE auth_code_limits (
  bucket text PRIMARY KEY,
  count integer NOT NULL,
  expires_at bigint NOT NULL
);
CREATE INDEX auth_code_limits_expiry ON auth_code_limits (expires_at);

-- migrate:down
DROP TABLE auth_code_limits;
DROP TABLE auth_login_codes;
`

func TestDocumentedUpgrade(t *testing.T) {
	doc, err := os.ReadFile("../docs/auth.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "\n## Upgrading email codes\n")
	section, _, _ = strings.Cut(section, "\n## ")
	var steps []string
	for _, block := range strings.Split(section, "```sql\n")[1:] {
		block, _, _ = strings.Cut(block, "```")
		var sql strings.Builder
		for line := range strings.Lines(block) {
			sql.WriteString(strings.TrimPrefix(line, "   "))
		}
		steps = append(steps, sql.String())
	}
	if len(steps) != 2 {
		t.Fatalf("docs/auth.md has %d SQL blocks under ## Upgrading email codes, want the two migrations", len(steps))
	}
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			migrations := fstest.MapFS{"00003_codes.sql": {Data: []byte(codesBeforeEmailChanges)}, "00004_add_email_changes.sql": {Data: []byte(steps[0])}}
			a, m, now := codeApp(t, engine, migrations)
			u, err := a.CreateUser(t.Context(), "before@example.com", "unused password")
			if err != nil {
				t.Fatal(err)
			}
			c, err := a.RequestEmailChange(t.Context(), u.ID, "after@example.com", "ip")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.ConfirmEmailChange(t.Context(), Session{UserID: u.ID}, c, m.code(t), "ip"); err != nil {
				t.Fatal(err)
			}
			a.Routes(web.NewRouter(slog.New(slog.DiscardHandler), nil))
			if _, err := a.DB.Read.Exec(`SELECT bucket, count, expires_at FROM auth_code_limits`); err != nil {
				t.Fatalf("the first migration took the old version's limits away: %v", err)
			}
			migrations["00005_drop_auth_code_limits.sql"] = &fstest.MapFile{Data: []byte(steps[1])}
			if err := a.DB.Migrate(t.Context(), migrations, "app_migrations"); err != nil {
				t.Fatal(err)
			}
			*now = now.Add(time.Minute)
			if _, err := a.RequestLoginCode(t.Context(), "after@example.com", "ip"); err != nil {
				t.Fatal(err)
			}
			if _, err := a.DB.Read.Exec(`SELECT 1 FROM auth_code_limits`); err == nil {
				t.Fatal("auth_code_limits outlived the second migration")
			}
			if _, err := a.DB.Rollback(t.Context(), migrations, "app_migrations", 2); err != nil {
				t.Fatal(err)
			}
			if _, err := a.DB.Read.Exec(`SELECT bucket, count, expires_at FROM auth_code_limits`); err != nil {
				t.Fatalf("rolled back: %v", err)
			}
			if _, err := a.DB.Read.Exec(`SELECT 1 FROM auth_email_changes`); err == nil {
				t.Fatal("rolled back, yet auth_email_changes is there")
			}
			defer func() {
				if recover() == nil {
					t.Error("Routes started without the upgrade")
				}
			}()
			a.Routes(web.NewRouter(slog.New(slog.DiscardHandler), nil))
		})
	}
}
