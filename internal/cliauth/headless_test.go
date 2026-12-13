package cliauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

func storeWithApp(t *testing.T, id, secret string) fileStore {
	t.Helper()
	s := fileStore{dir: t.TempDir()}
	if id != "" || secret != "" {
		c := sampleCreds()
		c.ClientID, c.ClientSecret = id, secret
		if err := s.Save(c); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestResolveAppCredentials(t *testing.T) {
	cases := []struct {
		name               string
		envID, envSecret   string
		storedID, storedSc string
		wantID, wantSecret string
		wantSource         string
		wantMissing        []string
	}{
		{name: "env pair wins over stored", envID: "env-id", envSecret: "env-secret",
			storedID: "old-id", storedSc: "old-secret",
			wantID: "env-id", wantSecret: "env-secret", wantSource: "env"},
		{name: "stored pair when env is unset", storedID: "old-id", storedSc: "old-secret",
			wantID: "old-id", wantSecret: "old-secret", wantSource: "stored"},
		{name: "nothing anywhere",
			wantMissing: []string{"OURA_CLIENT_ID", "OURA_CLIENT_SECRET"}},
		{name: "half an env pair is not silently mixed with a stored app",
			envID: "new-id", storedID: "old-id", storedSc: "old-secret",
			wantMissing: []string{"OURA_CLIENT_SECRET"}},
		{name: "unsubstituted bundle placeholders count as unset",
			envID: "${user_config.client_id}", envSecret: "${user_config.client_secret}",
			wantMissing: []string{"OURA_CLIENT_ID", "OURA_CLIENT_SECRET"}},
		{name: "surrounding whitespace is trimmed", envID: " env-id\n", envSecret: "\tenv-secret ",
			wantID: "env-id", wantSecret: "env-secret", wantSource: "env"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OURA_CLIENT_ID", tc.envID)
			t.Setenv("OURA_CLIENT_SECRET", tc.envSecret)
			got, err := ResolveAppCredentials(storeWithApp(t, tc.storedID, tc.storedSc))
			if tc.wantMissing != nil {
				var miss *MissingAppCredentialsError
				if !errors.As(err, &miss) {
					t.Fatalf("err = %v, want *MissingAppCredentialsError", err)
				}
				if !slices.Equal(miss.Missing, tc.wantMissing) {
					t.Errorf("Missing = %v, want %v", miss.Missing, tc.wantMissing)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveAppCredentials: %v", err)
			}
			if got.ClientID != tc.wantID || got.ClientSecret != tc.wantSecret || got.Source != tc.wantSource {
				t.Errorf("got %+v, want %s/%s from %s", got, tc.wantID, tc.wantSecret, tc.wantSource)
			}
		})
	}
}

func TestRedirectURI(t *testing.T) {
	t.Setenv("OURA_REDIRECT_URI", "")
	if got, err := RedirectURI(); err != nil || got != "http://localhost:8989/callback" {
		t.Errorf("default RedirectURI() = %q, %v; want http://localhost:8989/callback", got, err)
	}
	t.Setenv("OURA_REDIRECT_URI", " https://example.test/oura/callback ")
	if got, err := RedirectURI(); err != nil || got != "https://example.test/oura/callback" {
		t.Errorf("override RedirectURI() = %q, %v", got, err)
	}
	for _, bad := range []string{"localhost:8989/callback", "/callback", "ftp://x/y", "http://"} {
		t.Setenv("OURA_REDIRECT_URI", bad)
		if got, err := RedirectURI(); err == nil {
			t.Errorf("RedirectURI() with OURA_REDIRECT_URI=%q = %q, want an error", bad, got)
		}
	}
}

// withPreflight points the authorize-endpoint preflight probe at an httptest
// server answering with status, as withRedirectedOAuthHTTP does for the token
// endpoint, and records the probed query.
func withPreflight(t *testing.T, status int) *url.Values {
	t.Helper()
	var got url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/authorize" {
			t.Errorf("preflight path = %s, want /oauth/authorize", r.URL.Path)
		}
		got = r.URL.Query()
		if status == http.StatusFound {
			w.Header().Set("Location", "/login")
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	target, _ := url.Parse(srv.URL)
	orig := preflightHTTP.Transport
	preflightHTTP.Transport = redirectTransport{target: target}
	t.Cleanup(func() { preflightHTTP.Transport = orig })
	return &got
}

func TestBeginOAuthPersistsPendingRecordAndReturnsAuthorizeURL(t *testing.T) {
	probed := withPreflight(t, http.StatusFound)
	dir := t.TempDir()
	before := time.Now()

	authURL, pending, err := BeginOAuth(context.Background(), dir, "client-abc", []string{"daily", "personal"}, DefaultRedirectURI)
	if err != nil {
		t.Fatalf("BeginOAuth: %v", err)
	}

	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("authorize URL %q: %v", authURL, err)
	}
	if u.Scheme+"://"+u.Host+u.Path != "https://cloud.ouraring.com/oauth/authorize" {
		t.Errorf("authorize URL base = %s, want Oura's cloud authorize endpoint", u.Scheme+"://"+u.Host+u.Path)
	}
	q := u.Query()
	want := map[string]string{
		"response_type": "code",
		"client_id":     "client-abc",
		"redirect_uri":  DefaultRedirectURI,
		"state":         pending.State,
		"scope":         "daily personal",
	}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("authorize URL %s = %q, want %q", k, q.Get(k), v)
		}
	}
	if (*probed).Get("redirect_uri") != DefaultRedirectURI {
		t.Errorf("preflight did not probe the same authorize URL: %v", *probed)
	}
	if len(pending.State) < 43 {
		t.Errorf("state %q is too short to be 32 random bytes", pending.State)
	}

	onDisk, err := loadPending(dir)
	if err != nil {
		t.Fatalf("loadPending: %v", err)
	}
	if onDisk.State != pending.State || onDisk.RedirectURI != DefaultRedirectURI ||
		onDisk.ClientID != "client-abc" || !slices.Equal(onDisk.Scopes, []string{"daily", "personal"}) {
		t.Errorf("pending record = %+v, want it to match %+v", onDisk, pending)
	}
	if onDisk.CreatedAt.Before(before.Add(-time.Second)) || onDisk.CreatedAt.After(time.Now()) {
		t.Errorf("created_at = %v, want about now", onDisk.CreatedAt)
	}
	if got := onDisk.ExpiresAt.Sub(onDisk.CreatedAt); got != 15*time.Minute {
		t.Errorf("pending record lifetime = %v, want 15m", got)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dir, "oauth-pending.json"))
		if err != nil {
			t.Fatalf("stat pending record: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("pending record permissions = %o, want 600", perm)
		}
	}
}

