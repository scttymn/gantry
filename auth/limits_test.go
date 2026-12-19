package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/web"
)

func TestRateSlides(t *testing.T) {
	const t0 = 1_800_000_000
	minute := int64(60)
	rate := Rate{Max: 3, Window: 15 * time.Minute}
	var log hits
	take := func(at int64) int64 {
		t.Helper()
		var wait int64
		log, wait = rate.take(log, 0, at)
		return wait
	}
	for _, at := range []int64{t0, t0 + minute, t0 + 2*minute} {
		if wait := take(at); wait != 0 {
			t.Fatalf("at +%ds: refused for %ds", at-t0, wait)
		}
	}
	if wait := take(t0 + 3*minute); wait != 12*minute {
		t.Fatalf("a fourth in the window: wait %ds, want 12 minutes", wait)
	}
	if wait := take(t0 + 3*minute); wait != 12*minute {
		t.Fatalf("a refusal was counted: wait %ds", wait)
	}
	if wait := take(t0 + 15*minute); wait != 0 {
		t.Fatalf("the first left the window, yet refused for %ds", wait)
	}
	if wait := take(t0 + 15*minute + 1); wait != minute-1 {
		t.Fatalf("three in the last 15 minutes: wait %ds, want %ds", wait, minute-1)
	}
}

func TestRateCooldown(t *testing.T) {
	const t0 = 1_800_000_000
	rate := Rate{Max: 10, Window: 15 * time.Minute, Cooldown: 30 * time.Second}
	log, wait := rate.take(nil, 0, t0)
	if wait != 0 {
		t.Fatal("the first was refused")
	}
	if _, wait = rate.take(log, t0, t0+10); wait != 20 {
		t.Fatalf("within the cooldown: wait %ds, want 20", wait)
	}
	if _, wait = rate.take(log, t0, t0+30); wait != 0 {
		t.Fatalf("after the cooldown: wait %ds", wait)
	}
	if _, wait = (Rate{Max: 10, Window: time.Hour}).take(log, t0+600, t0); wait != 0 {
		t.Fatalf("no cooldown, and another instance's clock ahead: wait %ds", wait)
	}
	full := hits{{at: t0, n: 10}}
	for _, c := range []struct{ last, now, want int64 }{{t0 + 850, t0 + 860, 40}, {t0 + 879, t0 + 880, 29}} {
		if _, wait = rate.take(full, c.last, c.now); wait != c.want {
			t.Fatalf("the window and the cooldown both refuse at +%ds: wait %ds, want the longer, %ds", c.now-t0, wait, c.want)
		}
	}
}

func TestRateLogStaysSmall(t *testing.T) {
	const t0 = 1_800_000_000
	rate := Rate{Max: 1_000_000, Window: 24 * time.Hour}
	var log hits
	for i := range int64(5000) {
		var wait int64
		if log, wait = rate.take(log, 0, t0+i*37); wait != 0 {
			t.Fatalf("refused under the cap at %d", i)
		}
		if len(log) > 62 {
			t.Fatalf("%d entries after %d requests", len(log), i+1)
		}
	}
	step := int64(24 * 60 * 60 / 60)
	last, count, exact := int64(t0+4999*37), 0, 0
	for _, h := range log {
		count += h.n
		if h.at%step != 0 {
			t.Fatalf("a day's counts aren't kept in sixtieths of it: %d", h.at)
		}
	}
	for i := range int64(5000) {
		if t0+i*37 > last-24*60*60 {
			exact++
		}
	}
	if count < exact || count > exact+int(step/37)+1 {
		t.Fatalf("%d counted in the last day; %d were made", count, exact)
	}
	parsed, err := parseHits(log.String())
	if err != nil || parsed.String() != log.String() {
		t.Fatalf("round trip: %v %q", err, parsed.String())
	}
	for _, bad := range []string{"x:1", "1:0", "5:1 4:1", "1"} {
		if _, err := parseHits(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestRateClockStepsBack(t *testing.T) {
	const t0 = 1_800_000_000
	for _, c := range []struct {
		name         string
		first, later Rate
	}{
		{"an instance's clock is a second behind", Rate{Max: 20, Window: codeWindow}, Rate{Max: 20, Window: codeWindow}},
		{"the window gets shorter", Rate{Max: 20, Window: 24 * time.Hour}, Rate{Max: 20, Window: codeWindow}},
	} {
		t.Run(c.name, func(t *testing.T) {
			log, _ := c.first.take(nil, 0, t0+1)
			log, wait := c.later.take(log, t0+1, t0)
			if wait != 0 {
				t.Fatalf("refused: %d", wait)
			}
			parsed, err := parseHits(log.String())
			if err != nil {
				t.Fatal(err)
			}
			if count := parsed[0].n; len(parsed) != 1 || count != 2 {
				t.Fatalf("log %q", log.String())
			}
		})
	}
}

func TestThrottle(t *testing.T) {
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			a, _, now := newCodeApp(t, engine)
			throttle := func(key string, rate Rate) error {
				return a.DB.Tx(t.Context(), func(tx *db.Tx) error { return a.Throttle(t.Context(), tx, key, rate) })
			}
			rate := Rate{Max: 2, Window: time.Hour, Cooldown: time.Minute}
			if err := throttle("invite:1", rate); err != nil {
				t.Fatal(err)
			}
			err := throttle("invite:1", rate)
			var refused *Limited
			if !errors.As(err, &refused) || !errors.Is(err, ErrCodeLimited) || refused.RetryAfter() != time.Minute || refused.HTTPStatus() != http.StatusTooManyRequests {
				t.Fatalf("cooldown: %v", err)
			}
			if err := throttle("invite:2", rate); err != nil {
				t.Fatalf("another key: %v", err)
			}
			*now = now.Add(time.Minute)
			if err := throttle("invite:1", rate); err != nil {
				t.Fatal(err)
			}
			*now = now.Add(time.Minute)
			if err := throttle("invite:1", rate); !errors.As(err, &refused) || refused.RetryAfter() != 58*time.Minute {
				t.Fatalf("window: %v", err)
			}
			err = a.DB.Tx(t.Context(), func(tx *db.Tx) error {
				if err := a.Throttle(t.Context(), tx, "rolled-back", Rate{Max: 1, Window: time.Hour}); err != nil {
					return err
				}
				return errors.New("the work failed")
			})
			if err == nil || throttle("rolled-back", Rate{Max: 1, Window: time.Hour}) != nil {
				t.Fatal("a rolled-back count stood")
			}
			var stored string
			if err := a.DB.Read.QueryRow(`SELECT bucket FROM auth_rate_limits LIMIT 1`).Scan(&stored); err != nil || strings.Contains(stored, "invite") {
				t.Fatalf("keys are stored as given: %q %v", stored, err)
			}
			if _, err := a.RequestLoginCode(t.Context(), "shared@example.com", "ip"); err != nil {
				t.Fatal(err)
			}
			if err := throttle("send-email:shared@example.com", Rate{Max: 1, Window: time.Hour}); err != nil {
				t.Fatalf("an app's key shares a count with Auth's own: %v", err)
			}
			if err := throttle("bad", Rate{Max: 0, Window: time.Hour}); err == nil || errors.Is(err, ErrCodeLimited) {
				t.Fatalf("a Rate with no Max: %v", err)
			}
			a.EmailCodes = nil
			if err := throttle("none", rate); err == nil || errors.Is(err, ErrCodeLimited) {
				t.Fatalf("without EmailCodes: %v", err)
			}
		})
	}
}

