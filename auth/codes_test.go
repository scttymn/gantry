package auth

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/internal/testenv"
	"github.com/scttymn/gantry/mail"
	"github.com/scttymn/gantry/sign"
	"github.com/scttymn/gantry/testkit"
	"github.com/scttymn/gantry/web"
)

type codeMail struct {
	mu   sync.Mutex
	sent []mail.Message
	fail bool
}

func (m *codeMail) Send(_ context.Context, msg mail.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail {
		return errors.New("delivery unavailable")
	}
	m.sent = append(m.sent, msg)
	return nil
}

func (m *codeMail) code(t *testing.T) string {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.sent) == 0 {
		t.Fatal("no email")
	}
	code := regexp.MustCompile(`\b[0-9]{6}\b`).FindString(m.sent[len(m.sent)-1].Text)
	if code == "" {
		t.Fatal("no six-digit code")
	}
	return code
}

func newCodeApp(t *testing.T, engine string) (*Auth, *codeMail, *time.Time) {
	t.Helper()
	return codeApp(t, engine, fstest.MapFS{"00003_codes.sql": recipe(t, engine, "../cmd/gantry/templates/emailcodes/codes.sql.tmpl")})
}

func codeApp(t *testing.T, engine string, migrations fstest.MapFS) (*Auth, *codeMail, *time.Time) {
	t.Helper()
	migrations["00001_users.sql"] = recipe(t, engine, "../cmd/gantry/templates/emailcodes/users.sql.tmpl")
	migrations["00002_identities.sql"] = recipe(t, engine, "../cmd/gantry/templates/identities/identities.sql.tmpl")
	return bareCodeApp(t, engine, migrations)
}

func bareCodeApp(t *testing.T, engine string, migrations fstest.MapFS) (*Auth, *codeMail, *time.Time) {
	t.Helper()
	migrate := func(ctx context.Context, d *db.DB) error { return d.Migrate(ctx, migrations, "app_migrations") }
	var d *db.DB
	if engine == "postgres" {
		t.Setenv("TEST_DATABASE_URL", testenv.Postgres(t))
		d = testkit.Postgres(t, migrate)
	} else {
		d = testkit.DB(t, migrate)
	}
	now := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	m := &codeMail{}
	a := &Auth{DB: d, Mail: m, From: "Test <login@example.com>", Signer: sign.Signer{Key: []byte(strings.Repeat("cookie key", 4))},
		EmailCodes: &EmailCodes{Key: []byte(strings.Repeat("k", 32)), Signup: true},
		Now:        func() time.Time { return now }, Log: slog.New(slog.DiscardHandler)}
	return a, m, &now
}

