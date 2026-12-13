package authflow

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ouracli/oura/internal/cliauth"
	"github.com/ouracli/oura/internal/envelope"
	"github.com/ouracli/oura/internal/oauthtest"
)

// headless sets up the environment of a container running oura: file-backed
// store in a temp config dir, and the app credentials from the host settings.
func headless(t *testing.T, clientID, clientSecret string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("OURA_CONFIG_DIR", dir)
	t.Setenv("OURA_KEYRING_BACKEND", "file")
	t.Setenv("OURA_REDIRECT_URI", "")
	t.Setenv("OURA_CLIENT_ID", clientID)
	t.Setenv("OURA_CLIENT_SECRET", clientSecret)
	return dir
}

func wantEnvelope(t *testing.T, err error, kind envelope.Kind, reason string) *envelope.Error {
	t.Helper()
	var e *envelope.Error
	if !errors.As(err, &e) {
		t.Fatalf("err = %v (%T), want an *envelope.Error", err, err)
	}
	if e.Kind != kind || e.Reason != reason {
		t.Fatalf("envelope = %s/%s (%s; hint %q), want %s/%s", e.Kind, e.Reason, e.Message, e.Hint, kind, reason)
	}
	return e
}

func TestBeginWithoutAppCredentialsExplainsWhereToSetThem(t *testing.T) {
	oauthtest.Start(t)
	headless(t, "", "")
	_, err := Begin(context.Background(), MCP, nil)
	e := wantEnvelope(t, err, envelope.KindConfig, "missing_app_credentials")
	for _, want := range []string{"OURA_CLIENT_ID", "OURA_CLIENT_SECRET", "MCP host", "oura auth login",
		"https://developer.ouraring.com/", "http://localhost:8989/callback"} {
		if !strings.Contains(e.Hint, want) {
			t.Errorf("hint %q does not mention %q", e.Hint, want)
		}
	}
}

func TestBeginReturnsAuthorizeURLAndInstructions(t *testing.T) {
	oauthtest.Start(t)
	headless(t, "client-abc", "secret-xyz")
	res, err := Begin(context.Background(), MCP, []string{"daily"})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	u, err := url.Parse(res.AuthorizeURL)
	if err != nil || u.Host != "cloud.ouraring.com" || u.Query().Get("client_id") != "client-abc" {
		t.Errorf("authorize_url = %q", res.AuthorizeURL)
	}
	if res.RedirectURI != "http://localhost:8989/callback" {
		t.Errorf("redirect_uri = %q", res.RedirectURI)
	}
	exp, err := time.Parse(time.RFC3339, res.ExpiresAt)
	if err != nil || exp.Before(time.Now().Add(14*time.Minute)) || exp.After(time.Now().Add(16*time.Minute)) {
		t.Errorf("expires_at = %q, want RFC3339 about 15 minutes out", res.ExpiresAt)
	}
	for _, want := range []string{"any device", "fail to load", "expected", "full address", "oura_auth_complete", "redirect_url"} {
		if !strings.Contains(res.Instructions, want) {
			t.Errorf("instructions %q do not mention %q", res.Instructions, want)
		}
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "secret-xyz") {
		t.Errorf("begin result leaks the client secret: %s", raw)
	}
}

func TestBeginCLIInstructionsPointAtTheCompleteCommand(t *testing.T) {
	oauthtest.Start(t)
	headless(t, "client-abc", "secret-xyz")
	res, err := Begin(context.Background(), CLI, nil)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if !strings.Contains(res.Instructions, "oura auth complete") {
		t.Errorf("CLI instructions %q do not name 'oura auth complete'", res.Instructions)
	}
}

func TestBeginHonorsRedirectURIOverride(t *testing.T) {
	oauthtest.Start(t)
	headless(t, "client-abc", "secret-xyz")
	t.Setenv("OURA_REDIRECT_URI", "https://oura.example.test/callback")
	res, err := Begin(context.Background(), MCP, nil)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if res.RedirectURI != "https://oura.example.test/callback" {
		t.Errorf("redirect_uri = %q", res.RedirectURI)
	}
	t.Setenv("OURA_REDIRECT_URI", "not a url")
	_, err = Begin(context.Background(), MCP, nil)
	wantEnvelope(t, err, envelope.KindConfig, "invalid_redirect_uri")
}

func TestBeginUnregisteredRedirectURI(t *testing.T) {
	fake := oauthtest.Start(t)
	fake.SetPreflightStatus(http.StatusBadRequest)
	headless(t, "client-abc", "secret-xyz")
	_, err := Begin(context.Background(), MCP, nil)
	e := wantEnvelope(t, err, envelope.KindConfig, "redirect_uri_not_registered")
	for _, want := range []string{"https://developer.ouraring.com/", "client-abc", "http://localhost:8989/callback", "oura_auth_begin"} {
		if !strings.Contains(e.Hint, want) {
			t.Errorf("hint %q does not mention %q", e.Hint, want)
		}
	}
}

func begin(t *testing.T) (state string) {
	t.Helper()
	res, err := Begin(context.Background(), MCP, nil)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	u, _ := url.Parse(res.AuthorizeURL)
	return u.Query().Get("state")
}

func landed(q url.Values) string { return "http://localhost:8989/callback?" + q.Encode() }

