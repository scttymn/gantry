package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/web"
)

func insertUser(a *Auth, tx *db.Tx) (id int64, err error) {
	err = tx.QueryRowContext(context.Background(), `INSERT INTO users (created_at, updated_at) VALUES ($1, $1) RETURNING id`, a.now()).Scan(&id)
	return id, err
}

func countOf(t *testing.T, a *Auth, table string) (n int) {
	t.Helper()
	if err := a.DB.Read.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestEmailIdentities(t *testing.T) {
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			t.Run("a taken address adds no user", func(t *testing.T) {
				a, _, _, _ := newChangeApp(t, engine, "me@example.com")
				if _, err := a.CreateUser(t.Context(), " ME@example.com", password); !errors.Is(err, ErrEmailTaken) {
					t.Fatal(err)
				}
				if n := countOf(t, a, "users"); n != 1 {
					t.Fatalf("%d users", n)
				}
			})
			t.Run("someone else signs up with the address meanwhile", func(t *testing.T) {
				a, m, _ := newCodeApp(t, engine)
				var first int64
				a.EmailCodes.CreateUser = func(ctx context.Context, tx *db.Tx, email string) (int64, error) {
					var err error
					if first, err = insertUser(a, tx); err != nil {
						return 0, err
					}
					if err := a.AddEmail(ctx, tx, first, email, ""); err != nil {
						return 0, err
					}
					return insertUser(a, tx)
				}
				c, err := a.RequestLoginCode(t.Context(), "raced@example.com", "ip")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := a.VerifyLoginCode(t.Context(), c, m.code(t), "ip"); !errors.Is(err, ErrBadCode) && err != nil {
					t.Fatalf("the transaction was left broken: %v", err)
				}
				if n := countOf(t, a, "users"); n != 0 {
					t.Fatalf("%d users left by the lost sign-up", n)
				}
			})
			t.Run("an app's own row, and an administrator's change", func(t *testing.T) {
				a, _, _, _ := newChangeApp(t, engine, "me@example.com", "them@example.com")
				digest, err := Hash(password)
				if err != nil {
					t.Fatal(err)
				}
				var id int64
				err = a.DB.Tx(t.Context(), func(tx *db.Tx) error {
					if id, err = insertUser(a, tx); err != nil {
						return err
					}
					return a.AddEmail(t.Context(), tx, id, " Boss@Example.com ", digest)
				})
				if err != nil {
					t.Fatal(err)
				}
				if u, ok := a.Authenticate(t.Context(), "boss@example.com", password); !ok || u.ID != id {
					t.Fatalf("signing in: %+v %v", u, ok)
				}
				s, r := startSession(t, a, User{ID: id})
				link, err := a.ResetToken(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
				if err := a.SetEmail(t.Context(), id, "THEM@example.com"); !errors.Is(err, ErrEmailTaken) {
					t.Fatalf("a taken address: %v", err)
				}
				if err := a.SetEmail(t.Context(), id, "chief@example.com"); err != nil {
					t.Fatal(err)
				}
				if u, ok := a.Authenticate(t.Context(), "chief@example.com", password); !ok || u.ID != id {
					t.Fatal("the password didn't move with the address")
				}
				if _, ok := a.Authenticate(t.Context(), "boss@example.com", password); ok {
					t.Fatal("the old address still signs in")
				}
				if _, got, err := a.Session(r); err != nil || got.ID != s.ID {
					t.Fatalf("the session: %+v %v", got, err)
				}
				if _, err := a.UserByResetToken(t.Context(), link); !errors.Is(err, ErrBadToken) {
					t.Fatalf("a reset link sent to the old address: %v", err)
				}
				if err := a.SetEmail(t.Context(), 999, "who@example.com"); !errors.Is(err, ErrNoUser) {
					t.Fatal(err)
				}
				if err := a.SetPassword(t.Context(), 999, password); !errors.Is(err, ErrNoUser) {
					t.Fatal(err)
				}
			})
			t.Run("an unverified address can only be verified", func(t *testing.T) {
				a, m, now, users := newChangeApp(t, engine, "me@example.com")
				me := users[0]
				verifiedAt := func() int64 {
					t.Helper()
					u, err := a.accountByID(t.Context(), me.ID)
					if err != nil {
						t.Fatal(err)
					}
					return u.verifiedAt
				}
				signsIn := func(with string) bool {
					_, ok := a.Authenticate(t.Context(), "me@example.com", with)
					return ok
				}
				if at := verifiedAt(); at != now.Unix() || !signsIn("unused password") {
					t.Fatalf("a user an administrator added: verified at %d, want %d", at, now.Unix())
				}

				unverify(t, a, me)
				if signsIn("unused password") {
					t.Fatal("signed in with an unverified address")
				}
				if err := a.SetPassword(t.Context(), me.ID, password); err != nil {
					t.Fatal(err)
				}
				if verifiedAt() != 0 || signsIn(password) {
					t.Fatal("a new password alone verified the address")
				}
				old, _ := startSession(t, a, User{ID: me.ID})
				c, err := a.RequestLoginCode(t.Context(), "me@example.com", "ip")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := a.VerifyLoginCode(t.Context(), c, m.code(t), "ip"); err != nil {
					t.Fatal(err)
				}
				if at := verifiedAt(); at != now.Unix() {
					t.Fatalf("verified at %d, want %d", at, now.Unix())
				}
				if live, err := a.LiveSessions(t.Context(), []int64{old.ID}); err != nil || live[old.ID] || signsIn(password) {
					t.Fatalf("whoever typed the address first is still in: %v %v", live, err)
				}

				unverify(t, a, me)
				link, err := a.ResetToken(t.Context(), me.ID)
				if err != nil {
					t.Fatal(err)
				}
				u, err := a.UserByResetToken(t.Context(), link)
				if err != nil {
					t.Fatal(err)
				}
				if err := a.setPassword(t.Context(), u, password); err != nil {
					t.Fatal(err)
				}
				if verifiedAt() == 0 || !signsIn(password) {
					t.Fatal("a reset link didn't verify the address it went to")
				}

				unverify(t, a, me)
				if err := a.SetEmail(t.Context(), me.ID, "me@example.com"); err != nil || !signsIn(password) {
					t.Fatalf("an administrator's word didn't verify the address: %v", err)
				}
			})
			t.Run("what changed since it was checked", func(t *testing.T) {
				a, m, _, users := newChangeApp(t, engine, "me@example.com")
				me := users[0]
				start := func(u User) error {
					w := httptest.NewRecorder()
					_, err := a.StartSession(w, httptest.NewRequest("POST", "https://example.com/login", nil), u)
					if err != nil && len(w.Result().Cookies()) != 0 {
						t.Errorf("a refused sign-in set cookies: %v", w.Result().Cookies())
					}
					return err
				}
				before, ok := a.Authenticate(t.Context(), "me@example.com", "unused password")
				if !ok {
					t.Fatal("can't sign in")
				}
				link, err := a.ResetToken(t.Context(), me.ID)
				if err != nil {
					t.Fatal(err)
				}
				resetting, err := a.UserByResetToken(t.Context(), link)
				if err != nil {
					t.Fatal(err)
				}
				if err := a.SetPassword(t.Context(), me.ID, password); err != nil {
					t.Fatal(err)
				}
				if err := start(before); !errors.Is(err, ErrSignInChanged) {
					t.Errorf("the old password signed in after a reset: %v", err)
				}
				if err := a.setPassword(t.Context(), resetting, "another password"); !errors.Is(err, ErrSignInChanged) {
					t.Errorf("a used-up reset link set a password: %v", err)
				}
				if now, ok := a.Authenticate(t.Context(), "me@example.com", password); !ok || start(now) != nil {
					t.Error("the new password doesn't sign in")
				}

				c, err := a.RequestLoginCode(t.Context(), "me@example.com", "ip")
				if err != nil {
					t.Fatal(err)
				}
				coded, err := a.VerifyLoginCode(t.Context(), c, m.code(t), "ip")
				if err != nil {
					t.Fatal(err)
				}
				if err := a.SetEmail(t.Context(), me.ID, "new@example.com"); err != nil {
					t.Fatal(err)
				}
				if err := start(coded); !errors.Is(err, ErrSignInChanged) {
					t.Errorf("a code sent to the old address signed in: %v", err)
				}
			})
			t.Run("a session that ended can't change the email", func(t *testing.T) {
				a, m, now, users := newChangeApp(t, engine, "me@example.com")
				ends := map[string]func(s Session) error{
					"signed out": func(s Session) error { return a.EndSession(t.Context(), s.ID) },
					"expired": func(Session) error {
						*now = now.Add(defaultLifetime)
						return nil
					},
				}
				for how, end := range ends {
					*now = now.Add(time.Hour)
					s, r := startSession(t, a, users[0])
					challenge, err := a.RequestEmailChange(t.Context(), users[0].ID, "thief@example.com", "ip")
					if err != nil {
						t.Fatal(err)
					}
					if err := end(s); err != nil {
						t.Fatal(err)
					}
					if how == "expired" {
						if _, err := a.DB.Write.Exec(`UPDATE auth_email_changes SET expires_at = $1`, now.Add(time.Hour).Unix()); err != nil {
							t.Fatal(err)
						}
					}
					other, _ := startSession(t, a, users[0])
					if _, err := a.ConfirmEmailChange(t.Context(), s, challenge, m.code(t), "ip"); !errors.Is(err, ErrNoSession) {
						t.Errorf("%s: %v", how, err)
					}
					if u, err := a.Find(t.Context(), users[0].ID); err != nil || u.EmailAddress != "me@example.com" {
						t.Errorf("%s, and the address became %q, %v", how, u.EmailAddress, err)
					}
					if live, err := a.LiveSessions(t.Context(), []int64{other.ID}); err != nil || !live[other.ID] {
						t.Errorf("%s, and it ended the user's live session: %v", how, err)
					}
					w := httptest.NewRecorder()
					if err := a.RenewSession(w, r, s); !errors.Is(err, ErrNoSession) || len(w.Result().Cookies()) != 0 {
						t.Errorf("%s, and renewed: %v", how, err)
					}
				}
			})
		})
	}
}