func TestEmailCodes(t *testing.T) {
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			t.Run("signup happens only after proof and existing users return", func(t *testing.T) {
				a, m, now := newCodeApp(t, engine)
				challenge, err := a.RequestLoginCode(t.Context(), " NEW@Example.com ", "ip")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := a.FindByEmail(t.Context(), "new@example.com"); !errors.Is(err, ErrNoUser) {
					t.Fatalf("premature user: %v", err)
				}
				code := m.code(t)
				var stored string
				if err := a.DB.Read.QueryRow(`SELECT code_digest FROM auth_login_codes`).Scan(&stored); err != nil {
					t.Fatal(err)
				}
				if stored == code || len(stored) != 64 {
					t.Fatal("plaintext code stored")
				}
				u, err := a.VerifyLoginCode(t.Context(), challenge, code, "ip")
				if err != nil || u.EmailAddress != "new@example.com" {
					t.Fatalf("signup: %+v %v", u, err)
				}
				if _, ok := a.Authenticate(t.Context(), u.EmailAddress, ""); ok {
					t.Fatal("passwordless account accepted an empty password")
				}
				if _, err := a.VerifyLoginCode(t.Context(), challenge, code, "ip"); !errors.Is(err, ErrBadCode) {
					t.Fatalf("replay: %v", err)
				}
				*now = now.Add(time.Minute)
				challenge, err = a.RequestLoginCode(t.Context(), u.EmailAddress, "ip")
				if err != nil {
					t.Fatal(err)
				}
				again, err := a.VerifyLoginCode(t.Context(), challenge, m.code(t), "ip")
				if err != nil || again.ID != u.ID {
					t.Fatalf("existing account: %+v %v", again, err)
				}
			})
			t.Run("signup is opt in and unknown requests look alike", func(t *testing.T) {
				a, m, _ := newCodeApp(t, engine)
				a.EmailCodes.Signup = false
				c, err := a.RequestLoginCode(t.Context(), "unknown@example.com", "ip")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := a.VerifyLoginCode(t.Context(), c, m.code(t), "ip"); !errors.Is(err, ErrBadCode) {
					t.Fatalf("unknown signup: %v", err)
				}
				if _, err := a.FindByEmail(t.Context(), "unknown@example.com"); !errors.Is(err, ErrNoUser) {
					t.Fatal("unknown user created")
				}
			})
			t.Run("expiry replacement wrong codes and attempt cap", func(t *testing.T) {
				a, m, now := newCodeApp(t, engine)
				old, _ := a.RequestLoginCode(t.Context(), "one@example.com", "ip")
				oldCode := m.code(t)
				*now = now.Add(time.Minute)
				c, err := a.RequestLoginCode(t.Context(), "one@example.com", "ip")
				if err != nil {
					t.Fatal(err)
				}
				code := m.code(t)
				if _, err := a.VerifyLoginCode(t.Context(), old, oldCode, "ip"); !errors.Is(err, ErrBadCode) {
					t.Fatalf("replaced code: %v", err)
				}
				for range 5 {
					if _, err := a.VerifyLoginCode(t.Context(), c, "wrong", "ip"); !errors.Is(err, ErrBadCode) {
						t.Fatalf("wrong code: %v", err)
					}
				}
				if _, err := a.VerifyLoginCode(t.Context(), c, code, "ip"); !errors.Is(err, ErrBadCode) {
					t.Fatalf("exhausted code: %v", err)
				}
				*now = now.Add(15 * time.Minute)
				c, err = a.RequestLoginCode(t.Context(), "one@example.com", "ip")
				if err != nil {
					t.Fatal(err)
				}
				*now = now.Add(10 * time.Minute)
				if _, err := a.VerifyLoginCode(t.Context(), c, m.code(t), "ip"); !errors.Is(err, ErrBadCode) {
					t.Fatalf("expired: %v", err)
				}
			})
			t.Run("limits survive a new Auth instance and email casing", func(t *testing.T) {
				a, _, now := newCodeApp(t, engine)
				if _, err := a.RequestLoginCode(t.Context(), "one@example.com", "ip"); err != nil {
					t.Fatal(err)
				}
				other := *a
				if _, err := other.RequestLoginCode(t.Context(), " ONE@EXAMPLE.COM ", "other-ip"); !errors.Is(err, ErrCodeLimited) {
					t.Fatalf("cooldown: %v", err)
				}
				for range 2 {
					*now = now.Add(time.Minute)
					if _, err := a.RequestLoginCode(t.Context(), "one@example.com", "ip"); err != nil {
						t.Fatal(err)
					}
				}
				*now = now.Add(time.Minute)
				if _, err := other.RequestLoginCode(t.Context(), "one@example.com", "different-ip"); !errors.Is(err, ErrCodeLimited) {
					t.Fatalf("email limit: %v", err)
				}
			})
			t.Run("IP daily and verification limits", func(t *testing.T) {
				a, _, now := newCodeApp(t, engine)
				for i := range 20 {
					if _, err := a.RequestLoginCode(t.Context(), string(rune('a'+i))+"@example.com", "same-ip"); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := a.RequestLoginCode(t.Context(), "overflow@example.com", "same-ip"); !errors.Is(err, ErrCodeLimited) {
					t.Fatalf("IP limit: %v", err)
				}
				for range 50 {
					a.VerifyLoginCode(t.Context(), "bogus", "123456", "verify-ip")
				}
				if _, err := a.VerifyLoginCode(t.Context(), "bogus", "123456", "verify-ip"); !errors.Is(err, ErrCodeLimited) {
					t.Fatalf("verification limit: %v", err)
				}
				*now = now.Add(15 * time.Minute)
				a.EmailCodes.DailyLimit = 1
				if _, err := a.RequestLoginCode(t.Context(), "daily@example.com", "new-ip"); err != nil {
					t.Fatal(err)
				}
				if _, err := a.RequestLoginCode(t.Context(), "daily2@example.com", "newer-ip"); !errors.Is(err, ErrCodeLimited) {
					t.Fatalf("daily limit: %v", err)
				}
			})
			t.Run("only one concurrent verification succeeds", func(t *testing.T) {
				a, m, _ := newCodeApp(t, engine)
				c, err := a.RequestLoginCode(t.Context(), "race@example.com", "ip")
				if err != nil {
					t.Fatal(err)
				}
				code := m.code(t)
				var wg sync.WaitGroup
				var successes atomic.Int32
				for range 12 {
					wg.Go(func() {
						other := *a
						if _, err := other.VerifyLoginCode(t.Context(), c, code, "ip"); err == nil {
							successes.Add(1)
						} else if !errors.Is(err, ErrBadCode) {
							t.Errorf("verify: %v", err)
						}
					})
				}
				wg.Wait()
				if successes.Load() != 1 {
					t.Fatalf("successes: %d", successes.Load())
				}
			})
			t.Run("concurrent wrong attempts never exceed five", func(t *testing.T) {
				a, m, _ := newCodeApp(t, engine)
				c, _ := a.RequestLoginCode(t.Context(), "guess@example.com", "ip")
				code := m.code(t)
				var wg sync.WaitGroup
				for range 12 {
					wg.Go(func() { a.VerifyLoginCode(t.Context(), c, "wrong", "ip") })
				}
				wg.Wait()
				var attempts int
				if err := a.DB.Read.QueryRow(`SELECT attempts FROM auth_login_codes`).Scan(&attempts); err != nil || attempts != 5 {
					t.Fatalf("attempts: %d %v", attempts, err)
				}
				if _, err := a.VerifyLoginCode(t.Context(), c, code, "other-ip"); !errors.Is(err, ErrBadCode) {
					t.Fatalf("exhausted: %v", err)
				}
			})
			t.Run("delivery failures invalidate the challenge", func(t *testing.T) {
				a, m, _ := newCodeApp(t, engine)
				m.fail = true
				if _, err := a.RequestLoginCode(t.Context(), "fail@example.com", "ip"); !errors.Is(err, ErrCodeDelivery) {
					t.Fatalf("send: %v", err)
				}
				var n int
				a.DB.Read.QueryRow(`SELECT COUNT(*) FROM auth_login_codes`).Scan(&n)
				if n != 0 {
					t.Fatal("failed delivery left a live code")
				}
			})
			t.Run("signup failure rolls back consumption", func(t *testing.T) {
				a, m, _ := newCodeApp(t, engine)
				a.EmailCodes.CreateUser = func(context.Context, *db.Tx, string) (int64, error) { return 0, errors.New("signup failed") }
				c, _ := a.RequestLoginCode(t.Context(), "custom@example.com", "ip")
				code := m.code(t)
				if _, err := a.VerifyLoginCode(t.Context(), c, code, "ip"); err == nil {
					t.Fatal("signup failure ignored")
				}
				a.EmailCodes.CreateUser = nil
				if _, err := a.VerifyLoginCode(t.Context(), c, code, "ip"); err != nil {
					t.Fatalf("rolled-back code lost: %v", err)
				}
			})
			t.Run("secret rotation and pruning", func(t *testing.T) {
				a, m, now := newCodeApp(t, engine)
				c, _ := a.RequestLoginCode(t.Context(), "rotate@example.com", "ip")
				a.EmailCodes.Key = []byte(strings.Repeat("z", 32))
				if _, err := a.VerifyLoginCode(t.Context(), c, m.code(t), "ip"); !errors.Is(err, ErrBadCode) {
					t.Fatal("code survived key rotation")
				}
				*now = now.Add(24 * time.Hour)
				if err := a.PruneLoginCodes(t.Context()); err != nil {
					t.Fatal(err)
				}
				for _, table := range []string{"auth_login_codes", "auth_rate_limits", "auth_email_changes"} {
					var n int
					a.DB.Read.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n)
					if n != 0 {
						t.Errorf("%s not pruned", table)
					}
				}
			})
		})
	}
}

