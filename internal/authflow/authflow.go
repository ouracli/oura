// Package authflow drives cliauth's paste-back OAuth flow for the two
// surfaces that expose it, `oura auth begin|complete` and the
// oura_auth_begin/oura_auth_complete MCP tools. It resolves the environment
// (config dir, store, app credentials, redirect URI) and maps every failure to
// the error envelope an agent branches on, with hints that name the surface's
// own next step.
package authflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ouracli/oura/internal/cliauth"
	"github.com/ouracli/oura/internal/envelope"
)

// Surface names a surface's begin/complete steps for instructions and hints.
type Surface struct {
	// Begin is how to (re)start the flow, e.g. "call oura_auth_begin".
	Begin string
	// CompleteStep tells the caller what to do with the pasted address.
	CompleteStep string
	// EnvWhere says where OURA_CLIENT_ID/OURA_CLIENT_SECRET are set.
	EnvWhere string
}

// MCP is the surface of the oura_auth_begin/oura_auth_complete tools.
var MCP = Surface{
	Begin:        "call oura_auth_begin",
	CompleteStep: "call oura_auth_complete with that address as redirect_url",
	EnvWhere:     "in the MCP host's settings for this server (they become the server's environment)",
}

// CLI is the surface of `oura auth begin` / `oura auth complete`.
var CLI = Surface{
	Begin:        "run 'oura auth begin'",
	CompleteStep: "run: oura auth complete '<address>' (or pipe it in: oura auth complete -)",
	EnvWhere:     "in the environment of the oura process",
}

// BeginResult is what the begin step returns. It carries no secret.
type BeginResult struct {
	AuthorizeURL string `json:"authorize_url"`
	RedirectURI  string `json:"redirect_uri"`
	ExpiresAt    string `json:"expires_at"`
	Instructions string `json:"instructions"`
}

// beginMu serializes begins within the process, so concurrent callers of
// BeginOrResume see each other's pending record instead of racing to replace it.
var beginMu sync.Mutex

// resumeMinLeft is how long a pending login must still be valid for
// BeginOrResume to hand its link out again rather than start a new one.
const resumeMinLeft = 5 * time.Minute

// BeginOrResume is Begin, except that it returns the link of a pending login
// for the same app and scopes that is still valid for a few minutes. It is
// for links offered unprompted, such as with a data tool's not-logged-in
// error: an agent calling several tools at once must get one working link,
// where a fresh begin per call would leave only the last one valid.
func BeginOrResume(ctx context.Context, s Surface, scopes []string) (BeginResult, error) {
	beginMu.Lock()
	defer beginMu.Unlock()
	redirectURI, err := redirectURI()
	if err != nil {
		return BeginResult{}, err
	}
	app, err := appCredentials(s, redirectURI)
	if err != nil {
		return BeginResult{}, err
	}
	if authURL, p, ok := cliauth.ResumeOAuth(cliauth.ConfigDir(), app.ClientID, redirectURI, scopes, resumeMinLeft); ok {
		return beginResult(s, authURL, redirectURI, p), nil
	}
	return beginLocked(ctx, s, scopes)
}

// Begin starts a paste-back authorization and returns the URL for the user
// to open. Failures are *envelope.Error values.
func Begin(ctx context.Context, s Surface, scopes []string) (BeginResult, error) {
	beginMu.Lock()
	defer beginMu.Unlock()
	return beginLocked(ctx, s, scopes)
}

func beginLocked(ctx context.Context, s Surface, scopes []string) (BeginResult, error) {
	dir := cliauth.ConfigDir()
	redirectURI, err := redirectURI()
	if err != nil {
		return BeginResult{}, err
	}
	app, err := appCredentials(s, redirectURI)
	if err != nil {
		return BeginResult{}, err
	}
	authURL, p, err := cliauth.BeginOAuth(ctx, dir, app.ClientID, scopes, redirectURI)
	if err != nil {
		if rej, ok := errors.AsType[*cliauth.AuthorizeRejectedError](err); ok {
			return BeginResult{}, envelope.New(envelope.KindConfig, "redirect_uri_not_registered", rej.Error(),
				fmt.Sprintf("tell the user to open https://developer.ouraring.com/, edit app %s, "+
					"add this exact redirect URI: %s (or set OURA_REDIRECT_URI to one that is registered) — then %s again",
					app.ClientID, redirectURI, s.Begin))
		}
		return BeginResult{}, envelope.New(envelope.KindConfig, "pending_save", err.Error(),
			"the config directory must be writable; run 'oura doctor'")
	}
	return beginResult(s, authURL, redirectURI, p), nil
}

func beginResult(s Surface, authURL, redirectURI string, p cliauth.PendingAuth) BeginResult {
	expires := p.ExpiresAt.UTC().Format(time.RFC3339)
	return BeginResult{
		AuthorizeURL: authURL,
		RedirectURI:  redirectURI,
		ExpiresAt:    expires,
		Instructions: fmt.Sprintf("Ask the user to open authorize_url in a web browser on any device (phone or laptop), "+
			"sign in to Oura and approve access. Oura then sends the browser to %s?code=...; that page will fail "+
			"to load, which is expected (nothing is listening there). Ask the user to copy the full address from "+
			"the browser's address bar and give it to you, then %s. The link expires at %s (15 minutes); after that, %s again.",
			redirectURI, s.CompleteStep, expires, s.Begin),
	}
}