func TestOverlappingRequestsOnPostgres(t *testing.T) {
	const engine = "postgres"
	meanwhile := func(t *testing.T, a *Auth, other func() error, locked func(tx *db.Tx) error, then func(tx *db.Tx) error) error {
		t.Helper()
		result := make(chan error, 1)
		err := a.DB.Tx(t.Context(), func(tx *db.Tx) error {
			if err := locked(tx); err != nil {
				return err
			}
			go func() { result <- other() }()
			for waiting := false; !waiting; {
				select {
				case err := <-result:
					t.Fatalf("didn't wait for the transaction before it: %v", err)
				case <-t.Context().Done():
					t.Fatal("never waited")
				case <-time.After(5 * time.Millisecond):
				}
				if err := a.DB.Read.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
					return err
				}
			}
			return then(tx)
		})
		if err != nil {
			t.Fatalf("the transaction before it: %v", err)
		}
		return <-result
	}
	nothing := func(*db.Tx) error { return nil }

	t.Run("a code for an address that is moving away", func(t *testing.T) {
		a, m, now, users := newChangeApp(t, engine, "old@example.com")
		a.EmailCodes.Signup = false
		c, err := a.RequestLoginCode(t.Context(), "old@example.com", "ip")
		if err != nil {
			t.Fatal(err)
		}
		code := m.code(t)
		err = meanwhile(t, a, func() error {
			_, err := a.VerifyLoginCode(t.Context(), c, code, "ip")
			return err
		}, func(tx *db.Tx) error { return moveEmail(t.Context(), tx, users[0].ID, "new@example.com", now.Unix()) }, nothing)
		if !errors.Is(err, ErrBadCode) {
			t.Fatalf("the old address's code signed in as whoever left it: %v", err)
		}
	})
	t.Run("a Google sign-in for an address that is moving away", func(t *testing.T) {
		f := newSocialFixture(t, engine, "google")
		u, err := f.a.CreateUser(t.Context(), "person@example.com", password)
		if err != nil {
			t.Fatal(err)
		}
		f.a.Social.Signup = false
		who := SocialIdentity{Provider: "google", Subject: "g-1", Email: "person@example.com", EmailVerified: true, AuthoritativeEmail: true}
		err = meanwhile(t, f.a, func() error {
			_, err := f.a.socialUser(httptest.NewRequest("GET", "https://example.com/", nil), who, 0)
			return err
		}, func(tx *db.Tx) error { return moveEmail(t.Context(), tx, u.ID, "new@example.com", f.a.now().Unix()) }, nothing)
		if !errors.Is(err, ErrNoUser) {
			t.Fatalf("linked to the account that left the address: %v", err)
		}
	})
	t.Run("changing an email while signing out everywhere", func(t *testing.T) {
		a, _, now, users := newChangeApp(t, engine, "me@example.com")
		_, _ = startSession(t, a, users[0])
		mine, _ := startSession(t, a, users[0])
		err := meanwhile(t, a, func() error {
			return a.EndOtherSessions(t.Context(), Session{UserID: users[0].ID})
		}, func(tx *db.Tx) error {
			if err := moveEmail(t.Context(), tx, users[0].ID, "new@example.com", now.Unix()); err != nil {
				return err
			}
			_, err := a.lockSession(t.Context(), tx, mine)
			return err
		}, func(tx *db.Tx) error { return a.endOthers(t.Context(), tx, mine) })
		if err != nil {
			t.Fatalf("signing out everywhere: %v", err)
		}
		if n := countOf(t, a, "sessions"); n != 0 {
			t.Fatalf("%d sessions left", n)
		}
	})
	t.Run("asking for a change waits for the sending limits first", func(t *testing.T) {
		a, _, _, users := newChangeApp(t, engine, "me@example.com")
		me := users[0].ID
		err := meanwhile(t, a, func() error {
			_, err := a.RequestEmailChange(t.Context(), me, "one@example.com", "ip")
			return err
		}, func(tx *db.Tx) error {
			return a.throttle(t.Context(), tx, a.sendLimits("other@example.com", "ip")...)
		}, func(tx *db.Tx) error {
			_, err := lockedByID(t.Context(), tx, me)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	t.Run("asking for a change while confirming one", func(t *testing.T) {
		a, _, _, users := newChangeApp(t, engine, "me@example.com")
		me := users[0].ID
		if _, err := a.RequestEmailChange(t.Context(), me, "one@example.com", "ip"); err != nil {
			t.Fatal(err)
		}
		err := meanwhile(t, a, func() error {
			_, err := a.ConfirmEmailChange(t.Context(), Session{UserID: me}, "none", "000000", "other ip")
			return err
		}, func(tx *db.Tx) error {
			_, err := lockedByID(t.Context(), tx, me)
			return err
		}, func(tx *db.Tx) error {
			_, err := tx.Exec(`DELETE FROM auth_email_changes WHERE user_id = $1`, me)
			return err
		})
		if !errors.Is(err, ErrBadCode) {
			t.Fatal(err)
		}
	})
}

func unverify(t *testing.T, a *Auth, u User) {
	t.Helper()
	if _, err := a.DB.Write.Exec(`UPDATE auth_identities SET verified_at = 0 WHERE provider = 'email' AND user_id = $1`, u.ID); err != nil {
		t.Fatal(err)
	}
}

const usersWithEmails = `CREATE TABLE users (
  id %s PRIMARY KEY,
  email_address text NOT NULL,
  password_digest text NOT NULL,
  created_at %s NOT NULL,
  updated_at %[2]s NOT NULL
);
CREATE UNIQUE INDEX index_users_on_email_address ON users (email_address);
`

const identitiesBeforePasswords = `-- migrate:up
CREATE TABLE auth_identities (
 provider text NOT NULL,
 subject text NOT NULL,
 user_id bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 email_address text NOT NULL DEFAULT '',
 verified_at bigint NOT NULL,
 PRIMARY KEY (provider, subject),
 UNIQUE (provider, user_id)
);
`

func documentedMoves(t *testing.T) (plain map[string]string, social string, dropOld map[string]string) {
	t.Helper()
	doc, err := os.ReadFile("../docs/auth.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "\n## Moving emails to identities\n")
	section, _, _ = strings.Cut(section, "\n## ")
	var blocks []string
	for _, block := range strings.Split(section, "```sql\n")[1:] {
		block, _, _ = strings.Cut(block, "```")
		if strings.HasPrefix(block, "-- migrate:up") {
			blocks = append(blocks, block)
		}
	}
	if len(blocks) != 5 {
		t.Fatalf("docs/auth.md has %d migrations under ## Moving emails to identities, want SQLite's and Postgres's for apps without social sign-in, one for apps with it, and SQLite's and Postgres's that drop the old columns", len(blocks))
	}
	return map[string]string{"sqlite": blocks[0], "postgres": blocks[1]}, blocks[2], map[string]string{"sqlite": blocks[3], "postgres": blocks[4]}
}

func TestDocumentedMoveToIdentities(t *testing.T) {
	plain, social, dropOld := documentedMoves(t)
	digest, err := Hash(password)
	if err != nil {
		t.Fatal(err)
	}
	for _, engine := range []string{"sqlite", "postgres"} {
		for _, hadSocial := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/social=%v", engine, hadSocial), func(t *testing.T) {
				id, stamp := "integer", "datetime"
				if engine == "postgres" {
					id, stamp = "bigint GENERATED BY DEFAULT AS IDENTITY", "timestamptz"
				}
				users := string(recipe(t, engine, "../cmd/gantry/templates/emailcodes/users.sql.tmpl").Data)
				_, sessions, _ := strings.Cut(users, `CREATE TABLE "sessions"`)
				move := plain[engine]
				old := "-- migrate:up\n" + fmt.Sprintf(usersWithEmails, id, stamp) + `CREATE TABLE "sessions"` + sessions
				before := fstest.MapFS{
					"00001_old.sql":   {Data: []byte(old)},
					"00003_codes.sql": recipe(t, engine, "../cmd/gantry/templates/emailcodes/codes.sql.tmpl"),
				}
				if hadSocial {
					move = social
					before["00004_social.sql"] = &fstest.MapFile{Data: []byte(identitiesBeforePasswords)}
				}
				a, m, now := bareCodeApp(t, engine, before)
				run := func(query string, args ...any) {
					t.Helper()
					if _, err := a.DB.Write.Exec(query, args...); err != nil {
						t.Fatalf("%s: %v", query, err)
					}
				}
				for _, u := range [][2]string{{"password@example.com", digest}, {"code@example.com", ""}, {"moved@example.com", ""}} {
					run(`INSERT INTO users (email_address, password_digest, created_at, updated_at) VALUES ($1, $2, $3, $3)`, u[0], u[1], *now)
				}
				run(`INSERT INTO sessions (user_id, token_digest, created_at, last_seen_at) VALUES (1, 'kept', $1, $1)`, *now)
				if hadSocial {
					run(`INSERT INTO auth_identities VALUES ('google', 'g-1', 2, 'other@example.net', 7), ('email', 'code@example.com', 2, 'code@example.com', 8), ('email', 'stale@example.com', 3, 'stale@example.com', 9)`)
				}
				func() {
					defer func() {
						if recover() == nil {
							t.Error("Routes started before the move")
						}
					}()
					a.Routes(web.NewRouter(slog.New(slog.DiscardHandler), nil))
				}()

				schema := func() string {
					t.Helper()
					if engine == "postgres" {
						if _, err := exec.LookPath("pg_dump"); err != nil {
							return ""
						}
					}
					made, err := a.DB.Schema(t.Context(), "app_migrations")
					if err != nil {
						t.Fatal(err)
					}
					return made
				}
				schemaBefore := schema()
				after := maps.Clone(before)
				after["00005_move_emails.sql"] = &fstest.MapFile{Data: []byte(move)}
				if err := a.DB.Migrate(t.Context(), after, "app_migrations"); err != nil {
					t.Fatal(err)
				}
				a.Routes(web.NewRouter(slog.New(slog.DiscardHandler), nil))
				if u, ok := a.Authenticate(t.Context(), "password@example.com", password); ok == hadSocial || ok && u.ID != 1 {
					t.Fatalf("the password: %+v %v", u, ok)
				}
				if n := countOf(t, a, "sessions"); n != 1 {
					t.Fatalf("%d sessions kept", n)
				}
				var oldVersionReads string
				if err := a.DB.Read.QueryRow(`SELECT u.email_address FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.token_digest = 'kept'`).Scan(&oldVersionReads); err != nil || oldVersionReads != "password@example.com" {
					t.Fatalf("an instance of the old version finds %q signed in, %v", oldVersionReads, err)
				}
				wantVerified := map[int64]bool{1: !hadSocial, 2: true, 3: !hadSocial}
				for id, want := range wantVerified {
					if u, err := a.accountByID(t.Context(), id); err != nil || (u.verifiedAt > 0) != want {
						t.Fatalf("user %d: %+v %v, want verified %v", id, u, err, want)
					}
				}
				if _, err := a.FindByEmail(t.Context(), "stale@example.com"); !errors.Is(err, ErrNoUser) {
					t.Fatalf("a stale proof became an address: %v", err)
				}
				if hadSocial {
					var owner int64
					if err := a.DB.Read.QueryRow(`SELECT user_id FROM auth_identities WHERE provider = 'google' AND subject = 'g-1'`).Scan(&owner); err != nil || owner != 2 {
						t.Fatalf("the Google identity: %d %v", owner, err)
					}
				}
				c, err := a.RequestLoginCode(t.Context(), "code@example.com", "ip")
				if err != nil {
					t.Fatal(err)
				}
				if u, err := a.VerifyLoginCode(t.Context(), c, m.code(t), "ip"); err != nil || u.ID != 2 {
					t.Fatalf("a code: %+v %v", u, err)
				}
				*now = now.Add(time.Minute)
				if _, err := a.CreateUser(t.Context(), "after@example.com", password); err != nil {
					t.Fatalf("a new user: %v", err)
				}
				run(`INSERT INTO users (created_at, updated_at) VALUES ($1, $1)`, *now)
				wantEmails, wantDigests := 5, 2
				if !hadSocial {
					oldVersionWrites(t, a, digest, *now)
					wantEmails, wantDigests = 7, 4
				}

				if _, err := a.DB.Rollback(t.Context(), after, "app_migrations", 1); err != nil {
					t.Fatal(err)
				}
				var emails, digests int
				if err := a.DB.Read.QueryRow(`SELECT COUNT(DISTINCT email_address), SUM(CASE WHEN password_digest <> '' THEN 1 ELSE 0 END) FROM users`).Scan(&emails, &digests); err != nil || emails != wantEmails || digests != wantDigests {
					t.Fatalf("rolled back: %d emails, %d passwords, %v", emails, digests, err)
				}
				if _, err := a.DB.Write.Exec(`INSERT INTO users (email_address, password_digest, created_at, updated_at) VALUES ('after@example.com', '', $1, $1)`, *now); err == nil || !db.IsUnique(err) {
					t.Fatalf("rolled back, two users may share an address: %v", err)
				}
				var proofs int
				err = a.DB.Read.QueryRow(`SELECT COUNT(*) FROM auth_identities WHERE provider = 'email'`).Scan(&proofs)
				if hadSocial && (err != nil || proofs != 2) {
					t.Fatalf("rolled back: %d proofs, %v", proofs, err)
				}
				if !hadSocial && err == nil {
					t.Fatal("rolled back, yet auth_identities is there")
				}
				if now := schema(); now != schemaBefore {
					t.Fatalf("rolled back, the schema is\n%s\nwant\n%s", now, schemaBefore)
				}

				if err := a.DB.Migrate(t.Context(), after, "app_migrations"); err != nil {
					t.Fatal(err)
				}
				var invented int
				if err := a.DB.Read.QueryRow(`SELECT COUNT(*) FROM auth_identities WHERE email_address LIKE 'no-email-%'`).Scan(&invented); err != nil || invented != 0 {
					t.Fatalf("%d users without an email got one, %v", invented, err)
				}
				after["00006_drop_old_emails.sql"] = &fstest.MapFile{Data: []byte(dropOld[engine])}
				if err := a.DB.Migrate(t.Context(), after, "app_migrations"); err != nil {
					t.Fatal(err)
				}
				canSignIn := []string{"after@example.com"}
				if !hadSocial {
					canSignIn = append(canSignIn, "renamed@example.com", "code@example.com", "signedup@example.com")
				}
				for _, email := range canSignIn {
					if _, ok := a.Authenticate(t.Context(), email, password); !ok {
						t.Errorf("%s can't sign in once the old columns are gone", email)
					}
				}
				if _, err := a.CreateUser(t.Context(), "last@example.com", password); err != nil {
					t.Errorf("a new user once the old columns are gone: %v", err)
				}
			})
		}
	}
}

func oldVersionWrites(t *testing.T, a *Auth, digest string, now time.Time) {
	t.Helper()
	for _, write := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO users (email_address, password_digest, created_at, updated_at) VALUES ('signedup@example.com', $1, $2, $2)`, []any{digest, now}},
		{`UPDATE users SET email_address = 'renamed@example.com', updated_at = $1 WHERE id = 1`, []any{now}},
		{`UPDATE users SET password_digest = $1, updated_at = $2 WHERE id = 2`, []any{digest, now}},
		{`INSERT INTO users (email_address, created_at, updated_at) VALUES ('nopassword@example.com', $1, $1)`, []any{now}},
	} {
		if _, err := a.DB.Write.Exec(write.query, write.args...); err != nil {
			t.Fatalf("an old instance can't run %s: %v", write.query, err)
		}
	}
	for _, email := range []string{"signedup@example.com", "renamed@example.com", "code@example.com"} {
		if _, ok := a.Authenticate(t.Context(), email, password); !ok {
			t.Errorf("%s signed up or changed on an old instance and can't sign in on a new one", email)
		}
	}
	if err := a.SetPassword(t.Context(), 1, "set on a new instance"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DB.Write.Exec(`UPDATE users SET email_address = 'again@example.com' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Authenticate(t.Context(), "again@example.com", "set on a new instance"); !ok {
		t.Error("an old instance's change of address undid a password set on a new one")
	}
	if err := a.SetEmail(t.Context(), 1, "renamed@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DB.Write.Exec(`UPDATE users SET password_digest = $1 WHERE id = 1`, digest+" "); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DB.Write.Exec(`UPDATE users SET password_digest = $1 WHERE id = 1`, digest); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Authenticate(t.Context(), "renamed@example.com", password); !ok {
		t.Error("an old instance's password undid an address set on a new one")
	}
	if _, err := a.FindByEmail(t.Context(), "password@example.com"); !errors.Is(err, ErrNoUser) {
		t.Errorf("an address given up on an old instance still signs in: %v", err)
	}
}