func TestBeginOAuthReplacesAnEarlierPendingRecord(t *testing.T) {
	withPreflight(t, http.StatusFound)
	dir := t.TempDir()
	_, first, err := BeginOAuth(context.Background(), dir, "client-abc", nil, DefaultRedirectURI)
	if err != nil {
		t.Fatal(err)
	}
	authURL, second, err := BeginOAuth(context.Background(), dir, "client-abc", nil, DefaultRedirectURI)
	if err != nil {
		t.Fatal(err)
	}
	if first.State == second.State {
		t.Fatal("two begins produced the same state; it must be random per attempt")
	}
	onDisk, err := loadPending(dir)
	if err != nil {
		t.Fatal(err)
	}
	if onDisk.State != second.State {
		t.Errorf("pending state = %q, want the newest %q", onDisk.State, second.State)
	}
	if u, _ := url.Parse(authURL); u.Query().Has("scope") {
		t.Errorf("no scopes requested, but the authorize URL carries scope=%q (Oura reads an absent scope as all scopes)", u.Query().Get("scope"))
	}
}

func TestBeginOAuthFailsEarlyOnUnregisteredRedirectURI(t *testing.T) {
	withPreflight(t, http.StatusBadRequest)
	dir := t.TempDir()
	_, _, err := BeginOAuth(context.Background(), dir, "client-abc", nil, "http://localhost:9999/callback")
	rej, ok := errors.AsType[*AuthorizeRejectedError](err)
	if !ok {
		t.Fatalf("err = %v, want *AuthorizeRejectedError", err)
	}
	if rej.RedirectURI != "http://localhost:9999/callback" || rej.ClientID != "client-abc" {
		t.Errorf("rejection = %+v", rej)
	}
	if _, err := loadPending(dir); !errors.Is(err, ErrNoPendingAuth) {
		t.Errorf("a rejected begin left a pending record behind (loadPending err = %v)", err)
	}
}

func TestResumeOAuthReusesALivePendingRecord(t *testing.T) {
	withPreflight(t, http.StatusFound)
	dir := t.TempDir()
	// Begun with chosen scopes: resuming hands out that same link, scopes and all.
	authURL, p, err := BeginOAuth(context.Background(), dir, "client-abc", []string{"daily"}, DefaultRedirectURI)
	if err != nil {
		t.Fatal(err)
	}
	got, gotP, ok := ResumeOAuth(dir, "client-abc", DefaultRedirectURI)
	if !ok || got != authURL || gotP.State != p.State {
		t.Fatalf("ResumeOAuth = %q, %v, %v; want the begun %q", got, gotP.State, ok, authURL)
	}

	// Still reused with a minute left: replacing it would break the link the
	// user may be approving right now.
	orig := timeNow
	t.Cleanup(func() { timeNow = orig })
	timeNow = func() time.Time { return p.ExpiresAt.Add(-time.Minute) }
	if got, _, ok := ResumeOAuth(dir, "client-abc", DefaultRedirectURI); !ok || got != authURL {
		t.Errorf("did not reuse a record with a minute left: %q, %v", got, ok)
	}
}

func TestResumeOAuthRefusesARecordThatDoesNotMatchOrHasExpired(t *testing.T) {
	withPreflight(t, http.StatusFound)
	dir := t.TempDir()
	if _, _, ok := ResumeOAuth(dir, "client-abc", DefaultRedirectURI); ok {
		t.Fatal("resumed with no pending record")
	}
	_, p, err := BeginOAuth(context.Background(), dir, "client-abc", nil, DefaultRedirectURI)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := ResumeOAuth(dir, "client-other", DefaultRedirectURI); ok {
		t.Error("resumed a record begun for another app")
	}
	if _, _, ok := ResumeOAuth(dir, "client-abc", "http://localhost:9999/callback"); ok {
		t.Error("resumed a record begun for another redirect URI")
	}
	orig := timeNow
	t.Cleanup(func() { timeNow = orig })
	timeNow = func() time.Time { return p.ExpiresAt }
	if _, _, ok := ResumeOAuth(dir, "client-abc", DefaultRedirectURI); ok {
		t.Error("resumed an expired record")
	}
}
