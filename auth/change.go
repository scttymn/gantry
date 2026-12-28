package auth

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/mail"
	"github.com/scttymn/gantry/token"
	"github.com/scttymn/gantry/web"
)

const (
	changeCookie = "email_change"
	recentSignIn = 10 * time.Minute
)

var (
	// ErrEmailTaken is a confirmed address another account has. Only
	// someone who received the address's code is told.
	ErrEmailTaken = errors.New("auth: that email address belongs to another account")
	// ErrEmailUnchanged is a change to the address the account has already.
	ErrEmailUnchanged = errors.New("auth: that is the account's email address already")
)

func (a *Auth) recent(signedIn time.Time) bool { return a.now().Sub(signedIn) <= recentSignIn }

// RequestEmailChange emails a code to the address a user wants instead and
// returns a challenge for the requesting client to keep, as
// RequestLoginCode does; the address changes only at ConfirmEmailChange.
// It never says whether another account has the address: only someone who
// reads its email can find out. A new request replaces the user's pending
// one. Codes to an address are limited together with its login codes, and
// a user may ask for five changes in 15 minutes. Ask for a recent sign-in
// before calling it, as Routes does (ten minutes): otherwise a stolen
// session could move the account to an address the thief reads.
func (a *Auth) RequestEmailChange(ctx context.Context, userID int64, email, ip string) (string, error) {
	if err := a.ValidateEmailCodes(); err != nil {
		return "", err
	}
	email, err := codeAddress(email)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(ip) == "" {
		return "", errors.New("auth: email change requests need a client IP")
	}
	code, challenge, digest, err := newCode()
	if err != nil {
		return "", err
	}
	now := a.now()
	err = a.DB.Tx(ctx, func(tx *db.Tx) error {
		u, err := a.accountByID(ctx, tx, userID)
		if err != nil {
			return err
		}
		if u.EmailAddress == email {
			return ErrEmailUnchanged
		}
		if err := a.throttle(ctx, tx, a.sendLimits(email, ip, quota{"change-user:" + strconv.FormatInt(userID, 10), changePerUser})...); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO auth_email_changes (user_id, challenge_digest, email_address, code_digest, expires_at, attempts)
VALUES ($1, $2, $3, $4, $5, 0) ON CONFLICT (user_id) DO UPDATE SET
challenge_digest = excluded.challenge_digest, email_address = excluded.email_address, code_digest = excluded.code_digest, expires_at = excluded.expires_at, attempts = 0`,
			userID, digest, email, a.changeDigest(digest, userID, email, code), now.Add(CodeValidity).Unix())
		return err
	})
	if err != nil {
		return "", err
	}
	msg := mail.Message{From: a.From, To: email, Subject: "Confirm your new email address",
		Text: "Your code to confirm this email address is: " + code + "\n\nIt expires in 10 minutes and can be used only once.\nIf you didn't ask to use this address, you can ignore this email.\n"}
	if err := a.deliverCode(ctx, msg, "auth_email_changes", digest); err != nil {
		return "", err
	}
	return challenge, nil
}

func (a *Auth) changeDigest(challengeDigest string, userID int64, email, code string) string {
	return a.codeDigest("email-change", challengeDigest+"\x00"+strconv.FormatInt(userID, 10)+"\x00"+email+"\x00"+code)
}

// ConfirmEmailChange consumes a correct challenge and code exactly once and
// makes their address the one the session's user signs in with. The
// challenge works only for the user who asked, and wrong guesses use up its
// attempts, as VerifyLoginCode's do. ErrEmailTaken: another account has the
// address by now (the code is used up). ErrNoSession: s ended meanwhile, and
// nothing changed. The change ends the user's other
// sessions and keeps s; call RenewSession after it, so a copy of its old
// cookie stops working too. With only a UserID in s, for an app that signs
// in with tokens of its own, it ends them all. The old address is then told
// of the change, without the new one, after ConfirmEmailChange returns once
// Routes has run (Wait waits for it), or before it returns otherwise. A
// failure to send it is logged.
func (a *Auth) ConfirmEmailChange(ctx context.Context, s Session, challenge, code, ip string) (User, error) {
	if err := a.ValidateEmailCodes(); err != nil {
		return User{}, err
	}
	if strings.TrimSpace(ip) == "" {
		return User{}, errors.New("auth: email change verification needs a client IP")
	}
	userID := s.UserID
	var previous string
	user, result := User{ID: userID}, ErrBadCode
	now := a.now()
	err := a.DB.Tx(ctx, func(tx *db.Tx) error {
		if err := a.throttle(ctx, tx, quota{"verify-ip:" + ip, verifyPerIP}); err != nil {
			return err
		}
		digest := token.Digest(challenge)
		var email, expected string
		err := tx.QueryRowContext(ctx, `UPDATE auth_email_changes SET attempts = attempts + 1
WHERE user_id = $1 AND challenge_digest = $2 AND expires_at > $3 AND attempts < $4
RETURNING email_address, code_digest`, userID, digest, now.Unix(), CodeAttempts).Scan(&email, &expected)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !hmac.Equal([]byte(expected), []byte(a.changeDigest(digest, userID, email, strings.TrimSpace(code)))) {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM auth_email_changes WHERE user_id = $1`, userID); err != nil {
			return err
		}
		old, err := a.accountByID(ctx, tx, userID)
		if err != nil {
			return err
		}
		if old.EmailAddress == email {
			result = ErrEmailUnchanged
			return nil
		}
		err = savepointUndoingTakenEmail(ctx, tx, func() error { return moveEmail(ctx, tx, userID, email, now.Unix()) })
		if errors.Is(err, ErrEmailTaken) {
			result = ErrEmailTaken
			return nil
		}
		if err != nil {
			return err
		}
		if s.ID != 0 {
			if _, err := a.lockSession(ctx, tx, s); err != nil {
				return err
			}
		}
		if err := a.endOthers(ctx, tx, s); err != nil {
			return err
		}
		user.EmailAddress = email
		previous, result = old.EmailAddress, nil
		return nil
	})
	if err != nil {
		return User{}, err
	}
	if result != nil {
		return User{}, result
	}
	if previous == "" {
		return user, nil
	}
	a.tell(ctx, mail.Message{From: a.From, To: previous, Subject: "Your email address was changed",
		Text: "The email address you sign in with was changed, and your account was signed out everywhere else.\n\nIf you didn't make this change, contact support right away: someone else may have taken over your account.\n"})
	return user, nil
}