func TestEmailCodeRoutes(t *testing.T) {
	a, m, _ := newCodeApp(t, "sqlite")
	a.Paths = Paths{Login: "/sign-in", AfterLogin: "/account"}
	rt := web.NewRouter(slog.New(slog.DiscardHandler), nil)
	a.Routes(rt)
	rt.Mount("GET /account", a.Require(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { u, _ := Current(r); io.WriteString(w, u.EmailAddress) })))
	browser := &app{t: t, auth: a, h: rt.Handler()}
	if body := browser.do("GET", "/sign-in", nil).Body.String(); strings.Contains(body, `name="password"`) || !strings.Contains(body, `name="email_address"`) {
		t.Fatalf("email form: %s", body)
	}
	if rec := browser.do("GET", "/passwords/new", nil); rec.Code != 404 {
		t.Fatal("password reset mounted in code mode")
	}
	if rec := browser.do("POST", "/sign-in", url.Values{"email_address": {" NEW@example.com "}}); rec.Code != 303 || rec.Header().Get("Location") != "/sign-in/verify" {
		t.Fatalf("request: %d %v", rec.Code, rec.Header())
	}
	if body := browser.do("GET", "/sign-in/verify", nil).Body.String(); !strings.Contains(body, `autocomplete="one-time-code"`) || !strings.Contains(body, "new@example.com") {
		t.Fatalf("verify form: %s", body)
	}
	if rec := browser.do("POST", "/sign-in/verify", url.Values{"code": {m.code(t)}}); rec.Code != 303 || rec.Header().Get("Location") != "/account" {
		t.Fatalf("verify: %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	if browser.cookie("session") == nil || browser.cookie("login_code") != nil {
		t.Fatal("session/challenge cookies incorrect")
	}
	if got := browser.do("GET", "/account", nil).Body.String(); got != "new@example.com" {
		t.Fatalf("account: %s", got)
	}
	if rec := browser.do("POST", "/logout", nil); rec.Code != 303 || browser.cookie("session") != nil {
		t.Fatal("sign-out failed")
	}
}

