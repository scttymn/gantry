package auth

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/scttymn/gantry/web"
)

func sessionID(t *testing.T, a *app) int64 {
	t.Helper()
	r := httptest.NewRequest("GET", "https://example.com/", nil)
	for _, c := range a.jar {
		r.AddCookie(c)
	}
	_, s, err := a.auth.Session(r)
	if err != nil {
		t.Fatal(err)
	}
	return s.ID
}

func startSession(t *testing.T, a *Auth, u User) (Session, *http.Request) {
	t.Helper()
	w := httptest.NewRecorder()
	s, err := a.StartSession(w, httptest.NewRequest("POST", "https://example.com/login", nil), u)
	if err != nil {
		t.Fatal(err)
	}
	return s, withCookies(w)
}

func withCookies(w *httptest.ResponseRecorder) *http.Request {
	r := httptest.NewRequest("GET", "https://example.com/", nil)
	for _, c := range w.Result().Cookies() {
		if c.MaxAge >= 0 {
			r.AddCookie(c)
		}
	}
	return r
}

type endedLog struct{ ids []int64 }

func (e *endedLog) take() []int64 {
	ids := e.ids
	slices.Sort(ids)
	e.ids = nil
	return ids
}

func listen(a *Auth) *endedLog {
	e := &endedLog{}
	a.SessionsEnded = func(ended []Session) {
		for _, s := range ended {
			e.ids = append(e.ids, s.ID)
		}
	}
	return e
}

func TestSessionsEndedIsTold(t *testing.T) {
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			a, m, now, users := newChangeApp(t, engine, "me@example.com", "them@example.com")
			ended := listen(a)
			me, them := users[0], users[1]
			theirs, _ := startSession(t, a, them)
			start := func(n int) (ids []int64, last Session, r *http.Request) {
				t.Helper()
				for range n {
					last, r = startSession(t, a, me)
					ids = append(ids, last.ID)
				}
				return ids, last, r
			}
			told := func(what string, want ...int64) {
				t.Helper()
				if got := ended.take(); !slices.Equal(got, want) {
					t.Fatalf("%s: told of %v, want %v", what, got, want)
				}
			}

			ids, here, r := start(3)
			challenge, err := a.RequestEmailChange(t.Context(), me.ID, "moved@example.com", "ip")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.ConfirmEmailChange(t.Context(), here, challenge, "wrong", "ip"); !errors.Is(err, ErrBadCode) {
				t.Fatal(err)
			}
			told("a wrong code")
			if _, err := a.ConfirmEmailChange(t.Context(), here, challenge, m.code(t), "ip"); err != nil {
				t.Fatal(err)
			}
			told("an email change", ids[:2]...)
			if u, s, err := a.Session(r); err != nil || s.ID != here.ID || u.EmailAddress != "moved@example.com" {
				t.Fatalf("the session that changed it: %+v %+v %v", u, s, err)
			}

			more, _, _ := start(2)
			if err := a.EndOtherSessions(t.Context(), here); err != nil {
				t.Fatal(err)
			}
			told("ending the others", more...)

			w := httptest.NewRecorder()
			if err := a.SignOut(w, r); err != nil {
				t.Fatal(err)
			}
			told("signing out", here.ID)
			if err := a.SignOut(w, r); err != nil {
				t.Fatal(err)
			}
			told("signing out again")

			ids, _, _ = start(2)
			if err := a.SetPassword(t.Context(), me.ID, "another password"); err != nil {
				t.Fatal(err)
			}
			told("a new password", ids...)

			_, here, r = start(1)
			*now = now.Add(defaultIdle)
			if _, _, err := a.Session(r); !errors.Is(err, ErrNoSession) {
				t.Fatal(err)
			}
			told("running out", here.ID)

			if live, err := a.LiveSessions(t.Context(), []int64{here.ID, theirs.ID}); err != nil || len(live) != 0 {
				t.Fatalf("live after 30 days: %v %v", live, err)
			}
			if ids := ended.take(); len(ids) != 0 {
				t.Fatalf("another user's session was ended: %v", ids)
			}
		})
	}
}

