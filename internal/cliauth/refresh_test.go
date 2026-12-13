package cliauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func expiredOAuthCreds(refreshToken string) Credentials {
	return Credentials{
		Method:       MethodOAuth,
		AccessToken:  "stale-access",
		RefreshToken: refreshToken,
		Expiry:       time.Now().Add(-time.Minute),
		ClientID:     "client-abc",
		ClientSecret: "secret-xyz",
	}
}

// rotatingTokenServer mimics Oura's single-use refresh tokens: each refresh
// token is accepted exactly once, and a reuse is answered with invalid_grant.
// The first exchange lingers briefly so that, if callers are not serialized,
// a concurrent second exchange arrives while the first is still in flight.
func rotatingTokenServer(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	used := map[string]bool{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm: %v", err)
		}
		rt := r.Form.Get("refresh_token")
		if n == 1 {
			time.Sleep(150 * time.Millisecond)
		}
		mu.Lock()
		reused := used[rt]
		used[rt] = true
		mu.Unlock()
		if reused {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "fresh-access",
			"expires_in":    86400,
			"refresh_token": rt + "-rotated",
		})
	}))
}

func TestLoadFreshRefreshesExpiredOAuthCredentials(t *testing.T) {
	var calls atomic.Int32
	srv := rotatingTokenServer(t, &calls)
	defer srv.Close()
	withRedirectedOAuthHTTP(t, srv)

	store := fileStore{dir: t.TempDir()}
	if err := store.Save(expiredOAuthCreds("r1")); err != nil {
		t.Fatal(err)
	}
	got, err := LoadFresh(context.Background(), store)
	if err != nil {
		t.Fatalf("LoadFresh: %v", err)
	}
	if got.AccessToken != "fresh-access" || got.RefreshToken != "r1-rotated" {
		t.Errorf("LoadFresh = %q/%q, want fresh-access/r1-rotated", got.AccessToken, got.RefreshToken)
	}
	if calls.Load() != 1 {
		t.Errorf("token endpoint calls = %d, want 1", calls.Load())
	}
}

func TestLoadFreshLeavesValidCredentialsAlone(t *testing.T) {
	var calls atomic.Int32
	srv := rotatingTokenServer(t, &calls)
	defer srv.Close()
	withRedirectedOAuthHTTP(t, srv)

	store := fileStore{dir: t.TempDir()}
	c := expiredOAuthCreds("r1")
	c.AccessToken = "still-good"
	c.Expiry = time.Now().Add(time.Hour)
	if err := store.Save(c); err != nil {
		t.Fatal(err)
	}
	got, err := LoadFresh(context.Background(), store)
	if err != nil {
		t.Fatalf("LoadFresh: %v", err)
	}
	if got.AccessToken != "still-good" {
		t.Errorf("AccessToken = %q, want the unexpired still-good", got.AccessToken)
	}
	if calls.Load() != 0 {
		t.Errorf("token endpoint calls = %d, want 0 for an unexpired token", calls.Load())
	}
}

func TestLoadFreshReportsMissingCredentials(t *testing.T) {
	if _, err := LoadFresh(context.Background(), fileStore{dir: t.TempDir()}); err != ErrNotFound {
		t.Errorf("LoadFresh on an empty store: err = %v, want ErrNotFound", err)
	}
}

// TestLoadFreshSerializesConcurrentRefreshes is the regression for
// concurrent MCP tool calls in one `oura mcp serve` process: both find the
// access token expired, and without serialization both spend the same
// single-use refresh token. Oura rejects the second exchange with
// invalid_grant, and that caller fails even though the account is fine.
// The fix serializes refresh and re-loads the store after taking the lock,
// so the second caller uses the token the first one already rotated.
func TestLoadFreshSerializesConcurrentRefreshes(t *testing.T) {
	var calls atomic.Int32
	srv := rotatingTokenServer(t, &calls)
	defer srv.Close()
	withRedirectedOAuthHTTP(t, srv)

	dir := t.TempDir()
	if err := (fileStore{dir: dir}).Save(expiredOAuthCreds("r1")); err != nil {
		t.Fatal(err)
	}

	const callers = 4
	var wg sync.WaitGroup
	errs := make([]error, callers)
	tokens := make([]string, callers)
	start := make(chan struct{})
	for i := range callers {
		wg.Go(func() {
			<-start
			// A fresh Store per caller, as every tool call opens its own.
			c, err := LoadFresh(context.Background(), fileStore{dir: dir})
			errs[i], tokens[i] = err, c.AccessToken
		})
	}
	close(start)
	wg.Wait()

	for i := range callers {
		if errs[i] != nil {
			t.Errorf("caller %d: %v", i, errs[i])
		} else if tokens[i] != "fresh-access" {
			t.Errorf("caller %d got access token %q, want fresh-access", i, tokens[i])
		}
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("token endpoint calls = %d, want exactly 1 refresh for %d concurrent callers", n, callers)
	}
	persisted, err := (fileStore{dir: dir}).Load()
	if err != nil {
		t.Fatal(err)
	}
	if persisted.RefreshToken != "r1-rotated" {
		t.Errorf("persisted refresh token = %q, want r1-rotated", persisted.RefreshToken)
	}
}

// TestLoadFreshTypesRefreshFailures lets callers tell "the refresh was
// rejected, re-authorize" apart from "the store could not be read".
func TestLoadFreshTypesRefreshFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer srv.Close()
	withRedirectedOAuthHTTP(t, srv)

	store := fileStore{dir: t.TempDir()}
	if err := store.Save(expiredOAuthCreds("r1")); err != nil {
		t.Fatal(err)
	}
	_, err := LoadFresh(context.Background(), store)
	if _, ok := errors.AsType[*RefreshError](err); !ok {
		t.Fatalf("LoadFresh error = %v (%T), want a *RefreshError", err, err)
	}
}
