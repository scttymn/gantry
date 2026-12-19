package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/scttymn/gantry/db"
)

// Rate is how often one key may be counted: at most Max times in any
// Window, and never sooner than Cooldown after the last time. Windows slide:
// a count leaves when its Window has passed, not at a fixed boundary. Time
// is kept in whole seconds, and a long Window's counts in sixtieths of it,
// each counted until its sixtieth ends, so a refusal may last that much
// longer, never shorter.
type Rate struct {
	Max      int
	Window   time.Duration
	Cooldown time.Duration
}

// Limited is a request a Rate refused. errors.Is(err, ErrCodeLimited)
// holds for it, and a web handler that returns it answers 429 with a
// Retry-After header.
type Limited struct{ wait time.Duration }

func (l *Limited) Error() string { return ErrCodeLimited.Error() }

// Is makes a Limited match ErrCodeLimited.
func (l *Limited) Is(target error) bool { return target == ErrCodeLimited }

// RetryAfter is how long until the same request would be counted.
func (l *Limited) RetryAfter() time.Duration { return l.wait }

// HTTPStatus is 429 Too Many Requests.
func (l *Limited) HTTPStatus() int { return http.StatusTooManyRequests }

var (
	sendPerIP     = Rate{Max: 20, Window: codeWindow}
	sendPerEmail  = Rate{Max: 3, Window: codeWindow, Cooldown: time.Minute}
	verifyPerIP   = Rate{Max: 50, Window: codeWindow}
	changePerUser = Rate{Max: 5, Window: codeWindow}
)

// Throttle counts one request under key against rate, or refuses it with a
// *Limited and counts nothing. It runs in tx, so the count commits with the
// work it allowed, and it holds key's row until tx ends, so instances
// sharing the database count each request once. Count one kind of request
// per key ("invite:" plus the user's id), always at the same Rate. Keys are
// kept as digests keyed by EmailCodes.Key, in the email-code migration's
// auth_rate_limits table; PruneLoginCodes removes them once they expire.
// The app's keys never share a count with the limits Auth keeps on login
// and email-change codes.
func (a *Auth) Throttle(ctx context.Context, tx *db.Tx, key string, rate Rate) error {
	if a.EmailCodes == nil || len(a.EmailCodes.Key) < 32 {
		return errors.New("auth: Throttle needs EmailCodes, for its key and the auth_rate_limits table")
	}
	return a.count(ctx, tx, a.codeDigest("app-limit", key), rate)
}

func (a *Auth) count(ctx context.Context, tx *db.Tx, bucket string, rate Rate) error {
	if rate.Max < 1 || rate.Window < time.Second || rate.Cooldown < 0 {
		return fmt.Errorf("auth: %+v: a Rate needs a Max of at least 1 and a Window of at least a second", rate)
	}
	now := a.now().Unix()
	row := tx.QueryRowContext(ctx, `INSERT INTO auth_rate_limits (bucket, hits, last_at, expires_at) VALUES ($1, '', 0, 0)
ON CONFLICT (bucket) DO UPDATE SET expires_at = auth_rate_limits.expires_at
RETURNING hits, last_at`, bucket)
	log, last, err := scanHits(row)
	if err != nil {
		return err
	}
	log, wait := rate.take(log, last, now)
	if wait > 0 {
		return &Limited{wait: time.Duration(wait) * time.Second}
	}
	expires := max(log[len(log)-1].at+seconds(rate.Window), now+seconds(rate.Cooldown))
	_, err = tx.ExecContext(ctx, `UPDATE auth_rate_limits SET hits = $2, last_at = $3, expires_at = $4 WHERE bucket = $1`, bucket, log.String(), now, expires)
	return err
}