func TestEmailCodeValidation(t *testing.T) {
	a, _, _ := newCodeApp(t, "sqlite")
	for _, email := range []string{"", "bad", "Name <person@example.com>", "bad\n@example.com"} {
		if _, err := a.RequestLoginCode(t.Context(), email, "ip"); !errors.Is(err, ErrCodeEmail) {
			t.Errorf("email %q: %v", email, err)
		}
	}
	if _, err := a.RequestLoginCode(t.Context(), "valid@example.com", ""); err == nil {
		t.Fatal("missing IP accepted")
	}
	a.EmailCodes.Key = nil
	if _, err := a.RequestLoginCode(t.Context(), "valid@example.com", "ip"); err == nil {
		t.Fatal("missing key accepted")
	}
	a.EmailCodes.Key = []byte(strings.Repeat("k", 32))
	a.Mail = nil
	if _, err := a.RequestLoginCode(t.Context(), "valid@example.com", "ip"); err == nil {
		t.Fatal("missing mailer accepted")
	}
}

func independentAuth(t *testing.T, a *Auth) *Auth {
	t.Helper()
	other := *a
	var address string
	if a.DB.Engine == db.SQLite {
		var seq int
		var name, filename string
		if err := a.DB.Read.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &filename); err != nil {
			t.Fatal(err)
		}
		address = "sqlite://" + filename
	} else {
		u, err := url.Parse(testenv.Postgres(t))
		if err != nil {
			t.Fatal(err)
		}
		var database string
		if err := a.DB.Read.QueryRow(`SELECT current_database()`).Scan(&database); err != nil {
			t.Fatal(err)
		}
		u.Path = "/" + database
		address = u.String()
	}
	d, err := db.Open(t.Context(), address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	other.DB = d
	return &other
}