// Complete finishes the authorization from the address the user's browser
// landed on, saves the credentials, and returns the same object as
// `oura auth login`. Failures are *envelope.Error values.
func Complete(ctx context.Context, s Surface, pasted string) (map[string]any, error) {
	dir := cliauth.ConfigDir()
	store := cliauth.Open(dir)
	redirectURI, err := redirectURI()
	if err != nil {
		return nil, err
	}
	app, err := appCredentials(s, redirectURI)
	if err != nil {
		return nil, err
	}
	creds, err := cliauth.CompleteOAuth(ctx, dir, store, app, pasted)
	if err != nil {
		return nil, classifyComplete(s, err)
	}
	return LoginResult(creds, store.Backend()), nil
}

func classifyComplete(s Surface, err error) error {
	restart := s.Begin + " to start over"
	if d, ok := errors.AsType[*cliauth.AuthorizationDeniedError](err); ok {
		if d.Code == "access_denied" {
			return envelope.New(envelope.KindAuth, "authorization_denied", err.Error(),
				"the user declined the Oura consent screen; "+s.Begin+" again once they are ready to approve")
		}
		return envelope.New(envelope.KindAuth, "oauth_failed", err.Error(), restart)
	}
	if _, ok := errors.AsType[*cliauth.InvalidRedirectURLError](err); ok {
		return envelope.New(envelope.KindUsage, "invalid_redirect_url", err.Error(),
			"pass the full address from the browser's address bar after approving, e.g. "+
				"http://localhost:8989/callback?code=...&state=... (that page fails to load; that is expected)")
	}
	if _, ok := errors.AsType[*cliauth.TokenExchangeError](err); ok {
		return envelope.New(envelope.KindAuth, "oauth_failed", err.Error(),
			"authorization codes are single-use and expire within minutes; "+restart+
				". If it keeps failing, check that OURA_CLIENT_SECRET is the app's current client secret")
	}
	switch {
	case errors.Is(err, cliauth.ErrNoPendingAuth):
		return envelope.New(envelope.KindAuth, "no_pending_authorization", err.Error(),
			s.Begin+" first, have the user approve, then pass the address the browser lands on")
	case errors.Is(err, cliauth.ErrPendingExpired):
		return envelope.New(envelope.KindAuth, "authorization_expired", err.Error(),
			s.Begin+" again; the user must approve and paste the address back within 15 minutes")
	case errors.Is(err, cliauth.ErrStateMismatch):
		return envelope.New(envelope.KindAuth, "state_mismatch", err.Error(),
			"that address belongs to a different or older login attempt; have the user open the authorize_url "+
				"from the most recent begin and paste the address that one lands on, or "+restart)
	case errors.Is(err, cliauth.ErrAppChanged):
		return envelope.New(envelope.KindConfig, "app_credentials_changed", err.Error(), restart)
	}
	return envelope.New(envelope.KindConfig, "credential_save", err.Error(), "run 'oura doctor'")
}

func redirectURI() (string, error) {
	uri, err := cliauth.RedirectURI()
	if err != nil {
		return "", envelope.New(envelope.KindConfig, "invalid_redirect_uri", err.Error(),
			"set OURA_REDIRECT_URI to the exact redirect URI registered on the Oura app, or unset it to use "+
				cliauth.DefaultRedirectURI)
	}
	return uri, nil
}

func appCredentials(s Surface, redirectURI string) (cliauth.AppCredentials, error) {
	app, err := cliauth.ResolveAppCredentials(cliauth.Open(cliauth.ConfigDir()))
	if err != nil {
		return app, envelope.New(envelope.KindConfig, "missing_app_credentials", err.Error(),
			"set OURA_CLIENT_ID and OURA_CLIENT_SECRET "+s.EnvWhere+" (or run 'oura auth login' in a terminal "+
				"once). They come from an app created at https://developer.ouraring.com/, which must list this "+
				"exact redirect URI: "+redirectURI)
	}
	return app, nil
}

// ParseScopes splits a comma- or whitespace-separated scope list. Empty input
// yields no scopes, which requests all of them.
func ParseScopes(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || unicode.IsSpace(r)
	})
}

// LoginResult is the object `oura auth login` prints and the MCP
// oura_auth_complete tool returns. It carries no secret.
func LoginResult(c cliauth.Credentials, backend string) map[string]any {
	scopes := c.Scopes
	if scopes == nil {
		scopes = []string{}
	}
	var expiresAt any
	if !c.Expiry.IsZero() {
		expiresAt = c.Expiry.UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"stored":     true,
		"backend":    backend,
		"method":     string(c.Method),
		"scopes":     scopes,
		"expires_at": expiresAt,
	}
}
