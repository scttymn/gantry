# Authentication

Gantry supports email/password login and passwordless **email codes**, with the
same database-backed sessions. Email codes are an explicit application choice;
existing applications keep their current password login. Apple and Google can
be added as [social identities](social-login.md), sharing the same users and
sessions. With email codes, a signed-in user can
[change their email address](#changing-a-users-email) once the new address
proves itself. TOTP authenticator apps and passkeys remain planned features.

## Users, identities and sessions

Auth keeps three things apart:

| Table | What it holds | Who writes it |
| --- | --- | --- |
| `users` | who someone is: an id, timestamps and the app's own columns | the app |
| `auth_identities` | how they prove it: one row per way to sign in | Auth |
| `sessions` | where they are signed in: one row per browser | Auth |

An email address is an identity, not a property of the user. Its row has
`provider = 'email'` and the lowercased address as `subject`, with the password's
digest when there is one, and `verified_at`: when it was last verified, or 0 for
never. An unverified email can't sign in; it can only be sent a code or a reset
link, and using that verifies it. The first code also clears a password set
before it and ends the sessions, since someone else may have set them up. An
address counts as verified when an administrator or the app adds it
(`CreateUser`, `AddEmail`, `SetEmail`), so let strangers sign up only by code
(`--signup`). A Google or Apple row's subject is
the id the provider gave. The database holds a user to one identity per
provider, and an identity to one user.

`auth.User` is the id and the email address. To read addresses in the app's own
queries, join the table:

```sql
SELECT users.*, COALESCE(auth_identities.email_address, '') AS email_address
FROM users LEFT JOIN auth_identities
  ON auth_identities.user_id = users.id AND auth_identities.provider = 'email'
```

Never write `auth_identities` or `sessions` from the app. Use:

- `CreateUser` for a user with an email and password. A `CreateUser` hook, on
  `EmailCodes`, `FirstUser` or `Social`, only inserts the app's `users` row and
  returns its id. Auth adds the identity.
- `AddEmail(ctx, tx, userID, email, passwordDigest)` for a user the app inserted
  itself, in the same transaction.
- `SetEmail` for an administrator's change, and
  [the email pages](#changing-a-users-email) for a user's own.
- `SetPassword`, `EndSession` and `EndOtherSessions`.

A taken address is `ErrEmailTaken` from each of them. An app that signs people in
through `Authenticate` or `VerifyLoginCode` itself passes the user they return
to `StartSession`: `ErrSignInChanged` means the password or address changed in
between, and `ConfirmEmailChange` and `RenewSession` answer `ErrNoSession` when
the session ended meanwhile. Send both back to the sign-in page.

## Password login and first-install setup

`bin/gantry g auth` generates a thin wrapper around shared `gantry/auth`, views
in the app layout, migrations, tests, and the `auth:setup-code` operator task.
Follow its printed wiring steps. Default login/logout paths are `/login` and
`/logout`; old app-owned generators used `/session/new` and `/session`.

A fresh migration creates a singleton `auth_setup` row with `completed=false`.
When password routes start, Gantry generates a cryptographically random setup
code, saves it with file mode 0600 on the persistent data volume, and stores only
its digest in the database. It never prints the code in startup/deploy logs.
`/login` shows **Create your first account**, with setup code, email, password
and confirmation. The code proves control of the installation; it is not email
verification. The first account's roles remain the application's choice.

Retrieve the code in your trusted terminal:

```sh
bin/gantry task auth:setup-code
```

On production, an operator logged in to Houston (`houston login`) can retrieve it
from the app's folder:

```sh
houston exec --server /app task auth:setup-code
```

This requires Houston v0.5.10 or newer (`houston exec --server`) and the saved
`houston login`: it goes through Mission Control's API, no SSH needed. It runs in the
first matching running web container and sends output directly to your terminal,
without recording it in deployment logs. With an older Houston CLI, run
`/app task auth:setup-code` in an authorized terminal inside the deployed app
container instead. Automatic retrieval in Houston's UI is not implemented.

Do not put this command in a release hook or repeat its output in logs/chat.
Append `--rotate` to replace a lost pending code, invalidating the old one; it
cannot reopen completed setup.

Creating the account and recording completion happen in one transaction, with
cross-process database locking on SQLite and PostgreSQL. A second submission
cannot create another first account. Successful setup signs the user in,
clears the stored digest and removes the code file. Restarting/upgrading, deleting
the last user, or repeating an old form never reopens setup. Account recovery is
an explicit administrative operation, not an unauthenticated registration form.
Missing setup schema/state or database failures fail closed.

Shared Auth opts in with `FirstUser: &auth.FirstUser{CodeFile: absolutePath}`;
nil preserves existing behavior. `Routes` prepares setup at startup; custom
routers call `PrepareFirstUser(ctx)` themselves. Keep the code file on private
persistent storage, outside the public/assets tree. Instances share the setup
state in the app database. With separate volumes, retrieve the code on the
instance that generated it, or deliberately rotate it on the target instance.
If a filesystem/database write is interrupted, a digest mismatch fails closed;
operator rotation repairs an incomplete setup.

Use `FirstUser.CreateUser(ctx, tx, email)` for required profile fields or the
application's initial administrator role. The callback inserts the `users` row
with tx and returns its id; Auth adds the email and password. Returning an error
rolls back the account and completion together. Custom setup views implement
`Views.Setup`; never echo passwords or the setup code. Every view answers with
`Page.Status` (200 when it's zero), as the generated ones do.
A programmatically created user through this configured Auth closes setup in the
same transaction. Startup also closes setup if it finds seeded/imported users.

**Existing installations:** add the `auth_setup` table through an app migration
but seed `completed=true`, even if there are currently zero users. Never use an
empty-user check to decide whether an existing installation is new. Missing rows
are errors, not permission to initialize. Whole-database restoration can restore
an older pending state; rotate its code before exposing such a restored install.
The framework does not recreate missing tables or reset completion automatically.

## Start an app with email codes

```sh
bin/gantry g auth --email-code --signup
```

`--signup` creates an account only after the user verifies their email. Omit it
for existing-account-only login. `bin/gantry g auth` generates password login and first-install setup using
the same shared Auth implementation. The generator refuses to overwrite existing auth files or
user/session migrations.

The email-code recipe writes user/session and code/limit migrations, templ views
inside the app's shared layout, a thin `app/auth` integration and an integration
test. Security-sensitive operations stay in `github.com/scttymn/gantry/auth`.
Follow its printed steps to generate views, migrate, configure mail, mount the
routes, and run tests. Generated code still needs wiring into `App`.

```go
a.Auth = auth.New(a.DB, a.Signer, a.Mail, a.Mail.From, []byte(authCodeKey))
a.Auth.Routes(rt)
rt.Scope("/account", web.Pipeline{a.Auth.Required}, func(s *web.Scope) {
    // The signed-in user is available through auth.Current(r).
})
```

The app owns the shared mail service and the authentication secret. Routes
validates email-code configuration at startup and panics on a missing database,
sender, valid From address or suitable key.

## Browser flow

1. `GET /login` asks for an email address.
2. `POST /login` sends a six-digit code and sets an HttpOnly challenge cookie.
3. `GET /login/verify` shows the code form, resend button and change-email link.
4. `POST /login/verify` verifies and consumes the code, optionally creates the
   user, then starts the same session used by password login. A wrong, expired
   or used code redirects (303) back to the code form with an alert.
5. `POST /logout` ends the session.

Custom `Paths.Login` moves the email form, its `/verify` routes and the
`/email` routes below.
`Paths.Logout`, `Paths.AfterLogin` and the normal return-to behavior also apply.
Custom views use `Views.RequestCode` and `Views.VerifyCode`; the latter receives
the address in `Page.EmailAddress`. Code mode does not mount password/reset forms.

Both signup modes send the same code email to a syntactically valid address.
Existing-account-only mode refuses an unknown user after code verification;
requesting a code never exposes whether the account exists, including through a
different SMTP path. The request itself never creates a user. Default signup
creates a user whose email identity has no password; none is emailed or
assigned. Apps with other required user fields supply
`EmailCodes.CreateUser(ctx, tx, email)`, which inserts the `users` row and
returns its id. This hook runs only after verification,
inside the consumption transaction; use the provided transaction and perform
external work after commit. An error rolls back signup and consumption.

## Changing a user's email

With email codes, the email address is how a user signs in, so a new address
proves itself before it replaces the old one. With `EmailCodes.ChangeEmail` set,
`Routes` mounts four pages under the login path. The `g auth --email-code`
recipe sets it. Leave it off when the app assigns addresses, for example to an
allowed domain or to match a billing record.

1. `GET /login/email` shows the user's address and a form for the new one.
2. `POST /login/email` sends a code to the new address and sets an HttpOnly
   challenge cookie.
3. `GET /login/email/verify` shows the code form, a resend button and a link to
   try another address.
4. `POST /login/email/verify` checks the code and changes the address. It ends
   the user's other sessions and emails the old address that the address
   changed. The session in this browser stays, with a new cookie, so a copy of
   the old one stops working.

Link `/login/email` from the app's account settings. Custom views use
`Views.ChangeEmail`, which gets the current address in `Page.EmailAddress`, and
`Views.VerifyEmailChange`, which gets the new one.

The pages ask for a recent sign-in. A session more than ten minutes old is sent
to sign in again, and comes back to the form after. So a stolen session cookie
alone can't move an account to the thief's address. Connecting a social
provider asks for the same. The app's own pages can ask for it with the
`a.Auth.RequiredRecently` filter, which works like `Required`.

The code goes only to the new address. Its digest binds the code to the
challenge, the user and the new address, so another user's session can't use
it. It works once, for ten minutes and five attempts, and a new request
replaces the user's pending one. The request never looks up whether another
account has the address, and the email reads the same either way. Only someone
who reads that address's mail can find out, when the code is confirmed
(`ErrEmailTaken`). When two accounts confirm the same address at once, the
primary key of `auth_identities` decides: one gets the address, and the
other gets `ErrEmailTaken`. Both codes are used up.

The notice to the old address doesn't name the new one. Once `Routes` has run,
Auth sends it after the answer, like a reset email, and `a.Auth.Wait()` waits
for it. Otherwise `ConfirmEmailChange` sends it before it returns. A failed
send is logged, and the change stands. With
[social login](social-login.md), the new address counts as proved, and the old
one no longer links anyone.

For mobile or custom controllers, call
`RequestEmailChange(ctx, userID, email, clientIP)` and keep its challenge in the
requesting client. Submit the challenge and the code to
`ConfirmEmailChange(ctx, session, challenge, code, clientIP)`. It ends the user's
other sessions and keeps that one: call `RenewSession(w, r, session)` after it.
An app that signs in with its own tokens passes `auth.Session{UserID: id}`,
which ends every session, and issues a new token. Ask for a recent sign-in before the request, as the pages do:
`RequiredRecently` for web pages, or the age of the app's token.

## Sessions and sign-out

Every sign-in method starts the same database session. A session ends 30 days
after its last use (`Idle`) or 90 days after sign-in (`Lifetime`), whichever
comes first. The cookie expires with `Lifetime`. Use is recorded at most hourly,
so `Idle` counts in hours. The generated `auth.New` sets both values, so change
them there. A zero value takes the default. `auth.NoLimit`, or any negative
duration, turns that limit off. With both limits off, a session lasts until
sign-out, as in Rails 8's generator.

To sign out, send `POST` (or `DELETE`) to `/logout` from a form:

```html
<form method="post" action="/logout"><button type="submit">Sign out</button></form>
```

The generated `SignOut` component is this form. `GET /logout` is not a route.
Any site can send a browser there with a link or a redirect, and cross-origin
protection guards only the methods that change state.

Password reset gives the same answer, equally fast, whether or not the address
has an account. Auth looks up the address and sends the email after the
response. At most 100 reset emails and email-change notices are in flight at
once. Past that, a reset request gets the same answer and no email, and a
notice is sent before the answer. `a.Auth.Wait()` waits for the emails in
flight, each a minute at most. Call it in `serve` after `server.Shutdown` and
before the database closes, so a deploy doesn't drop them. A test that reads
the reset email calls it first. The reset pages and the reset form's answers
send `Cache-Control: no-store` and `Referrer-Policy: no-referrer`, because the
edit page's address carries the reset token.

### Sessions in the app's own code

`auth.Current(r)` and `auth.CurrentSession(r)` are the user and session of a
request that went through `Required`. A handler that answers signed-out visitors
itself calls `a.Auth.Session(r)`. `ErrNoSession` means there is none, and any
other error is a failed lookup, not a signed-out visitor.

`EndOtherSessions(ctx, session)` signs a user out everywhere else.
`SignOut(w, r)` is what `/logout` does, for an app that answers with JSON.

A WebSocket outlives the request that opened it. Tie it to the session's id, and
close it when the session ends:

```go
a.Auth.SessionsEnded = func(ended []auth.Session) {
    for _, s := range ended {
        sockets.Close(s.ID)
    }
}
```

Auth calls it after each sign-out, new password, email change or expiry is
saved. It covers what this process did. Also call
`LiveSessions(ctx, ids)` from time to time for the sessions with open
connections: it finds those that ran out unused, went with a deleted user, or
ended in another process.

**Upgrading.** Apps that left `Idle` and `Lifetime` at zero now get the 30-day
and 90-day limits. A session idle for more than 30 days, or signed in more than
90 days ago, ends the next time it is used after the upgrade. Its user signs in
again. To keep the old behavior, set both values to `auth.NoLimit`. A sign-out
link (`<a href="/logout">`) no longer signs anyone out. Replace it with the form
above.

## Shared Auth and existing applications

Apps already using `gantry/auth` can add the code/limit migration from the
[email-code recipe](../cmd/gantry/templates/emailcodes/codes.sql.tmpl), then set:

```go
a.Auth.EmailCodes = &auth.EmailCodes{
    Key: []byte(authCodeKey), // configured outside the database
    Signup: true,            // only if this app permits self-registration
    DailyLimit: 90,           // example provider budget; zero omits this cap
}
```

The app still supplies `Mail`, `From`, `DB` and `Signer`. Every instance must
share the code key and database. The core schema is documented in `auth/auth.go`.
Users with existing passwords keep them unchanged.

Apps using the older generated, app-owned password implementation must adopt the
shared Auth deliberately, preserving their custom user fields, filters, paths
and views. Do not generate over an existing implementation. Keep auth schema
changes in the app's migrations; the library never creates tables at runtime.

For mobile or custom login controllers, call `RequestLoginCode(ctx, email, clientIP)`
and hold its returned opaque challenge in the requesting client. Submit the
challenge and emailed code to `VerifyLoginCode(ctx, challenge, code, clientIP)`.
On success use `StartSession`, or issue the app's existing API token. Keep the
challenge out of URLs/logs, use POST bodies, and derive the client IP from trusted
request/proxy metadata, never a field supplied by the caller. Call
`ValidateEmailCodes` during startup if not mounting Auth's browser routes.

## Delivery and development

Auth uses the [app-wide mail service](mail.md), shared with other features.
New apps capture mail at `/dev/inbox` automatically in development. Configure
`MAIL_FROM` and `SMTP_*` settings once for production delivery. For Resend, set
`SMTP_HOST=smtp.resend.com`, `SMTP_PORT=587`, `SMTP_USERNAME=resend` and supply the
API key as `SMTP_PASSWORD` through deployment secrets.

Custom integrations can still supply any `mail.Sender`, for example:

```go
sender := mail.SMTP{
    Host: "smtp.resend.com",
    Port: 587,
    Username: "resend",
    Password: resendAPIKey,
}
```

Use a verified sending domain and inject the API key through deployment secrets.
These are [Resend's SMTP settings](https://resend.com/docs/send-with-smtp); Gantry
is not tied to this provider. Provider quotas are separate from app limits.

Generate `AUTH_CODE_KEY` once from cryptographic randomness (for example,
`openssl rand -hex 32`) and store it in deployment secrets. At least 32 bytes are
required. Do not use a development constant or a key stored in the app database
for production: the key prevents offline guessing of short codes after a
database leak. Rotation invalidates outstanding codes and resets keyed rate
limit buckets; sessions are unaffected.

Tests inject a capturing sender. Development uses the shared persistent inbox.
Apps can also explicitly point SMTP at a separate local capture service, with
`SMTP_TLS=none` when it doesn't offer TLS. `mail.Log` is rejected in code mode because it logs a summary
without delivering a code. There is no shared development OTP or bypass code.

Delivery happens after the challenge transaction commits, without holding the
database connection. A reported delivery failure invalidates that challenge
and returns a retry message. It still counts against sending limits. A custom
asynchronous sender is responsible for queue persistence and delivery failure
handling; returning nil means it accepted responsibility for the message.

## Limits, concurrency and maintenance

| Control | Default |
| --- | --- |
| Code lifetime | 10 minutes |
| Attempts per challenge | 5 |
| Codes per address, for sign-in and email changes together | 3 in any 15 minutes, at least 1 minute apart |
| Code requests per IP | 20 in any 15 minutes |
| Email changes per user | 5 in any 15 minutes |
| Code checks per IP | 50 in any 15 minutes |
| Optional global sending cap | `DailyLimit` in any 24 hours |

Windows slide: a request stops counting one window after it was made, not at a
fixed boundary. Counts are kept in sixtieths of the window, so a refusal can
last up to a sixtieth longer than the exact time, never shorter. A refused
request isn't counted. Limits, guesses, resend replacement and one-time
consumption use database transactions. They apply across app instances sharing
that database, independent of the optional process-local `Auth.Limits` used by
password login. Issuing a new code invalidates the previous challenge for the
address. Parallel submissions can consume a code only once. Codes are generated
with `crypto/rand` and stored as an HMAC bound to the challenge and email. Auth
stores only the keyed digest. Codes necessarily pass through the configured
mail sender; the development inbox intentionally retains the complete test
email.

The browser pages tell a refused user how long to wait. The API returns a
`*auth.Limited`, which matches `ErrCodeLimited` and has `RetryAfter()`.

`Auth.Throttle(ctx, tx, key, rate)` puts the app's own sends under the same kind
of limit: an invitation, a resent receipt, a text message. Call it in the
transaction that does the work. Use one key per kind of request, and the same
`auth.Rate` for a key every time:

```go
err := a.DB.Tx(ctx, func(tx *db.Tx) error {
	key := "invite:" + strconv.FormatInt(user.ID, 10)
	if err := a.Auth.Throttle(ctx, tx, key, auth.Rate{Max: 5, Window: time.Hour, Cooldown: 30 * time.Second}); err != nil {
		return err
	}
	return models.New(tx).CreateInvite(ctx, params)
})
```

A handler that returns the refusal answers 429 with a `Retry-After` header. The
count commits only with the work, and the send belongs after the commit.
Throttle needs `EmailCodes` for its key and the `auth_rate_limits` table.

Schedule `Auth.PruneLoginCodes(ctx)` with Gantry jobs, for example hourly. It
deletes expired login and email-change challenges and expired limits, without
resetting active limits. This bounds retained data as new addresses and IPs
appear.

## Upgrading email codes

An app that set up email codes before email changes needs two migrations. The
first adds `auth_email_changes` and `auth_rate_limits`. `Routes` refuses to
start without them. An app that calls the API without `Routes` fails at its
first code request instead. The second drops `auth_code_limits`, once no
instance runs the old version. Instances that are still on the old version keep
counting in `auth_code_limits` until then, so limits restart once.

1. Run `bin/gantry g migration add_email_changes`.
2. Replace the new file's contents with this SQL, which works on SQLite and
   Postgres:

   ```sql
   -- migrate:up
   CREATE TABLE auth_email_changes (
     user_id bigint PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
     challenge_digest text NOT NULL UNIQUE,
     email_address text NOT NULL,
     code_digest text NOT NULL,
     expires_at bigint NOT NULL,
     attempts integer NOT NULL DEFAULT 0
   );
   CREATE INDEX auth_email_changes_expiry ON auth_email_changes (expires_at);
   CREATE TABLE auth_rate_limits (
     bucket text PRIMARY KEY,
     hits text NOT NULL,
     last_at bigint NOT NULL,
     expires_at bigint NOT NULL
   );
   CREATE INDEX auth_rate_limits_expiry ON auth_rate_limits (expires_at);

   -- migrate:down
   DROP TABLE auth_rate_limits;
   DROP TABLE auth_email_changes;
   ```

3. Deploy. The app runs the migration as it starts.
4. After the deploy, run `bin/gantry g migration drop_auth_code_limits`, give
   it this SQL, and deploy again:

   ```sql
   -- migrate:up
   DROP TABLE auth_code_limits;

   -- migrate:down
   CREATE TABLE auth_code_limits (
     bucket text PRIMARY KEY,
     count integer NOT NULL,
     expires_at bigint NOT NULL
   );
   CREATE INDEX auth_code_limits_expiry ON auth_code_limits (expires_at);
   ```

To offer the email pages, set `ChangeEmail: true` in `EmailCodes`. They work
at once with plain default views. To draw them in the app's layout, copy
`changeEmail` and `verifyEmailChange` from the recipe's
[views](../cmd/gantry/templates/emailcodes/pages.templ.tmpl) into
`app/auth/pages.templ`, and set `Views.ChangeEmail` and
`Views.VerifyEmailChange` in `auth.New` as the
[recipe does](../cmd/gantry/templates/emailcodes/auth.go.tmpl).

## Moving emails to identities

Apps made before v0.21.0 keep `email_address` and `password_digest` on `users`.
`Routes` refuses to start until a migration has moved them. Nobody has to sign in
again: users keep their ids, passwords and sessions, and their addresses count as
verified. With social sign-in only the addresses it had verified do, and the
others verify themselves with a code or a reset link.

The move takes two releases, so nobody is signed out while the first one
deploys. The first copies the emails and passwords and leaves the old columns,
which instances still on the old version go on using. Triggers copy what those
instances write, so someone who signs up, changes their address or resets their
password during the deploy isn't lost. An old instance doesn't see such changes
made on a new one, so send it no more requests once a new one takes them. To go
back to the old version, roll that migration back first: it returns every
address and password to `users`. The second release drops the old columns.

1. Run `bin/gantry g migration move_emails_to_identities`.
2. Replace the new file's contents. Without social sign-in, on SQLite use:

```sql
-- migrate:up
CREATE TABLE auth_identities (
  provider text NOT NULL,
  subject text NOT NULL,
  user_id bigint NOT NULL REFERENCES users (id) ON DELETE CASCADE,
  email_address text NOT NULL DEFAULT '',
  password_digest text NOT NULL DEFAULT '',
  verified_at bigint NOT NULL DEFAULT 0,
  PRIMARY KEY (provider, subject),
  UNIQUE (provider, user_id),
  CHECK (provider <> 'email' OR subject = email_address),
  CHECK (provider = 'email' OR password_digest = '')
);
INSERT INTO auth_identities (provider, subject, user_id, email_address, password_digest, verified_at)
SELECT 'email', email_address, id, email_address, COALESCE(password_digest, ''), unixepoch() FROM users
WHERE email_address <> 'no-email-' || id;
ALTER TABLE users ALTER COLUMN email_address DROP NOT NULL;
ALTER TABLE users ALTER COLUMN password_digest DROP NOT NULL;
CREATE TRIGGER users_email_added_by_old_version AFTER INSERT ON users WHEN NEW.email_address IS NOT NULL
BEGIN
  INSERT INTO auth_identities (provider, subject, user_id, email_address, password_digest, verified_at)
  VALUES ('email', NEW.email_address, NEW.id, NEW.email_address, COALESCE(NEW.password_digest, ''), unixepoch());
END;
CREATE TRIGGER users_email_changed_by_old_version AFTER UPDATE OF email_address, password_digest ON users WHEN NEW.email_address IS NOT NULL
BEGIN
  UPDATE auth_identities SET
    subject = CASE WHEN NEW.email_address IS NOT OLD.email_address THEN NEW.email_address ELSE subject END,
    email_address = CASE WHEN NEW.email_address IS NOT OLD.email_address THEN NEW.email_address ELSE email_address END,
    password_digest = CASE WHEN NEW.password_digest IS NOT OLD.password_digest THEN COALESCE(NEW.password_digest, '') ELSE password_digest END
  WHERE provider = 'email' AND user_id = NEW.id;
END;

-- migrate:down
DROP TRIGGER users_email_changed_by_old_version;
DROP TRIGGER users_email_added_by_old_version;
UPDATE users SET email_address = NULL;
UPDATE users SET
  email_address = COALESCE((SELECT i.email_address FROM auth_identities i WHERE i.provider = 'email' AND i.user_id = users.id), 'no-email-' || users.id),
  password_digest = COALESCE((SELECT i.password_digest FROM auth_identities i WHERE i.provider = 'email' AND i.user_id = users.id), '');
ALTER TABLE users ALTER COLUMN email_address SET NOT NULL;
ALTER TABLE users ALTER COLUMN password_digest SET NOT NULL;
DROP TABLE auth_identities;
```

   On Postgres use:

```sql
-- migrate:up
CREATE TABLE auth_identities (
  provider text NOT NULL,
  subject text NOT NULL,
  user_id bigint NOT NULL REFERENCES users (id) ON DELETE CASCADE,
  email_address text NOT NULL DEFAULT '',
  password_digest text NOT NULL DEFAULT '',
  verified_at bigint NOT NULL DEFAULT 0,
  PRIMARY KEY (provider, subject),
  UNIQUE (provider, user_id),
  CHECK (provider <> 'email' OR subject = email_address),
  CHECK (provider = 'email' OR password_digest = '')
);
INSERT INTO auth_identities (provider, subject, user_id, email_address, password_digest, verified_at)
SELECT 'email', email_address, id, email_address, COALESCE(password_digest, ''), EXTRACT(EPOCH FROM now())::bigint FROM users
WHERE email_address <> 'no-email-' || id;
ALTER TABLE users ALTER COLUMN email_address DROP NOT NULL;
ALTER TABLE users ALTER COLUMN password_digest DROP NOT NULL;
CREATE FUNCTION copy_email_of_old_version() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'INSERT' THEN
  INSERT INTO auth_identities (provider, subject, user_id, email_address, password_digest, verified_at)
  VALUES ('email', NEW.email_address, NEW.id, NEW.email_address, COALESCE(NEW.password_digest, ''), EXTRACT(EPOCH FROM now())::bigint);
  ELSE
  UPDATE auth_identities SET
    subject = CASE WHEN NEW.email_address IS DISTINCT FROM OLD.email_address THEN NEW.email_address ELSE subject END,
    email_address = CASE WHEN NEW.email_address IS DISTINCT FROM OLD.email_address THEN NEW.email_address ELSE email_address END,
    password_digest = CASE WHEN NEW.password_digest IS DISTINCT FROM OLD.password_digest THEN COALESCE(NEW.password_digest, '') ELSE password_digest END
  WHERE provider = 'email' AND user_id = NEW.id;
  END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER users_email_added_by_old_version AFTER INSERT ON users
FOR EACH ROW WHEN (NEW.email_address IS NOT NULL) EXECUTE FUNCTION copy_email_of_old_version();
CREATE TRIGGER users_email_changed_by_old_version AFTER UPDATE OF email_address, password_digest ON users
FOR EACH ROW WHEN (NEW.email_address IS NOT NULL) EXECUTE FUNCTION copy_email_of_old_version();

-- migrate:down
DROP TRIGGER users_email_changed_by_old_version ON users;
DROP TRIGGER users_email_added_by_old_version ON users;
DROP FUNCTION copy_email_of_old_version();
UPDATE users SET email_address = NULL;
UPDATE users SET
  email_address = COALESCE((SELECT i.email_address FROM auth_identities i WHERE i.provider = 'email' AND i.user_id = users.id), 'no-email-' || users.id),
  password_digest = COALESCE((SELECT i.password_digest FROM auth_identities i WHERE i.provider = 'email' AND i.user_id = users.id), '');
ALTER TABLE users ALTER COLUMN email_address SET NOT NULL;
ALTER TABLE users ALTER COLUMN password_digest SET NOT NULL;
DROP TABLE auth_identities;
```

   If the app has an `auth_identities` table already, from
   `g auth --social`, use this instead, and stop the app before it runs until
   the new version is up. It has no triggers, and the old version would take
   every address in the table as verified:

```sql
-- migrate:up
ALTER TABLE auth_identities RENAME TO old_auth_identities;
CREATE TABLE auth_identities (
  provider text NOT NULL,
  subject text NOT NULL,
  user_id bigint NOT NULL REFERENCES users (id) ON DELETE CASCADE,
  email_address text NOT NULL DEFAULT '',
  password_digest text NOT NULL DEFAULT '',
  verified_at bigint NOT NULL DEFAULT 0,
  PRIMARY KEY (provider, subject),
  UNIQUE (provider, user_id),
  CHECK (provider <> 'email' OR subject = email_address),
  CHECK (provider = 'email' OR password_digest = '')
);
INSERT INTO auth_identities (provider, subject, user_id, email_address, verified_at)
SELECT provider, subject, user_id, email_address, verified_at FROM old_auth_identities WHERE provider <> 'email';
INSERT INTO auth_identities (provider, subject, user_id, email_address, password_digest, verified_at)
SELECT 'email', u.email_address, u.id, u.email_address, COALESCE(u.password_digest, ''),
  COALESCE((SELECT o.verified_at FROM old_auth_identities o WHERE o.provider = 'email' AND o.user_id = u.id AND o.subject = u.email_address), 0)
FROM users u
WHERE u.email_address <> 'no-email-' || u.id;
DROP TABLE old_auth_identities;
ALTER TABLE users ALTER COLUMN email_address DROP NOT NULL;
ALTER TABLE users ALTER COLUMN password_digest DROP NOT NULL;

-- migrate:down
UPDATE users SET email_address = NULL;
UPDATE users SET
  email_address = COALESCE((SELECT i.email_address FROM auth_identities i WHERE i.provider = 'email' AND i.user_id = users.id), 'no-email-' || users.id),
  password_digest = COALESCE((SELECT i.password_digest FROM auth_identities i WHERE i.provider = 'email' AND i.user_id = users.id), '');
ALTER TABLE users ALTER COLUMN email_address SET NOT NULL;
ALTER TABLE users ALTER COLUMN password_digest SET NOT NULL;
DELETE FROM auth_identities WHERE provider = 'email' AND verified_at = 0;
ALTER TABLE auth_identities RENAME TO new_auth_identities;
CREATE TABLE auth_identities (
 provider text NOT NULL,
 subject text NOT NULL,
 user_id bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 email_address text NOT NULL DEFAULT '',
 verified_at bigint NOT NULL,
 PRIMARY KEY (provider, subject),
 UNIQUE (provider, user_id)
);
INSERT INTO auth_identities (provider, subject, user_id, email_address, verified_at)
SELECT provider, subject, user_id, email_address, verified_at FROM new_auth_identities;
DROP TABLE new_auth_identities;
```

3. Update the app's code:
   - Queries that read `users.email_address` join `auth_identities`, as
     [above](#users-identities-and-sessions).
   - Queries that write `email_address`, `password_digest` or `sessions` go.
     Call Auth instead.
   - `CreateUser` hooks insert the `users` row and return its id. `FirstUser`'s
     no longer gets the password digest.
   - `User.PasswordDigest` is gone. `ResetToken` takes a context and a user id.
   - `ConfirmEmailChange` takes the session instead of the user's id, and keeps
     it. Replace the `StartSession` after it with `RenewSession(w, r, session)`.
4. Run `bin/gantry exec sqlc generate`, the tests and `bin/gantry check --strict`,
   then deploy.
5. Once no instance runs the old version and you won't go back to it, drop the
   old columns in the next release. An index on `users.email_address` with
   another name needs that name here. On SQLite:

```sql
-- migrate:up
DROP TRIGGER IF EXISTS users_email_changed_by_old_version;
DROP TRIGGER IF EXISTS users_email_added_by_old_version;
DROP INDEX index_users_on_email_address;
ALTER TABLE users DROP COLUMN email_address;
ALTER TABLE users DROP COLUMN password_digest;

-- migrate:down
```

   On Postgres:

```sql
-- migrate:up
DROP TRIGGER IF EXISTS users_email_changed_by_old_version ON users;
DROP TRIGGER IF EXISTS users_email_added_by_old_version ON users;
DROP FUNCTION IF EXISTS copy_email_of_old_version();
DROP INDEX index_users_on_email_address;
ALTER TABLE users DROP COLUMN email_address;
ALTER TABLE users DROP COLUMN password_digest;

-- migrate:down
```

## Verification and Gantry Strict

Run `bin/gantry check --strict` and the app's tests. Exercise the browser flow,
resend, wrong/expired codes, signup, email changes and sign-out with a capturing
mail service.
Framework tests exercise both SQLite and PostgreSQL, including simultaneous
verification and failed attempts. Set `GANTRY_TEST_POSTGRES_URL` to a disposable
test server when running the framework suite; without it Postgres tests skip.

Strict does not currently prove correct custom OTP implementations. Matching
randomness or hashing calls would flag legitimate code while missing other
bypasses, so this feature relies on the shared implementation, generator,
integration tests and review instead of a speculative static rule. The same
holds for a hand-written email change or send limit.
