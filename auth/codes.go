package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	netmail "net/mail"
	"strings"
	"time"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/mail"
	"github.com/scttymn/gantry/token"
	"github.com/scttymn/gantry/web"
)

// EmailCodes selects passwordless login when set on Auth. Codes live in the
// app-owned auth_login_codes, auth_email_changes and auth_rate_limits tables
// (g auth --email-code). A code is six digits, good for ten minutes and five
// attempts. All instances must use the same database and key.
type EmailCodes struct {
	// Key is a random secret of at least 32 bytes, supplied from outside the
	// database (AUTH_CODE_KEY). Hashing a six-digit code without this secret
	// would let someone with the database try all million values offline.
	Key []byte
	// Signup permits creating users after they prove control of their email.
	// False accepts existing accounts only. Both modes send identical emails
	// to valid addresses, without looking up accounts on the request path.
	Signup bool
	// CreateUser inserts the user's row, with app-specific fields, within the
	// same transaction that consumes the code, and returns its id; auth adds
	// the email. Only called for a new, verified address when Signup is true.
	// It must use tx, not another connection. Returning an error rolls
	// everything back.
	CreateUser func(ctx context.Context, tx *db.Tx, email string) (int64, error)
	// ChangeEmail mounts the pages where a signed-in user moves their account
	// to another address, under Paths.Login + "/email", once that address
	// proves itself with a code. Leave it off when the app assigns addresses
	// (an allowed domain, an address billing relies on).
	// RequestEmailChange and ConfirmEmailChange work either way.
	ChangeEmail bool
	// DailyLimit caps the codes sent, for sign-in and email changes, in any
	// 24 hours across all instances. Zero means no app-wide cap; the
	// per-address, per-IP and per-user limits still apply.
	DailyLimit int
}

const (
	CodeValidity = 10 * time.Minute
	CodeAttempts = 5
	codeCookie   = "login_code"
	codeWindow   = 15 * time.Minute
)

var (
	ErrBadCode      = errors.New("auth: code is incorrect, expired or already used")
	ErrCodeEmail    = errors.New("auth: enter a valid email address")
	ErrCodeLimited  = errors.New("auth: too many requests; try again later")
	ErrCodeDelivery = errors.New("auth: couldn't send a code; try again later")
)

// ValidateEmailCodes checks the configuration, without querying the database.
// Routes calls it at startup when email-code mode is enabled. Direct API users
// can call it at startup too; RequestLoginCode and VerifyLoginCode also check it.
func (a *Auth) ValidateEmailCodes() error {
	if a.EmailCodes == nil {
		return errors.New("auth: email-code login is disabled")
	}
	if a.DB == nil || a.Mail == nil {
		return errors.New("auth: email codes need a database and mail sender")
	}
	if len(a.EmailCodes.Key) < 32 {
		return errors.New("auth: email codes need an external secret of at least 32 bytes")
	}
	if a.EmailCodes.DailyLimit < 0 {
		return errors.New("auth: email-code daily limit cannot be negative")
	}
	if _, err := netmail.ParseAddress(a.From); err != nil {
		return errors.New("auth: email codes need a valid From address")
	}
	switch sender := a.Mail.(type) {
	case *mail.Mailer:
		if !sender.Ready() {
			return errors.New("auth: configure the app mailer to deliver or capture email codes")
		}
	case mail.Log, *mail.Log:
		return errors.New("auth: mail.Log does not deliver login codes; configure a real sender or development mail capture")
	}
	return nil
}

func (a *Auth) codeDigest(purpose, value string) string {
	m := hmac.New(sha256.New, a.EmailCodes.Key)
	m.Write([]byte("gantry.auth." + purpose + "\x00" + value))
	return hex.EncodeToString(m.Sum(nil))
}