func (a *Auth) tell(ctx context.Context, msg mail.Message) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	send := func() {
		defer cancel()
		defer func() {
			if p := recover(); p != nil {
				a.logger().Error("auth: email change notice panicked", "panic", p)
			}
		}()
		if err := a.Mail.Send(ctx, msg); err != nil {
			a.logger().Error("auth: email change notice", "err", err)
		}
	}
	if a.inFlight == nil || !a.inFlight.start() {
		send()
		return
	}
	go func() {
		defer a.inFlight.done()
		send()
	}()
}

func (a *Auth) changePath() string { return a.paths().Login + "/email" }

func (a *Auth) changer(w http.ResponseWriter, r *http.Request, recent bool) (User, Session, bool) {
	u, s, ok := a.sessionOf(r)
	if ok && (!recent || a.recent(s.CreatedAt)) {
		return u, s, true
	}
	a.signInAgain(w, r, a.changePath(), "Sign in again to change your email address.", ok)
	return User{}, Session{}, false
}

func (a *Auth) changeEmailPage(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	u, _, ok := a.changer(w, r, true)
	if !ok {
		return nil
	}
	p := a.page(w, r)
	p.EmailAddress = u.EmailAddress
	return a.views().ChangeEmail(w, r, p)
}

func (a *Auth) requestChange(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	u, _, ok := a.changer(w, r, true)
	if !ok {
		return nil
	}
	to := a.changePath()
	if a.Attempt != nil && !a.Attempt(r) {
		a.flash().Redirect(w, r, to, "alert", msgTooMany)
		return nil
	}
	email := Normalize(r.PostFormValue("email_address"))
	challenge, err := a.RequestEmailChange(r.Context(), u.ID, email, web.ClientIP(r))
	if err != nil {
		msg := "We couldn't send a code. Please try again later."
		switch {
		case errors.Is(err, ErrCodeEmail):
			msg = "Enter a valid email address."
		case errors.Is(err, ErrEmailUnchanged):
			msg = "That's your email address already."
		case errors.Is(err, ErrCodeLimited):
			msg = "Too many code requests. Please try again " + later(err) + "."
		case errors.Is(err, ErrCodeDelivery):
		default:
			a.logger().Error("auth: requesting an email change", "err", err)
		}
		if _, pending, ok := a.pendingCode(r, changeCookie); ok && pending == email && !errors.Is(err, ErrCodeDelivery) {
			to += "/verify"
		}
		if errors.Is(err, ErrCodeDelivery) {
			web.ClearCookie(w, changeCookie)
		}
		a.flash().Redirect(w, r, to, "alert", msg)
		return nil
	}
	web.SetCookie(w, r, changeCookie, a.Signer.Sign(changeCookie, challenge+"|"+email), CodeValidity)
	http.Redirect(w, r, to+"/verify", http.StatusSeeOther)
	return nil
}

