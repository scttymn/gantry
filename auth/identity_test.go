package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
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
			t.Run("an unproved address is proved by its code", func(t *testing.T) {
				a, m, now, users := newChangeApp(t, engine, "me@example.com")
				proved := func() int64 {
					t.Helper()
					u, err := a.accountByID(t.Context(), a.DB.Read, users[0].ID)
					if err != nil {
						t.Fatal(err)
					}
					return u.verifiedAt
				}
				if at := proved(); at != 0 {
					t.Fatalf("a typed address counts as proved at %d", at)
				}
				c, err := a.RequestLoginCode(t.Context(), "me@example.com", "ip")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := a.VerifyLoginCode(t.Context(), c, m.code(t), "ip"); err != nil {
					t.Fatal(err)
				}
				if at := proved(); at != now.Unix() {
					t.Fatalf("proved at %d, want %d", at, now.Unix())
				}
				if err := a.SetEmail(t.Context(), users[0].ID, "typed@example.com"); err != nil {
					t.Fatal(err)
				}
				if at := proved(); at != 0 {
					t.Fatalf("an administrator's change counts as proved at %d", at)
				}
			})
		})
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

func documentedMoves(t *testing.T) (plain, social, dropOld string) {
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
	if len(blocks) != 3 {
		t.Fatalf("docs/auth.md has %d migrations under ## Moving emails to identities, want one for apps without social sign-in, one for apps with it, and one that drops the old columns", len(blocks))
	}
	return blocks[0], blocks[1], blocks[2]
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
				move := plain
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
				if u, ok := a.Authenticate(t.Context(), "password@example.com", password); !ok || u.ID != 1 {
					t.Fatalf("the password: %+v %v", u, ok)
				}
				if n := countOf(t, a, "sessions"); n != 1 {
					t.Fatalf("%d sessions kept", n)
				}
				var oldVersionReads string
				if err := a.DB.Read.QueryRow(`SELECT u.email_address FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.token_digest = 'kept'`).Scan(&oldVersionReads); err != nil || oldVersionReads != "password@example.com" {
					t.Fatalf("an instance of the old version finds %q signed in, %v", oldVersionReads, err)
				}
				wantProof := map[int64]int64{1: 0, 2: 0, 3: 0}
				if hadSocial {
					wantProof[2] = 8
				}
				for id, want := range wantProof {
					if u, err := a.accountByID(t.Context(), a.DB.Read, id); err != nil || u.verifiedAt != want {
						t.Fatalf("user %d: %+v %v, want proof %d", id, u, err, want)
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

				if _, err := a.DB.Rollback(t.Context(), after, "app_migrations", 1); err != nil {
					t.Fatal(err)
				}
				var emails, digests int
				if err := a.DB.Read.QueryRow(`SELECT COUNT(DISTINCT email_address), SUM(CASE WHEN password_digest <> '' THEN 1 ELSE 0 END) FROM users`).Scan(&emails, &digests); err != nil || emails != 4 || digests != 2 {
					t.Fatalf("rolled back: %d emails, %d passwords, %v", emails, digests, err)
				}
				if _, err := a.DB.Write.Exec(`INSERT INTO users (email_address, password_digest, created_at, updated_at) VALUES ('after@example.com', '', $1, $1)`, *now); err == nil || !db.IsUnique(err) {
					t.Fatalf("rolled back, two users may share an address: %v", err)
				}
				var proofs int
				err = a.DB.Read.QueryRow(`SELECT COUNT(*) FROM auth_identities WHERE provider = 'email'`).Scan(&proofs)
				if hadSocial && (err != nil || proofs != 1) {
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
				run(`INSERT INTO users (email_address, password_digest, created_at, updated_at) VALUES ('late@example.com', $1, $2, $2)`, digest, *now)
				after["00006_drop_old_emails.sql"] = &fstest.MapFile{Data: []byte(dropOld)}
				if err := a.DB.Migrate(t.Context(), after, "app_migrations"); err != nil {
					t.Fatal(err)
				}
				for _, email := range []string{"password@example.com", "after@example.com", "late@example.com"} {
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
