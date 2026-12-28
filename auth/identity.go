package auth

import (
	"context"
	"database/sql"
	"errors"

	"golang.org/x/crypto/bcrypt"

	"github.com/scttymn/gantry/db"
)

// ErrNoUser is an email or id with no user behind it.
var ErrNoUser = errors.New("auth: no such user")

type account struct {
	User
	passwordDigest string
	verifiedAt     int64
}

const selectAccount = `SELECT u.id, COALESCE(i.email_address, ''), COALESCE(i.password_digest, ''), COALESCE(i.verified_at, 0)
FROM users u LEFT JOIN auth_identities i ON i.user_id = u.id AND i.provider = 'email' WHERE `

func scanAccount(row *sql.Row) (account, error) {
	var u account
	err := row.Scan(&u.ID, &u.EmailAddress, &u.passwordDigest, &u.verifiedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return account{}, ErrNoUser
	}
	return u, err
}

func (a *Auth) accountByID(ctx context.Context, q db.Querier, id int64) (account, error) {
	return scanAccount(q.QueryRowContext(ctx, selectAccount+`u.id = $1`, id))
}

func (a *Auth) accountByEmail(ctx context.Context, q db.Querier, email string) (account, error) {
	return scanAccount(q.QueryRowContext(ctx, selectAccount+`i.subject = $1`, email))
}

// FindByEmail is the user whose email identity this is.
func (a *Auth) FindByEmail(ctx context.Context, email string) (User, error) {
	u, err := a.accountByEmail(ctx, a.DB.Read, Normalize(email))
	return u.User, err
}

// Find is the user with this id. Their EmailAddress is empty when they have
// no email identity.
func (a *Auth) Find(ctx context.Context, id int64) (User, error) {
	u, err := a.accountByID(ctx, a.DB.Read, id)
	return u.User, err
}

// Authenticate is the user with this email and password.
func (a *Auth) Authenticate(ctx context.Context, email, password string) (User, bool) {
	u, err := a.accountByEmail(ctx, a.DB.Read, Normalize(email))
	if err != nil || u.passwordDigest == "" {
		_ = bcrypt.CompareHashAndPassword(dummy(), []byte(password))
		return User{}, false
	}
	if bcrypt.CompareHashAndPassword([]byte(u.passwordDigest), []byte(password)) != nil {
		return User{}, false
	}
	return u.User, true
}

// CreateUser adds a user who signs in with this email and password (the
// rules aren't checked: that's the caller's form). ErrEmailTaken: another
// user signs in with the address. An app whose users need more than the
// framework's columns inserts its own row and calls AddEmail.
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
	var u User
	err = a.DB.Tx(ctx, func(tx *db.Tx) error {
		if finishSetup {
			if _, _, err := a.setupLock(ctx, tx); err != nil {
				return err
			}
		}
		if u, err = a.newUser(ctx, tx, account{User: User{EmailAddress: Normalize(email)}, passwordDigest: digest}, nil); err != nil {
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
	if err != nil {
		return User{}, err
	}
	return u, nil
}

func (a *Auth) newUser(ctx context.Context, tx *db.Tx, u account, insert func() (int64, error)) (User, error) {
	if insert == nil {
		insert = func() (id int64, err error) {
			err = tx.QueryRowContext(ctx, `INSERT INTO users (created_at, updated_at) VALUES ($1, $1) RETURNING id`, a.now()).Scan(&id)
			return id, err
		}
	}
	err := savepointUndoingTakenEmail(ctx, tx, func() (err error) {
		if u.ID, err = insert(); err != nil {
			return err
		}
		if u.ID == 0 {
			return errors.New("auth: CreateUser must return the id of the user it inserted")
		}
		return addEmail(ctx, tx, u)
	})
	if err != nil {
		return User{}, err
	}
	return u.User, nil
}

func savepointUndoingTakenEmail(ctx context.Context, tx *db.Tx, f func() error) error {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT auth_identity`); err != nil {
		return err
	}
	result := f()
	if result != nil && !errors.Is(result, ErrEmailTaken) {
		return result
	}
	if result != nil {
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT auth_identity`); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT auth_identity`); err != nil {
		return err
	}
	return result
}

func addEmail(ctx context.Context, tx *db.Tx, u account) error {
	added, err := tx.ExecContext(ctx, `INSERT INTO auth_identities (provider, subject, user_id, email_address, password_digest, verified_at)
VALUES ('email', $1, $2, $1, $3, $4) ON CONFLICT DO NOTHING`, u.EmailAddress, u.ID, u.passwordDigest, u.verifiedAt)
	if err != nil {
		return err
	}
	if n, err := added.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrEmailTaken
	}
	return nil
}

// AddEmail gives a user the app inserted in tx an email to sign in with,
// and a password when passwordDigest (Hash) isn't empty. The address counts
// as unproved until a code sent there comes back. ErrEmailTaken: another
// user has the address, or this one has an email identity already.
func (a *Auth) AddEmail(ctx context.Context, tx *db.Tx, userID int64, email, passwordDigest string) error {
	return addEmail(ctx, tx, account{User: User{ID: userID, EmailAddress: Normalize(email)}, passwordDigest: passwordDigest})
}

// SetEmail changes the address a user signs in with on an administrator's
// word, with no code sent: the new address counts as unproved. Their
// password and sessions stay. ErrEmailTaken: another user has the address.
// A user's own change goes through RequestEmailChange.
func (a *Auth) SetEmail(ctx context.Context, userID int64, email string) error {
	email = Normalize(email)
	return a.DB.Tx(ctx, func(tx *db.Tx) error {
		u, err := a.accountByID(ctx, tx, userID)
		if err != nil || u.EmailAddress == email {
			return err
		}
		return moveEmail(ctx, tx, userID, email, 0)
	})
}

func moveEmail(ctx context.Context, tx *db.Tx, userID int64, email string, verifiedAt int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO auth_identities (provider, subject, user_id, email_address, verified_at)
VALUES ('email', $1, $2, $1, $3) ON CONFLICT (provider, user_id) DO UPDATE SET
subject = excluded.subject, email_address = excluded.email_address, verified_at = excluded.verified_at`, email, userID, verifiedAt)
	if err != nil && db.IsUnique(err) {
		return ErrEmailTaken
	}
	return err
}

func (a *Auth) proveEmail(ctx context.Context, tx *db.Tx, userID int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE auth_identities SET verified_at = $1 WHERE provider = 'email' AND user_id = $2`, a.now().Unix(), userID)
	return err
}

// SetPassword saves a new password on the user's email identity and ends
// every session the user had, so a reset locks out whoever else was signed
// in. ErrNoUser: there's no such user, or no email to go with a password.
func (a *Auth) SetPassword(ctx context.Context, userID int64, password string) error {
	digest, err := Hash(password)
	if err != nil {
		return err
	}
	return a.DB.Tx(ctx, func(tx *db.Tx) error {
		set, err := tx.ExecContext(ctx, `UPDATE auth_identities SET password_digest = $1 WHERE provider = 'email' AND user_id = $2`, digest, userID)
		if err != nil {
			return err
		}
		if n, err := set.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrNoUser
		}
		return a.endOthers(ctx, tx, Session{UserID: userID})
	})
}
