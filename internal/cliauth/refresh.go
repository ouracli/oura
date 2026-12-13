package cliauth

import (
	"context"
	"sync"
	"time"
)

// RefreshWindow is how far before expiry an OAuth access token is
// proactively refreshed, so a token that is technically valid but about to
// lapse mid-call is renewed first.
const RefreshWindow = 2 * time.Minute

// NeedsRefresh reports whether c should be refreshed before use at now: it is
// an OAuth credential with a rotation-capable refresh token that is expired
// or within RefreshWindow of expiry.
func NeedsRefresh(c Credentials, now time.Time) bool {
	if c.Method != MethodOAuth || c.RefreshToken == "" || c.Expiry.IsZero() {
		return false
	}
	return now.Add(RefreshWindow).After(c.Expiry)
}

// refreshMu serializes token refreshes across the whole process. Oura's
// refresh tokens are single-use, so two concurrent refreshes (e.g. parallel
// MCP tool calls in one `oura mcp serve`) would spend the same token twice
// and the loser would fail with invalid_grant. It is package-level because
// callers open a fresh Store per request.
var refreshMu sync.Mutex

// LoadFresh loads the stored credentials and, when NeedsRefresh says so,
// refreshes them (persisting the rotated refresh token via Refresh). The
// common path (a valid token) takes no lock. A refresh happens under
// refreshMu, and the store is re-loaded after the lock is acquired: a caller
// that queued behind another refresh then sees the already-rotated
// credentials and uses them instead of spending the stale refresh token.
func LoadFresh(ctx context.Context, store Store) (Credentials, error) {
	creds, err := store.Load()
	if err != nil || !NeedsRefresh(creds, time.Now()) {
		return creds, err
	}

	refreshMu.Lock()
	defer refreshMu.Unlock()
	creds, err = store.Load()
	if err != nil || !NeedsRefresh(creds, time.Now()) {
		return creds, err
	}
	refreshed, err := Refresh(ctx, store, creds)
	if err != nil {
		return creds, &RefreshError{Err: err}
	}
	return refreshed, nil
}

// RefreshError reports that stored OAuth credentials needed a refresh and
// the refresh failed (rejected, unreachable, or not persisted), as opposed to
// the store itself being unreadable.
type RefreshError struct{ Err error }

func (e *RefreshError) Error() string { return e.Err.Error() }
func (e *RefreshError) Unwrap() error { return e.Err }