func later(err error) string {
	var refused *Limited
	if !errors.As(err, &refused) {
		return "later"
	}
	n, unit, one := int((refused.wait+time.Second-1)/time.Second), "seconds", "in a second"
	switch {
	case refused.wait >= time.Hour:
		n, unit, one = int((refused.wait+time.Hour-1)/time.Hour), "hours", "in an hour"
	case refused.wait >= time.Minute:
		n, unit, one = int((refused.wait+time.Minute-1)/time.Minute), "minutes", "in a minute"
	}
	if n == 1 {
		return one
	}
	return fmt.Sprintf("in %d %s", n, unit)
}

type quota struct {
	key  string
	rate Rate
}

func (a *Auth) peek(ctx context.Context, tx *db.Tx, bucket string, rate Rate) error {
	log, last, err := scanHits(tx.QueryRowContext(ctx, `SELECT hits, last_at FROM auth_rate_limits WHERE bucket = $1`, bucket))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, wait := rate.take(log, last, a.now().Unix()); wait > 0 {
		return &Limited{wait: time.Duration(wait) * time.Second}
	}
	return nil
}

func scanHits(row *sql.Row) (hits, int64, error) {
	var stored string
	var last int64
	if err := row.Scan(&stored, &last); err != nil {
		return nil, 0, err
	}
	log, err := parseHits(stored)
	return log, last, err
}

func (a *Auth) throttle(ctx context.Context, tx *db.Tx, quotas ...quota) error {
	var wait time.Duration
	for _, q := range quotas {
		check := a.count
		if wait > 0 {
			check = a.peek
		}
		err := check(ctx, tx, a.codeDigest("limit", q.key), q.rate)
		var refused *Limited
		if errors.As(err, &refused) {
			wait = max(wait, refused.wait)
			continue
		}
		if err != nil {
			return err
		}
	}
	if wait > 0 {
		return &Limited{wait: wait}
	}
	return nil
}

func (a *Auth) sendLimits(email, ip string, more ...quota) []quota {
	quotas := append([]quota{{"send-ip:" + ip, sendPerIP}, {"send-email:" + email, sendPerEmail}}, more...)
	if a.EmailCodes.DailyLimit > 0 {
		quotas = append(quotas, quota{"daily", Rate{Max: a.EmailCodes.DailyLimit, Window: 24 * time.Hour}})
	}
	return quotas
}

type hit struct {
	at int64
	n  int
}

type hits []hit

func seconds(d time.Duration) int64 { return int64((d + time.Second - 1) / time.Second) }

func (r Rate) take(log hits, last, now int64) (hits, int64) {
	window, cooldown := seconds(r.Window), seconds(r.Cooldown)
	for len(log) > 0 && log[0].at+window <= now {
		log = log[1:]
	}
	var wait int64
	if cooldown > 0 && last+cooldown > now {
		wait = last + cooldown - now
	}
	count := 0
	for _, h := range log {
		count += h.n
	}
	for _, h := range log {
		if count < r.Max {
			break
		}
		count -= h.n
		wait = max(wait, h.at+window-now)
	}
	if wait > 0 {
		return log, wait
	}
	step := max(1, window/60)
	at := (now + step - 1) / step * step
	if n := len(log); n > 0 && log[n-1].at >= at {
		log[n-1].n++
	} else {
		log = append(log, hit{at: at, n: 1})
	}
	return log, 0
}

func parseHits(s string) (hits, error) {
	var log hits
	for _, field := range strings.Fields(s) {
		at, n, ok := strings.Cut(field, ":")
		h := hit{}
		var err1, err2 error
		h.at, err1 = strconv.ParseInt(at, 10, 64)
		h.n, err2 = strconv.Atoi(n)
		if !ok || err1 != nil || err2 != nil || h.n < 1 || (len(log) > 0 && h.at <= log[len(log)-1].at) {
			return nil, fmt.Errorf("auth: a rate limit's stored hits are malformed: %q", s)
		}
		log = append(log, h)
	}
	return log, nil
}

func (log hits) String() string {
	var b strings.Builder
	for i, h := range log {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(strconv.FormatInt(h.at, 10))
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(h.n))
	}
	return b.String()
}
