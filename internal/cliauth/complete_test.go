package cliauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

var testApp = AppCredentials{ClientID: "client-abc", ClientSecret: "secret-xyz", Source: "env"}

// beginForTest runs BeginOAuth against a stubbed preflight and returns the
// config dir and the pending state.
func beginForTest(t *testing.T, scopes []string) (string, PendingAuth) {
	t.Helper()
	withPreflight(t, http.StatusFound)
	dir := t.TempDir()
	_, p, err := BeginOAuth(context.Background(), dir, testApp.ClientID, scopes, DefaultRedirectURI)
	if err != nil {
		t.Fatalf("BeginOAuth: %v", err)
	}
	return dir, p
}

// codeTokenServer answers the authorization_code grant and records its form.
func codeTokenServer(t *testing.T, calls *atomic.Int32, form *url.Values) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm: %v", err)
		}
		*form = r.Form
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token_type":    "bearer",
			"access_token":  "access-from-code",
			"expires_in":    86400,
			"refresh_token": "refresh-from-code",
		})
	}))
	t.Cleanup(srv.Close)
	withRedirectedOAuthHTTP(t, srv)
}

func callbackURL(q url.Values) string { return DefaultRedirectURI + "?" + q.Encode() }

func TestCompleteOAuthExchangesCodeSavesCredentialsAndClearsPending(t *testing.T) {
	dir, p := beginForTest(t, []string{"daily", "personal", "heartrate"})
	var calls atomic.Int32
	var form url.Values
	codeTokenServer(t, &calls, &form)
	store := fileStore{dir: dir}

	// What a user actually pastes: quoted, with a trailing newline.
	pasted := "  \"" + callbackURL(url.Values{"code": {"the-code"}, "state": {p.State}, "scope": {"daily personal"}}) + "\"\n"
	creds, err := CompleteOAuth(context.Background(), dir, store, testApp, pasted)
	if err != nil {
		t.Fatalf("CompleteOAuth: %v", err)
	}

	wantForm := map[string]string{
		"grant_type":    "authorization_code",
		"code":          "the-code",
		"redirect_uri":  DefaultRedirectURI,
		"client_id":     "client-abc",
		"client_secret": "secret-xyz",
	}
	for k, v := range wantForm {
		if form.Get(k) != v {
			t.Errorf("token form %s = %q, want %q", k, form.Get(k), v)
		}
	}

	saved, err := store.Load()
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	if saved.Method != MethodOAuth || saved.AccessToken != "access-from-code" || saved.RefreshToken != "refresh-from-code" {
		t.Errorf("saved tokens = %+v", saved)
	}
	if saved.ClientID != "client-abc" || saved.ClientSecret != "secret-xyz" {
		t.Errorf("saved app credentials = %q/%q; they must be stored so refresh works without the env vars", saved.ClientID, saved.ClientSecret)
	}
	if !slices.Equal(saved.Scopes, []string{"daily", "personal"}) {
		t.Errorf("saved scopes = %v, want the granted subset from the callback", saved.Scopes)
	}
	if !saved.Expiry.After(time.Now().Add(23 * time.Hour)) {
		t.Errorf("saved expiry = %v, want about a day out", saved.Expiry)
	}
	if creds.AccessToken != saved.AccessToken {
		t.Errorf("returned credentials differ from the saved ones")
	}
	if _, err := loadPending(dir); !errors.Is(err, ErrNoPendingAuth) {
		t.Errorf("pending record still present after success (err = %v)", err)
	}
	if _, err := CompleteOAuth(context.Background(), dir, store, testApp, pasted); !errors.Is(err, ErrNoPendingAuth) {
		t.Errorf("replaying the same URL: err = %v, want ErrNoPendingAuth", err)
	}
}

func TestCompleteOAuthFallsBackToRequestedScopes(t *testing.T) {
	dir, p := beginForTest(t, []string{"daily"})
	var calls atomic.Int32
	var form url.Values
	codeTokenServer(t, &calls, &form)
	creds, err := CompleteOAuth(context.Background(), dir, fileStore{dir: dir}, testApp,
		callbackURL(url.Values{"code": {"c"}, "state": {p.State}}))
	if err != nil {
		t.Fatalf("CompleteOAuth: %v", err)
	}
	if !slices.Equal(creds.Scopes, []string{"daily"}) {
		t.Errorf("scopes = %v, want the requested [daily] when the callback names none", creds.Scopes)
	}
}