func TestCompleteReturnsTheLoginResultShapeWithoutSecrets(t *testing.T) {
	oauthtest.Start(t)
	headless(t, "client-abc", "secret-xyz")
	state := begin(t)
	res, err := Complete(context.Background(), MCP, landed(url.Values{"code": {"c"}, "state": {state}, "scope": {"daily personal"}}))
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	raw, _ := json.Marshal(res)
	var got map[string]any
	_ = json.Unmarshal(raw, &got)
	if got["stored"] != true || got["backend"] != "encrypted-file" || got["method"] != "oauth" {
		t.Errorf("result = %s", raw)
	}
	if scopes, _ := got["scopes"].([]any); len(scopes) != 2 {
		t.Errorf("scopes = %v, want [daily personal]", got["scopes"])
	}
	if _, err := time.Parse(time.RFC3339, got["expires_at"].(string)); err != nil {
		t.Errorf("expires_at = %v: %v", got["expires_at"], err)
	}
	if len(got) != 5 {
		t.Errorf("result has keys %v, want exactly stored/backend/method/scopes/expires_at", got)
	}
	for _, secret := range []string{"secret-xyz", "access-1", "refresh-1"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("complete result leaks %q: %s", secret, raw)
		}
	}
}

// TestStoredAppCredentialsKeepRefreshWorkingWithoutEnv pins that a login
// saves the client ID/secret with the tokens: once the host's env vars are
// removed, a refresh still authenticates as the app, and a new begin still
// finds the app credentials.
func TestStoredAppCredentialsKeepRefreshWorkingWithoutEnv(t *testing.T) {
	fake := oauthtest.Start(t)
	dir := headless(t, "client-abc", "secret-xyz")
	state := begin(t)
	if _, err := Complete(context.Background(), MCP, landed(url.Values{"code": {"c"}, "state": {state}})); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	t.Setenv("OURA_CLIENT_ID", "")
	t.Setenv("OURA_CLIENT_SECRET", "")
	store := cliauth.Open(dir)
	creds, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	creds.Expiry = time.Now().Add(-time.Minute)
	if err := store.Save(creds); err != nil {
		t.Fatal(err)
	}
	if _, err := cliauth.LoadFresh(context.Background(), store); err != nil {
		t.Fatalf("LoadFresh without env app credentials: %v", err)
	}
	forms := fake.TokenForms()
	last := forms[len(forms)-1]
	if last.Get("grant_type") != "refresh_token" || last.Get("client_id") != "client-abc" || last.Get("client_secret") != "secret-xyz" {
		t.Errorf("refresh form = %v, want the stored app credentials", last)
	}
	if _, err := Begin(context.Background(), MCP, nil); err != nil {
		t.Errorf("Begin with only stored app credentials: %v", err)
	}
}

func TestCompleteErrorEnvelopes(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(t *testing.T, fake *oauthtest.Server) string // returns pasted text
		kind   envelope.Kind
		reason string
		hint   string
	}{
		{"no begin", func(t *testing.T, _ *oauthtest.Server) string {
			return landed(url.Values{"code": {"c"}, "state": {"s"}})
		}, envelope.KindAuth, "no_pending_authorization", "oura_auth_begin"},
		{"state mismatch", func(t *testing.T, _ *oauthtest.Server) string {
			begin(t)
			return landed(url.Values{"code": {"c"}, "state": {"old"}})
		}, envelope.KindAuth, "state_mismatch", "oura_auth_begin"},
		{"denied", func(t *testing.T, _ *oauthtest.Server) string {
			return landed(url.Values{"error": {"access_denied"}, "state": {begin(t)}})
		}, envelope.KindAuth, "authorization_denied", "oura_auth_begin"},
		{"other oauth error", func(t *testing.T, _ *oauthtest.Server) string {
			return landed(url.Values{"error": {"invalid_scope"}, "state": {begin(t)}})
		}, envelope.KindAuth, "oauth_failed", "oura_auth_begin"},
		{"not a redirect URL", func(t *testing.T, _ *oauthtest.Server) string {
			begin(t)
			return "done!"
		}, envelope.KindUsage, "invalid_redirect_url", "address bar"},
		{"code rejected at the token endpoint", func(t *testing.T, fake *oauthtest.Server) string {
			fake.SetTokenStatus(http.StatusBadRequest)
			return landed(url.Values{"code": {"c"}, "state": {begin(t)}})
		}, envelope.KindAuth, "oauth_failed", "single-use"},
		{"app changed since begin", func(t *testing.T, _ *oauthtest.Server) string {
			state := begin(t)
			t.Setenv("OURA_CLIENT_ID", "other-app")
			return landed(url.Values{"code": {"c"}, "state": {state}})
		}, envelope.KindConfig, "app_credentials_changed", "oura_auth_begin"},
		{"app credentials removed since begin", func(t *testing.T, _ *oauthtest.Server) string {
			state := begin(t)
			t.Setenv("OURA_CLIENT_ID", "")
			t.Setenv("OURA_CLIENT_SECRET", "")
			return landed(url.Values{"code": {"c"}, "state": {state}})
		}, envelope.KindConfig, "missing_app_credentials", "OURA_CLIENT_SECRET"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := oauthtest.Start(t)
			headless(t, "client-abc", "secret-xyz")
			pasted := tc.setup(t, fake)
			_, err := Complete(context.Background(), MCP, pasted)
			e := wantEnvelope(t, err, tc.kind, tc.reason)
			if !strings.Contains(e.Hint, tc.hint) {
				t.Errorf("hint %q does not mention %q", e.Hint, tc.hint)
			}
		})
	}
}

func TestCompleteExpiredAuthorization(t *testing.T) {
	oauthtest.Start(t)
	dir := headless(t, "client-abc", "secret-xyz")
	state := begin(t)
	// Age the pending record on disk past its 15 minutes.
	ageAuthorization(t, dir, 16*time.Minute)
	_, err := Complete(context.Background(), MCP, landed(url.Values{"code": {"c"}, "state": {state}}))
	e := wantEnvelope(t, err, envelope.KindAuth, "authorization_expired")
	if !strings.Contains(e.Hint, "15 minutes") {
		t.Errorf("hint %q does not mention the 15 minute limit", e.Hint)
	}
}