func TestLiveSessions(t *testing.T) {
	a, _, now, users := newChangeApp(t, "sqlite", "me@example.com")
	old, _ := startSession(t, a, users[0])
	*now = now.Add(defaultIdle)
	var ids []int64
	for range sessionsPerQuery + 1 {
		s, _ := startSession(t, a, users[0])
		ids = append(ids, s.ID)
	}
	gone := ids[0]
	if err := a.EndSession(t.Context(), gone); err != nil {
		t.Fatal(err)
	}
	live, err := a.LiveSessions(t.Context(), append([]int64{old.ID}, ids...))
	if err != nil || len(live) != sessionsPerQuery || live[old.ID] || live[gone] || !live[ids[1]] || !live[ids[sessionsPerQuery]] {
		t.Fatalf("%d live of %d, err %v", len(live), len(ids)+1, err)
	}
	if live, err := a.LiveSessions(t.Context(), nil); err != nil || len(live) != 0 {
		t.Fatalf("of none: %v %v", live, err)
	}
}

func TestRenewSession(t *testing.T) {
	a, _, now, users := newChangeApp(t, "sqlite", "me@example.com")
	s, r := startSession(t, a, users[0])
	*now = now.Add(24 * time.Hour)
	w := httptest.NewRecorder()
	if err := a.RenewSession(w, r, s); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Session(r); !errors.Is(err, ErrNoSession) {
		t.Fatalf("the old cookie: %v", err)
	}
	if _, got, err := a.Session(withCookies(w)); err != nil || got.ID != s.ID || !got.CreatedAt.Equal(s.CreatedAt) {
		t.Fatalf("the new cookie: %+v %v", got, err)
	}
	if c := w.Result().Cookies()[0]; c.MaxAge != 89*24*3600 {
		t.Fatalf("the new cookie lasts %d s, not the session's last 89 days", c.MaxAge)
	}
	if err := a.EndSession(t.Context(), s.ID); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	if err := a.RenewSession(w, r, s); !errors.Is(err, ErrNoSession) || len(w.Result().Cookies()) != 0 {
		t.Fatalf("renewing an ended session: %v, cookies %v", err, w.Result().Cookies())
	}
}

func TestSessionOfARequest(t *testing.T) {
	a, _, _, users := newChangeApp(t, "sqlite", "me@example.com")
	s, r := startSession(t, a, users[0])
	other := &Auth{DB: a.DB, Signer: a.Signer, Cookie: "staff", Now: a.Now}
	rt := web.NewRouter(slog.New(slog.DiscardHandler), nil)
	rt.Scope("/", web.Pipeline{a.Required}, func(sc *web.Scope) {
		sc.Handle("GET /{$}", func(w http.ResponseWriter, r *http.Request) error {
			if got, ok := CurrentSession(r); !ok || got.ID != s.ID {
				t.Errorf("CurrentSession: %+v %v", got, ok)
			}
			if u, got, err := a.Session(r); err != nil || got.ID != s.ID || u != users[0] {
				t.Errorf("Session: %+v %+v %v", u, got, err)
			}
			if _, _, err := other.Session(r); !errors.Is(err, ErrNoSession) {
				t.Errorf("another Auth's session: %v", err)
			}
			_, err := io.WriteString(w, "in")
			return err
		})
	})
	w := httptest.NewRecorder()
	rt.Handler().ServeHTTP(w, r)
	if w.Body.String() != "in" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if _, _, err := a.Session(httptest.NewRequest("GET", "/", nil)); !errors.Is(err, ErrNoSession) {
		t.Errorf("no cookie: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := a.Session(r.Clone(ctx)); err == nil || errors.Is(err, ErrNoSession) {
		t.Errorf("a failed lookup reads as signed out: %v", err)
	}
}