func TestThrottleAcrossInstances(t *testing.T) {
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			a, _, _ := newCodeApp(t, engine)
			b := independentAuth(t, a)
			var wg sync.WaitGroup
			var allowed atomic.Int32
			for i := range 16 {
				client := a
				if i%2 == 0 {
					client = b
				}
				wg.Go(func() {
					err := client.DB.Tx(t.Context(), func(tx *db.Tx) error {
						return client.Throttle(t.Context(), tx, "shared", Rate{Max: 3, Window: time.Hour})
					})
					if err == nil {
						allowed.Add(1)
					} else if !errors.Is(err, ErrCodeLimited) {
						t.Errorf("throttle: %v", err)
					}
				})
			}
			wg.Wait()
			if allowed.Load() != 3 {
				t.Fatalf("%d allowed, want 3", allowed.Load())
			}
		})
	}
}

func TestThrottledHandlerAnswers429(t *testing.T) {
	a, _, _ := newCodeApp(t, "sqlite")
	rt := web.NewRouter(slog.New(slog.DiscardHandler), nil)
	rt.Handle("POST /invites", func(w http.ResponseWriter, r *http.Request) error {
		return a.DB.Tx(r.Context(), func(tx *db.Tx) error {
			return a.Throttle(r.Context(), tx, "invite:"+web.ClientIP(r), Rate{Max: 1, Window: 10 * time.Minute})
		})
	})
	h := rt.Handler()
	for i, want := range []int{http.StatusOK, http.StatusTooManyRequests} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/invites", nil))
		if w.Code != want || (i == 1 && w.Header().Get("Retry-After") != "600") {
			t.Fatalf("request %d: %d, Retry-After %q", i, w.Code, w.Header().Get("Retry-After"))
		}
	}
}

func TestHeldLimitsDontHoldUpOthers(t *testing.T) {
	a, _, now := newCodeApp(t, "postgres")
	a.EmailCodes.DailyLimit = 1000
	for i := range sendPerIP.Max {
		if _, err := a.RequestLoginCode(t.Context(), fmt.Sprintf("u%d@example.com", i), "busy-ip"); err != nil {
			t.Fatal(err)
		}
	}
	u, err := a.CreateUser(t.Context(), "mover@example.com", "unused password")
	if err != nil {
		t.Fatal(err)
	}
	for i := range changePerUser.Max {
		if _, err := a.RequestEmailChange(t.Context(), u.ID, fmt.Sprintf("move%d@example.com", i), "user-ip"); err != nil {
			t.Fatal(err)
		}
	}
	hold, err := a.DB.Write.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback()
	if _, err := hold.ExecContext(t.Context(), `SELECT 1 FROM auth_rate_limits WHERE bucket = $1 FOR UPDATE`, a.codeDigest("limit", "daily")); err != nil {
		t.Fatal(err)
	}
	quick, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var refused *Limited
	if _, err := a.RequestLoginCode(quick, "late@example.com", "busy-ip"); !errors.As(err, &refused) {
		t.Fatalf("a request already refused waited on the daily count: %v", err)
	}
	if _, err := a.RequestEmailChange(quick, u.ID, "one-too-many@example.com", "user-ip"); !errors.As(err, &refused) {
		t.Fatalf("a change the user's limit refuses waited on the daily count: %v", err)
	}
	*now = now.Add(25 * time.Hour)
	if err := a.PruneLoginCodes(quick); err != nil {
		t.Fatalf("pruning waited on a count in use: %v", err)
	}
	var left int
	if err := a.DB.Read.QueryRow(`SELECT COUNT(*) FROM auth_rate_limits`).Scan(&left); err != nil || left != 1 {
		t.Fatalf("%d counts left, want only the one in use: %v", left, err)
	}
}