func (a *Auth) verifyChangePage(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	if _, _, ok := a.changer(w, r, false); !ok {
		return nil
	}
	_, email, ok := a.pendingCode(r, changeCookie)
	if !ok {
		http.Redirect(w, r, a.changePath(), http.StatusSeeOther)
		return nil
	}
	p := a.page(w, r)
	p.EmailAddress = email
	return a.views().VerifyEmailChange(w, r, p)
}

func (a *Auth) changeSignedOut(w http.ResponseWriter, r *http.Request) error {
	web.ClearCookie(w, changeCookie)
	http.Redirect(w, r, a.paths().Login, http.StatusSeeOther)
	return nil
}

func (a *Auth) confirmChange(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	_, s, ok := a.changer(w, r, false)
	if !ok {
		return nil
	}
	challenge, pending, ok := a.pendingCode(r, changeCookie)
	if !ok {
		http.Redirect(w, r, a.changePath(), http.StatusSeeOther)
		return nil
	}
	verify := a.changePath() + "/verify"
	if a.Attempt != nil && !a.Attempt(r) {
		a.flash().Redirect(w, r, verify, "alert", msgTooMany)
		return nil
	}
	changed, err := a.ConfirmEmailChange(r.Context(), s, challenge, r.PostFormValue("code"), web.ClientIP(r))
	switch {
	case err == nil:
	case errors.Is(err, ErrBadCode):
		if a.Failed != nil {
			a.Failed(r, pending)
		}
		a.flash().Redirect(w, r, verify, "alert", "That code is incorrect, expired, or already used.")
		return nil
	case errors.Is(err, ErrCodeLimited):
		a.flash().Redirect(w, r, verify, "alert", "Too many attempts. Please try again "+later(err)+".")
		return nil
	case errors.Is(err, ErrEmailTaken), errors.Is(err, ErrEmailUnchanged):
		msg := "That email address belongs to another account."
		if errors.Is(err, ErrEmailUnchanged) {
			msg = "That's your email address already."
		}
		web.ClearCookie(w, changeCookie)
		a.flash().Redirect(w, r, a.changePath(), "alert", msg)
		return nil
	case errors.Is(err, ErrNoSession):
		return a.changeSignedOut(w, r)
	default:
		return err
	}
	if err := a.RenewSession(w, r, s); errors.Is(err, ErrNoSession) {
		return a.changeSignedOut(w, r)
	} else if err != nil {
		return err
	}
	web.ClearCookie(w, changeCookie)
	a.flash().Redirect(w, r, a.changePath(), "notice", "Your email address is now "+changed.EmailAddress+".")
	return nil
}
