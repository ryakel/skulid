package httpx

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ryakel/skulid/internal/auth"
	"github.com/ryakel/skulid/internal/calendar"
	"github.com/ryakel/skulid/internal/config"
	"github.com/ryakel/skulid/internal/crypto"
	"github.com/ryakel/skulid/internal/db"
	"github.com/ryakel/skulid/internal/db/dbtest"
	"github.com/ryakel/skulid/internal/worker"
	"golang.org/x/oauth2"
)

func TestConcurrentOwnerLogin(t *testing.T) {
	ctx := t.Context()
	pool := dbtest.New(t)
	settings := db.NewSettingRepo(pool)
	accounts := db.NewAccountRepo(pool)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	offline := func(context.Context, int64) (calendar.API, error) { return nil, errors.New("offline fixture") }
	mgr := worker.NewManager(pool, accounts, db.NewCalendarRepo(pool), nil, nil, nil, nil, nil, offline, nil, nil, "https://fixture.invalid", log)
	defer mgr.Stop()
	sealer, err := crypto.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	// Prepare independent callback requests before starting the goroutines.
	prepare := func(sub string) func() *httptest.ResponseRecorder {
		google := fakeGoogle(t, sub, sub+"@example.invalid")
		provider := auth.NewOAuthProvider("fixture", rand.Text(), "https://fixture.invalid/auth/google/callback")
		provider.Config().Endpoint = oauth2.Endpoint{TokenURL: google.URL + "/token", AuthStyle: oauth2.AuthStyleInParams}
		provider.UserInfoURL = google.URL + "/userinfo"
		s := &Server{Cfg: &config.Config{ExternalURL: "https://fixture.invalid"}, Sealer: sealer, Sessions: auth.NewSessionManager([]byte(rand.Text()), true), OAuth: provider, TOFU: auth.NewTOFU(settings), Settings: settings, Accounts: accounts, Log: log, Worker: mgr, ClientFor: offline}
		start := httptest.NewRecorder()
		u, err := http.NewRequest(http.MethodGet, provider.StartFlow(start, false, auth.FlowOptions{Intent: auth.IntentLogin}), nil)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "https://fixture.invalid/auth/google/callback?code=c&state="+u.URL.Query().Get("state"), nil)
		for _, c := range start.Result().Cookies() {
			req.AddCookie(c)
		}
		return func() *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			s.handleAuthCallback(rec, req)
			return rec
		}
	}
	session := func(r *httptest.ResponseRecorder) bool {
		for _, c := range r.Result().Cookies() {
			if c.Name == "skulid_session" && c.Value != "" {
				return true
			}
		}
		return false
	}
	sql := func(stmt string) {
		t.Helper()
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	// Make both callbacks contend on the first insert, then fail account
	// storage after the winning claim. No live calendar can be contacted.
	sql(`CREATE FUNCTION delay_owner() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN PERFORM pg_sleep(0.10); RETURN NEW; END $$;
 CREATE TRIGGER delay_owner BEFORE INSERT ON setting FOR EACH ROW
 WHEN (NEW.key='owner_google_sub') EXECUTE FUNCTION delay_owner();
 ALTER TABLE account ADD CONSTRAINT reject_insert CHECK (false)`)
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, sub := range []string{"one", "two"} {
		f := prepare(sub)
		go func() { <-start; results <- f() }()
	}
	close(start)
	failures, denials := 0, 0
	for range 2 {
		r := <-results
		if session(r) {
			t.Fatal("session before account storage")
		}
		if r.Code == 500 && r.Body.String() == "db error\n" {
			failures++
		}
		if r.Header().Get("Location") == "/login?error=mismatch" {
			denials++
		}
	}
	if failures != 1 || denials != 1 {
		t.Fatalf("storage failures=%d denials=%d", failures, denials)
	}
	owner, ok, err := settings.Get(ctx, db.SettingOwnerGoogleSub)
	if err != nil || !ok || (owner != "one" && owner != "two") {
		t.Fatal("owner claim not preserved")
	}
	if email, ok, err := settings.Get(ctx, db.SettingOwnerEmail); err != nil || !ok || email != owner+"@example.invalid" {
		t.Fatal("inconsistent ownership")
	}
	other := "two"
	if owner == "two" {
		other = "one"
	}
	sql("ALTER TABLE account DROP CONSTRAINT reject_insert")
	denied := prepare(other)()
	if session(denied) || denied.Header().Get("Location") != "/login?error=mismatch" {
		t.Fatal("ownership changed after failure")
	}
	if rows, err := accounts.List(ctx); err != nil || len(rows) != 0 {
		t.Fatal("unexpected account before retry")
	}
	retried := prepare(owner)()
	if !session(retried) || retried.Header().Get("Location") != "/" {
		t.Fatal("owner retry failed")
	}
	if rows, err := accounts.List(ctx); err != nil || len(rows) != 1 || rows[0].GoogleSub != owner {
		t.Fatal("wrong account after retry")
	}
}