func TestEmailCodesAcrossInstances(t *testing.T) {
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			a, m, _ := newCodeApp(t, engine)
			b := independentAuth(t, a)
			var wg sync.WaitGroup
			var successes atomic.Int32
			var challenge string
			var mu sync.Mutex
			for i := range 8 {
				client := a
				if i%2 == 0 {
					client = b
				}
				wg.Go(func() {
					c, err := client.RequestLoginCode(t.Context(), "parallel@example.com", string(rune('a'+i)))
					if err == nil {
						successes.Add(1)
						mu.Lock()
						challenge = c
						mu.Unlock()
					} else if !errors.Is(err, ErrCodeLimited) {
						t.Errorf("send: %v", err)
					}
				})
			}
			wg.Wait()
			if successes.Load() != 1 {
				t.Fatalf("parallel sends: %d", successes.Load())
			}
			code := m.code(t)
			successes.Store(0)
			for i := range 8 {
				client := a
				if i%2 == 0 {
					client = b
				}
				wg.Go(func() {
					if _, err := client.VerifyLoginCode(t.Context(), challenge, code, string(rune('a'+i))); err == nil {
						successes.Add(1)
					} else if !errors.Is(err, ErrBadCode) {
						t.Errorf("verify: %v", err)
					}
				})
			}
			wg.Wait()
			if successes.Load() != 1 {
				t.Fatalf("parallel verifications: %d", successes.Load())
			}
		})
	}
}

func TestEmailCodeBrowserGuards(t *testing.T) {
	a, m, _ := newCodeApp(t, "sqlite")
	rt := web.NewRouter(slog.New(slog.DiscardHandler), nil)
	a.Routes(rt)
	rt.Mount("GET /private", a.Require(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})))
	browser := &app{t: t, auth: a, h: rt.Handler()}
	if rec := browser.do("GET", "/login/verify", nil); rec.Code != 303 || rec.Header().Get("Location") != "/login" {
		t.Fatal("verify needs a challenge")
	}
	r := httptest.NewRequest("POST", "https://example.com/login", strings.NewReader("email_address=cross%40example.com"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	w := httptest.NewRecorder()
	browser.h.ServeHTTP(w, r)
	if w.Code != http.StatusUnprocessableEntity || len(m.sent) != 0 {
		t.Fatalf("cross-site send: status=%d, emails=%d", w.Code, len(m.sent))
	}
	browser.do("GET", "/private", nil)
	browser.do("POST", "/login", url.Values{"email_address": {"rider@example.com"}})
	if cookie := browser.cookie(codeCookie); cookie == nil || !cookie.HttpOnly || !cookie.Secure {
		t.Fatal("challenge cookie isn't protected")
	}
	if rec := browser.do("POST", "/login", url.Values{"email_address": {"rider@example.com"}}); rec.Header().Get("Location") != "/login/verify" || len(m.sent) != 1 {
		t.Fatal("limited resend should preserve the existing verification flow")
	}
	var failed string
	a.Failed = func(_ *http.Request, email string) { failed = email }
	browser.do("POST", "/login/verify", url.Values{"code": {"wrong"}})
	if failed != "rider@example.com" {
		t.Fatal("failed hook missing")
	}
	a.Attempt = func(*http.Request) bool { return false }
	browser.do("POST", "/login/verify", url.Values{"code": {m.code(t)}})
	if browser.cookie("session") != nil {
		t.Fatal("attempt hook ignored")
	}
	a.Attempt = nil
	if rec := browser.do("POST", "/login/verify", url.Values{"code": {m.code(t)}}); rec.Header().Get("Location") != "/private" {
		t.Fatal("return-to lost")
	}

	a2, m2, _ := newCodeApp(t, "sqlite")
	rt2 := web.NewRouter(slog.New(slog.DiscardHandler), nil)
	a2.Routes(rt2)
	b2 := &app{t: t, auth: a2, h: rt2.Handler()}
	b2.do("POST", "/login", url.Values{"email_address": {"rider@example.com"}})
	b2.cookie(codeCookie).Value += "tampered"
	b2.do("POST", "/login/verify", url.Values{"code": {m2.code(t)}})
	if b2.cookie("session") != nil {
		t.Fatal("tampered challenge accepted")
	}
}
