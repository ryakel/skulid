package httpx

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"golang.org/x/oauth2"

	"github.com/ryakel/skulid/internal/auth"
	"github.com/ryakel/skulid/internal/config"
	"github.com/ryakel/skulid/internal/crypto"
	"github.com/ryakel/skulid/internal/db"
	"github.com/ryakel/skulid/internal/db/dbtest"
)

// fakeGoogle answers the token exchange and userinfo calls the callback makes,
// returning whichever Google account the test says signed in.
func fakeGoogle(t *testing.T, sub, email string) *httptest.Server {
	t.Helper()
	access, refresh := rand.Text(), rand.Text()
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  access,
			"refresh_token": refresh,
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+access {
			t.Error("userinfo did not receive the access token issued by this fixture")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"sub": sub, "email": email})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// Once the instance is claimed, a stranger signing in must be turned away
// without leaving their account -- and its tokens -- behind in the owner's
// database, where the worker would sync it and the assistant could read it.
func TestLoginCallbackStoresNothingForNonOwner(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()

	settings := db.NewSettingRepo(pool)
	if err := settings.Set(ctx, db.SettingOwnerGoogleSub, "owner-sub"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(ctx, db.SettingOwnerEmail, "owner@example.com"); err != nil {
		t.Fatal(err)
	}

	google := fakeGoogle(t, "stranger-sub", "stranger@example.com")
	provider := auth.NewOAuthProvider("client", rand.Text(), "http://skulid.test/auth/google/callback")
	provider.Config().Endpoint = oauth2.Endpoint{TokenURL: google.URL + "/token", AuthStyle: oauth2.AuthStyleInParams}
	provider.UserInfoURL = google.URL + "/userinfo"

	sealer, err := crypto.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	accounts := db.NewAccountRepo(pool)
	s := &Server{
		Cfg:      &config.Config{ExternalURL: "http://skulid.test"},
		Sealer:   sealer,
		Sessions: auth.NewSessionManager([]byte(rand.Text()), false),
		OAuth:    provider,
		TOFU:     auth.NewTOFU(settings),
		Settings: settings,
		Accounts: accounts,
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	start := httptest.NewRecorder()
	authURL := provider.StartFlow(start, false, auth.FlowOptions{Intent: auth.IntentLogin})
	parsed, err := http.NewRequest(http.MethodGet, authURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	state := parsed.URL.Query().Get("state")

	req := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=c&state="+state, nil)
	for _, c := range start.Result().Cookies() {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	s.handleAuthCallback(rec, req)

	if got := rec.Header().Get("Location"); got != "/login?error=mismatch" {
		t.Fatalf("redirect = %q (status %d), want /login?error=mismatch", got, rec.Code)
	}
	stored, err := accounts.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 0 {
		t.Fatalf("non-owner login stored %d account row(s)", len(stored))
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == "skulid_session" && c.Value != "" {
			t.Fatal("non-owner login was issued a session")
		}
	}
}