func TestOwnerEmailRollback(t *testing.T) {
	ctx := t.Context()
	pool := dbtest.New(t)
	settings := db.NewSettingRepo(pool)
	if _, err := pool.Exec(ctx, `ALTER TABLE setting ADD CONSTRAINT deny_email CHECK (key <> 'owner_email')`); err != nil {
		t.Fatal(err)
	}
	if err := auth.NewTOFU(settings).Claim(ctx, "one", "one@example.invalid"); err == nil {
		t.Fatal("expected failed claim")
	}
	if _, ok, err := settings.Get(ctx, db.SettingOwnerGoogleSub); err != nil || ok {
		t.Fatal("partial claim after email failure")
	}
}

// wiki/Security-Model.md#tofu assigns ownership on the first completed
// Google OAuth login. Incomplete identity data cannot reserve that slot.
func TestIncompleteOwnerIdentity(t *testing.T) {
	for _, tc := range []struct{ name, sub, email string }{
		{"empty subject", "", "person@example.invalid"},
		{"empty email", "person", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			pool := dbtest.New(t)
			settings := db.NewSettingRepo(pool)
			owner := auth.NewTOFU(settings)
			accounts := db.NewAccountRepo(pool)
			assertUnclaimed := func() {
				t.Helper()
				for _, key := range []string{db.SettingOwnerGoogleSub, db.SettingOwnerEmail} {
					if _, found, err := settings.Get(ctx, key); err != nil || found {
						t.Fatalf("expected no %s setting, found=%v err=%v", key, found, err)
					}
				}
				if rows, err := accounts.List(ctx); err != nil || len(rows) != 0 {
					t.Fatalf("expected no accounts, got %d err=%v", len(rows), err)
				}
			}

			// Exercise the provider response and callback with real flow cookies.
			google := fakeGoogle(t, tc.sub, tc.email)
			const callback = "https://fixture.invalid/auth/google/callback"
			provider := auth.NewOAuthProvider("fixture", rand.Text(), callback)
			provider.Config().Endpoint = oauth2.Endpoint{TokenURL: google.URL + "/token", AuthStyle: oauth2.AuthStyleInParams}
			provider.UserInfoURL = google.URL + "/userinfo"
			server := &Server{
				OAuth: provider, TOFU: owner, Accounts: accounts,
				Sessions: auth.NewSessionManager([]byte(rand.Text()), true),
				Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
			}
			start := httptest.NewRecorder()
			link := provider.StartFlow(start, true, auth.FlowOptions{Intent: auth.IntentLogin})
			login, err := http.NewRequest(http.MethodGet, link, nil)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, callback+"?code=c&state="+login.URL.Query().Get("state"), nil)
			for _, cookie := range start.Result().Cookies() {
				req.AddCookie(cookie)
			}
			rec := httptest.NewRecorder()
			server.handleAuthCallback(rec, req)
			if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login?error=userinfo" {
				t.Fatalf("expected userinfo rejection, got status %d", rec.Code)
			}
			for _, cookie := range rec.Result().Cookies() {
				if cookie.Name == "skulid_session" && cookie.Value != "" {
					t.Fatal("session issued for incomplete identity")
				}
			}
			assertUnclaimed()

			// The callback rejects missing fields before Claim, so also exercise
			// the independent check on callers that invoke Claim directly.
			if err := owner.Claim(ctx, tc.sub, tc.email); err == nil {
				t.Fatal("incomplete claim accepted")
			}
			assertUnclaimed()
			if err := owner.Claim(ctx, "valid-owner", "valid@example.invalid"); err != nil {
				t.Fatalf("valid first claim failed: %v", err)
			}
		})
	}
}