func TestCompleteOAuthRejections(t *testing.T) {
	cases := []struct {
		name string
		// pasted builds the pasted text from the pending state.
		pasted      func(state string) string
		age         time.Duration
		app         AppCredentials
		check       func(t *testing.T, err error)
		keepPending bool
	}{
		{
			name:   "state mismatch",
			pasted: func(string) string { return callbackURL(url.Values{"code": {"c"}, "state": {"forged"}}) },
			check: func(t *testing.T, err error) {
				if !errors.Is(err, ErrStateMismatch) {
					t.Errorf("err = %v, want ErrStateMismatch", err)
				}
			},
			keepPending: true,
		},
		{
			name: "forged denial with a wrong state is a state mismatch",
			pasted: func(string) string {
				return callbackURL(url.Values{"error": {"access_denied"}, "state": {"forged"}})
			},
			check: func(t *testing.T, err error) {
				if !errors.Is(err, ErrStateMismatch) {
					t.Errorf("err = %v, want ErrStateMismatch", err)
				}
			},
			keepPending: true,
		},
		{
			name: "user denied access",
			pasted: func(s string) string {
				return callbackURL(url.Values{"error": {"access_denied"}, "error_description": {"User denied"}, "state": {s}})
			},
			check: func(t *testing.T, err error) {
				d, ok := errors.AsType[*AuthorizationDeniedError](err)
				if !ok || d.Code != "access_denied" || d.Description != "User denied" {
					t.Errorf("err = %v (%T), want *AuthorizationDeniedError{access_denied, User denied}", err, err)
				}
			},
		},
		{
			name:   "expired pending record",
			pasted: func(s string) string { return callbackURL(url.Values{"code": {"c"}, "state": {s}}) },
			age:    PendingTTL + time.Second,
			check: func(t *testing.T, err error) {
				if !errors.Is(err, ErrPendingExpired) {
					t.Errorf("err = %v, want ErrPendingExpired", err)
				}
			},
		},
		{
			name:   "app credentials changed since begin",
			pasted: func(s string) string { return callbackURL(url.Values{"code": {"c"}, "state": {s}}) },
			app:    AppCredentials{ClientID: "other-app", ClientSecret: "x"},
			check: func(t *testing.T, err error) {
				if !errors.Is(err, ErrAppChanged) {
					t.Errorf("err = %v, want ErrAppChanged", err)
				}
			},
		},
		{
			name:        "no code in the URL",
			pasted:      func(s string) string { return callbackURL(url.Values{"state": {s}}) },
			check:       wantInvalidRedirectURL,
			keepPending: true,
		},
		{
			name:        "not a URL",
			pasted:      func(string) string { return "I approved it!" },
			check:       wantInvalidRedirectURL,
			keepPending: true,
		},
		{
			name:        "empty",
			pasted:      func(string) string { return "  \n" },
			check:       wantInvalidRedirectURL,
			keepPending: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, p := beginForTest(t, nil)
			var calls atomic.Int32
			var form url.Values
			codeTokenServer(t, &calls, &form)
			if tc.age > 0 {
				orig := timeNow
				timeNow = func() time.Time { return orig().Add(tc.age) }
				t.Cleanup(func() { timeNow = orig })
			}
			app := testApp
			if tc.app.ClientID != "" {
				app = tc.app
			}
			store := fileStore{dir: dir}
			_, err := CompleteOAuth(context.Background(), dir, store, app, tc.pasted(p.State))
			tc.check(t, err)
			if calls.Load() != 0 {
				t.Errorf("token endpoint was called %d times for a rejected completion", calls.Load())
			}
			if _, lerr := store.Load(); !errors.Is(lerr, ErrNotFound) {
				t.Errorf("credentials were saved for a rejected completion (Load err = %v)", lerr)
			}
			_, perr := loadPending(dir)
			if tc.keepPending && perr != nil {
				t.Errorf("pending record should survive this rejection so the user can paste the right URL: %v", perr)
			}
			if !tc.keepPending && !errors.Is(perr, ErrNoPendingAuth) {
				t.Errorf("pending record should be cleared after this rejection (err = %v)", perr)
			}
		})
	}
}

func wantInvalidRedirectURL(t *testing.T, err error) {
	t.Helper()
	if _, ok := errors.AsType[*InvalidRedirectURLError](err); !ok {
		t.Errorf("err = %v (%T), want *InvalidRedirectURLError", err, err)
	}
}

func TestCompleteOAuthWithoutBeginReportsNoPending(t *testing.T) {
	dir := t.TempDir()
	_, err := CompleteOAuth(context.Background(), dir, fileStore{dir: dir}, testApp,
		callbackURL(url.Values{"code": {"c"}, "state": {"s"}}))
	if !errors.Is(err, ErrNoPendingAuth) {
		t.Errorf("err = %v, want ErrNoPendingAuth", err)
	}
}

func TestCompleteOAuthTokenEndpointFailureKeepsPendingAndStore(t *testing.T) {
	dir, p := beginForTest(t, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
	}))
	defer srv.Close()
	withRedirectedOAuthHTTP(t, srv)

	store := fileStore{dir: dir}
	_, err := CompleteOAuth(context.Background(), dir, store, testApp,
		callbackURL(url.Values{"code": {"c"}, "state": {p.State}}))
	if _, ok := errors.AsType[*TokenExchangeError](err); !ok {
		t.Fatalf("err = %v (%T), want *TokenExchangeError", err, err)
	}
	if _, lerr := store.Load(); !errors.Is(lerr, ErrNotFound) {
		t.Errorf("credentials saved despite a failed exchange (Load err = %v)", lerr)
	}
	if _, perr := loadPending(dir); perr != nil {
		t.Errorf("pending record removed after a failed exchange: %v", perr)
	}
}