// RequestLoginCode emails a code and returns a random challenge to keep in the
// requesting browser (or mobile client). Keep this value out of URLs and logs.
// Each successful request replaces that email's previous challenge. A user is
// never created here. ip must come from the trusted request's client address.
// The provider call runs after commit, without holding a database connection.
func (a *Auth) RequestLoginCode(ctx context.Context, email, ip string) (string, error) {
	if err := a.ValidateEmailCodes(); err != nil {
		return "", err
	}
	email, err := codeAddress(email)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(ip) == "" {
		return "", errors.New("auth: login code requests need a client IP")
	}
	code, challenge, digest, err := newCode()
	if err != nil {
		return "", err
	}
	now := a.now()
	err = a.DB.Tx(ctx, func(tx *db.Tx) error {
		if err := a.throttle(ctx, tx, a.sendLimits(email, ip)...); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO auth_login_codes (challenge_digest, email_address, code_digest, expires_at, attempts)
VALUES ($1, $2, $3, $4, 0) ON CONFLICT (email_address) DO UPDATE SET
challenge_digest = excluded.challenge_digest, code_digest = excluded.code_digest, expires_at = excluded.expires_at, attempts = 0`,
			digest, email, a.codeDigest("login", digest+"\x00"+email+"\x00"+code), now.Add(CodeValidity).Unix())
		return err
	})
	if err != nil {
		return "", err
	}
	msg := mail.Message{From: a.From, To: email, Subject: "Your sign-in code",
		Text: "Your sign-in code is: " + code + "\n\nIt expires in 10 minutes and can be used only once.\nIf you didn't request this code, you can ignore this email.\n"}
	if err := a.deliverCode(ctx, msg, "auth_login_codes", digest); err != nil {
		return "", err
	}
	return challenge, nil
}

func codeAddress(email string) (string, error) {
	email = Normalize(email)
	address, err := netmail.ParseAddress(email)
	if err != nil || address.Address != email || len(email) > 254 || strings.ContainsAny(email, "\r\n") {
		return "", ErrCodeEmail
	}
	return email, nil
}

func newCode() (code, challenge, digest string, err error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", "", "", err
	}
	challenge, digest = token.New("")
	return fmt.Sprintf("%06d", n.Int64()), challenge, digest, nil
}

func (a *Auth) deliverCode(ctx context.Context, msg mail.Message, table, digest string) error {
	err := a.Mail.Send(ctx, msg)
	if err == nil {
		return nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, cleanupErr := a.DB.Write.ExecContext(cleanup, `DELETE FROM `+table+` WHERE challenge_digest = $1`, digest)
	if a.Log != nil {
		a.Log.Error("auth: code delivery failed", "table", table, "err", err, "cleanup_err", cleanupErr)
	}
	return ErrCodeDelivery
}

// VerifyLoginCode consumes a correct challenge/code exactly once and returns
// its user. Wrong guesses consume attempts, including simultaneous guesses.
// Verification, optional signup and consumption are one transaction. Browser
// routes then use StartSession; API controllers can issue their usual tokens.
func (a *Auth) VerifyLoginCode(ctx context.Context, challenge, code, ip string) (User, error) {
	if err := a.ValidateEmailCodes(); err != nil {
		return User{}, err
	}
	if strings.TrimSpace(ip) == "" {
		return User{}, errors.New("auth: login code verification needs a client IP")
	}
	var user User
	result := ErrBadCode
	now := a.now()
	err := a.DB.Tx(ctx, func(tx *db.Tx) error {
		if err := a.throttle(ctx, tx, quota{"verify-ip:" + ip, verifyPerIP}); err != nil {
			return err
		}
		digest := token.Digest(challenge)
		var email, expected string
		err := tx.QueryRowContext(ctx, `UPDATE auth_login_codes SET attempts = attempts + 1
WHERE challenge_digest = $1 AND expires_at > $2 AND attempts < $3
RETURNING email_address, code_digest`, digest, now.Unix(), CodeAttempts).Scan(&email, &expected)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		actual := a.codeDigest("login", digest+"\x00"+email+"\x00"+strings.TrimSpace(code))
		if !hmac.Equal([]byte(expected), []byte(actual)) {
			return nil
		}
		found, err := a.accountByEmail(ctx, tx, email)
		user = found.User
		if errors.Is(err, ErrNoUser) && a.EmailCodes.Signup {
			var insert func() (int64, error)
			if a.EmailCodes.CreateUser != nil {
				insert = func() (int64, error) { return a.EmailCodes.CreateUser(ctx, tx, email) }
			}
			user, err = a.newUser(ctx, tx, account{User: User{EmailAddress: email}, verifiedAt: now.Unix()}, insert)
			if errors.Is(err, ErrEmailTaken) {
				found, err = a.accountByEmail(ctx, tx, email)
				user = found.User
			}
		}
		if err != nil && !errors.Is(err, ErrNoUser) {
			return err
		}
		if _, deleteErr := tx.ExecContext(ctx, `DELETE FROM auth_login_codes WHERE challenge_digest = $1`, digest); deleteErr != nil {
			return deleteErr
		}
		if err == nil {
			if user, err = a.proveEmail(ctx, tx, user.ID); err != nil {
				return err
			}
			result = nil
		}
		return nil
	})
	if err != nil {
		return User{}, err
	}
	if result != nil {
		return User{}, result
	}
	return user, nil
}

// PruneLoginCodes removes expired login and email-change challenges and
// rate limits. Schedule it as a maintenance job, e.g. hourly. It never
// removes unexpired attempts.
func (a *Auth) PruneLoginCodes(ctx context.Context) error {
	return a.DB.Tx(ctx, func(tx *db.Tx) error {
		for _, table := range []struct{ name, key string }{{"auth_rate_limits", "bucket"}, {"auth_login_codes", "challenge_digest"}, {"auth_email_changes", "user_id"}} {
			query := `DELETE FROM ` + table.name + ` WHERE expires_at <= $1`
			if a.DB.Engine == db.Postgres {
				query = `DELETE FROM ` + table.name + ` WHERE ` + table.key + ` IN (SELECT ` + table.key + ` FROM ` + table.name + ` WHERE expires_at <= $1 FOR UPDATE SKIP LOCKED)`
			}
			if _, err := tx.ExecContext(ctx, query, a.now().Unix()); err != nil {
				return err
			}
		}
		return nil
	})
}

func (a *Auth) requestCodePage(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	return a.views().RequestCode(w, r, a.page(w, r))
}

func (a *Auth) sendCode(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	email := Normalize(r.PostFormValue("email_address"))
	if a.Attempt != nil && !a.Attempt(r) {
		a.flash().Redirect(w, r, a.paths().Login, "alert", msgTooMany)
		return nil
	}
	challenge, err := a.RequestLoginCode(r.Context(), email, web.ClientIP(r))
	if err != nil {
		msg := "We couldn't send a code. Please try again later."
		switch {
		case errors.Is(err, ErrCodeEmail):
			msg = "Enter a valid email address."
		case errors.Is(err, ErrCodeLimited):
			msg = "Too many code requests. Please try again " + later(err) + "."
		default:
			if a.Log != nil {
				a.Log.Error("auth: requesting login code", "err", err)
			}
		}
		to := a.paths().Login
		if _, pending, ok := a.pendingCode(r, codeCookie); ok && pending == email && !errors.Is(err, ErrCodeDelivery) {
			to += "/verify"
		}
		if errors.Is(err, ErrCodeDelivery) {
			web.ClearCookie(w, codeCookie)
		}
		a.flash().Redirect(w, r, to, "alert", msg)
		return nil
	}
	web.SetCookie(w, r, codeCookie, a.Signer.Sign(codeCookie, challenge+"|"+email), CodeValidity)
	http.Redirect(w, r, a.paths().Login+"/verify", http.StatusSeeOther)
	return nil
}

func (a *Auth) pendingCode(r *http.Request, cookie string) (challenge, email string, ok bool) {
	value, valid := web.SignedCookie(r, a.Signer, cookie)
	if !valid {
		return "", "", false
	}
	challenge, email, ok = strings.Cut(value, "|")
	return challenge, email, ok && challenge != "" && email != ""
}

func (a *Auth) verifyCodePage(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	_, email, ok := a.pendingCode(r, codeCookie)
	if !ok {
		http.Redirect(w, r, a.paths().Login, http.StatusSeeOther)
		return nil
	}
	p := a.page(w, r)
	p.EmailAddress = email
	return a.views().VerifyCode(w, r, p)
}

func (a *Auth) confirmCode(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	challenge, email, ok := a.pendingCode(r, codeCookie)
	if !ok {
		http.Redirect(w, r, a.paths().Login, http.StatusSeeOther)
		return nil
	}
	if a.Attempt != nil && !a.Attempt(r) {
		a.flash().Redirect(w, r, a.paths().Login+"/verify", "alert", msgTooMany)
		return nil
	}
	u, err := a.VerifyLoginCode(r.Context(), challenge, r.PostFormValue("code"), web.ClientIP(r))
	if err != nil {
		msg := "That code is incorrect, expired, or already used."
		if errors.Is(err, ErrBadCode) && a.Failed != nil {
			a.Failed(r, email)
		}
		if errors.Is(err, ErrCodeLimited) {
			msg = "Too many attempts. Please try again " + later(err) + "."
		}
		if !errors.Is(err, ErrBadCode) && !errors.Is(err, ErrCodeLimited) {
			return err
		}
		a.flash().Redirect(w, r, a.paths().Login+"/verify", "alert", msg)
		return nil
	}
	if _, err := a.StartSession(w, r, u); errors.Is(err, ErrSignInChanged) {
		web.ClearCookie(w, codeCookie)
		a.flash().Redirect(w, r, a.paths().Login, "alert", "Please sign in again.")
		return nil
	} else if err != nil {
		return err
	}
	web.ClearCookie(w, codeCookie)
	a.afterLogin(w, r, http.StatusSeeOther)
	return nil
}
