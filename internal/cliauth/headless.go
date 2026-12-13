package cliauth

// Paste-back ("out-of-band") authorization-code flow for hosts with no
// browser and no loopback listener the user's browser can reach: a container
// running `oura mcp serve`, an SSH session. It is split in two steps that may
// run in different processes. BeginOAuth persists a short-lived pending
// record and returns the authorize URL; the user approves on any device, the
// browser is redirected to the (unreachable) redirect URI, and the user pastes
// that address back. CompleteOAuth validates it against the pending record and
// exchanges the code.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DefaultRedirectURI is the redirect URI the paste-back flow sends to Oura
// unless OURA_REDIRECT_URI overrides it. It matches `oura auth login`'s
// default port so one registration on the Oura app serves both flows.
const DefaultRedirectURI = "http://localhost:8989/callback"

// RedirectURI returns OURA_REDIRECT_URI, or DefaultRedirectURI when unset. It
// must be an absolute http(s) URL, registered verbatim on the Oura app.
func RedirectURI() (string, error) {
	raw := envValue("OURA_REDIRECT_URI")
	if raw == "" {
		return DefaultRedirectURI, nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("OURA_REDIRECT_URI %q is not an absolute http(s) URL", raw)
	}
	return raw, nil
}

// AppCredentials are the OAuth client ID and secret of the user's Oura app.
// Source is "env" (OURA_CLIENT_ID/OURA_CLIENT_SECRET) or "stored" (saved with
// the tokens by an earlier login).
type AppCredentials struct {
	ClientID     string
	ClientSecret string
	Source       string
}

// MissingAppCredentialsError reports that no complete client ID/secret pair
// is available. Missing names the environment variables to set.
type MissingAppCredentialsError struct{ Missing []string }

func (e *MissingAppCredentialsError) Error() string {
	return "no Oura app credentials: " + strings.Join(e.Missing, " and ") + " not set, and none are stored from an earlier login"
}

// ResolveAppCredentials finds the app credentials for the paste-back flow.
// They are read only from the environment or the store, never from an agent:
// the secret must not pass through a model's context. A complete env pair
// wins (the host's settings are the current configuration). If either env var
// is set, both must be, so a half-updated host config is reported rather than
// silently mixed with a different stored app. Otherwise a pair stored by an
// earlier login is used.
func ResolveAppCredentials(store Store) (AppCredentials, error) {
	id, secret := envValue("OURA_CLIENT_ID"), envValue("OURA_CLIENT_SECRET")
	if id != "" || secret != "" {
		if id != "" && secret != "" {
			return AppCredentials{ClientID: id, ClientSecret: secret, Source: "env"}, nil
		}
		missing := "OURA_CLIENT_ID"
		if id != "" {
			missing = "OURA_CLIENT_SECRET"
		}
		return AppCredentials{}, &MissingAppCredentialsError{Missing: []string{missing}}
	}
	if c, err := store.Load(); err == nil && c.ClientID != "" && c.ClientSecret != "" {
		return AppCredentials{ClientID: c.ClientID, ClientSecret: c.ClientSecret, Source: "stored"}, nil
	}
	return AppCredentials{}, &MissingAppCredentialsError{Missing: []string{"OURA_CLIENT_ID", "OURA_CLIENT_SECRET"}}
}

// envValue reads an env var, trimming whitespace and treating an
// unsubstituted "${...}" template (an MCP host that left a bundle's
// user_config placeholder in place) as unset.
func envValue(name string) string {
	v := strings.TrimSpace(os.Getenv(name))
	if strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}") {
		return ""
	}
	return v
}

// PendingTTL is how long a begun authorization can be completed. Oura's
// authorization codes are short-lived too; this bounds a stale state.
const PendingTTL = 15 * time.Minute

// pendingFile is the pending-authorization record's name in the config dir.
const pendingFile = "oauth-pending.json"

// timeNow is swapped by tests that need to age a pending record.
var timeNow = time.Now

// PendingAuth is the record BeginOAuth persists and CompleteOAuth checks. It
// holds no secret: the state is only useful together with the client secret.
type PendingAuth struct {
	State       string    `json:"state"`
	RedirectURI string    `json:"redirect_uri"`
	Scopes      []string  `json:"scopes"`
	ClientID    string    `json:"client_id"`
	CreatedAt   time.Time `json:"created_at"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// ErrNoPendingAuth means CompleteOAuth found no begun authorization.
var ErrNoPendingAuth = errors.New("no pending authorization; begin one first")

// BeginOAuth starts a paste-back authorization for clientID: it generates a
// random state, probes the authorize URL (so an unregistered redirect URI
// fails here with *AuthorizeRejectedError instead of at Oura's error page),
// and only then saves the pending record under dir (0600), replacing any
// earlier one. It returns the URL the user must open.
func BeginOAuth(ctx context.Context, dir, clientID string, scopes []string, redirectURI string) (string, PendingAuth, error) {
	state, err := randomState()
	if err != nil {
		return "", PendingAuth{}, err
	}
	authURL := buildAuthorizeURL(clientID, redirectURI, state, scopes)
	if err := preflightAuthorize(ctx, authURL, clientID, redirectURI); err != nil {
		return "", PendingAuth{}, err
	}
	now := timeNow().UTC()
	p := PendingAuth{
		State:       state,
		RedirectURI: redirectURI,
		Scopes:      scopes,
		ClientID:    clientID,
		CreatedAt:   now,
		ExpiresAt:   now.Add(PendingTTL),
	}
	b, err := json.Marshal(p)
	if err != nil {
		return "", PendingAuth{}, err
	}
	if err := writeFileAtomic(filepath.Join(dir, pendingFile), b); err != nil {
		return "", PendingAuth{}, fmt.Errorf("saving the pending authorization: %w", err)
	}
	return authURL, p, nil
}

func loadPending(dir string) (PendingAuth, error) {
	var p PendingAuth
	b, err := os.ReadFile(filepath.Join(dir, pendingFile))
	if errors.Is(err, os.ErrNotExist) {
		return p, ErrNoPendingAuth
	}
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return p, fmt.Errorf("corrupt pending authorization %s: %w", pendingFile, err)
	}
	return p, nil
}

func deletePending(dir string) {
	_ = os.Remove(filepath.Join(dir, pendingFile))
}
