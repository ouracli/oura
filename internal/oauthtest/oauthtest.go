// Package oauthtest fakes Oura's OAuth endpoints for tests in packages that
// drive the cliauth flows from the outside (authflow, the MCP server, the
// CLI). It swaps http.DefaultTransport, which cliauth's OAuth clients use,
// for one that routes cloud.ouraring.com and api.ouraring.com to an httptest
// server and refuses every other host, so no test can reach the real network.
// It is imported only by _test.go files.
package oauthtest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// Server is a fake Oura authorize + token endpoint.
type Server struct {
	mu              sync.Mutex
	preflightStatus int
	tokenStatus     int
	tokenForms      []url.Values
	issued          int
}

// Start installs the fake for the duration of t. Tests using it must not run
// in parallel with other tests that make HTTP requests.
func Start(t testing.TB) *Server {
	t.Helper()
	s := &Server{preflightStatus: http.StatusFound, tokenStatus: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	target, _ := url.Parse(srv.URL)
	orig := http.DefaultTransport
	http.DefaultTransport = router{target: target, next: orig}
	t.Cleanup(func() {
		http.DefaultTransport = orig
		srv.Close()
	})
	return s
}

// SetPreflightStatus sets the authorize endpoint's answer: 302 (default) for a
// well-formed request, 400 to simulate an unregistered redirect URI.
func (s *Server) SetPreflightStatus(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.preflightStatus = code
}

// SetTokenStatus makes the token endpoint fail with code (default 200).
func (s *Server) SetTokenStatus(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokenStatus = code
}

// TokenForms returns the form of every token-endpoint request so far.
func (s *Server) TokenForms() []url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]url.Values(nil), s.tokenForms...)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Oura may reject requests that do not name the application, so the fake
	// always does.
	if !strings.HasPrefix(r.UserAgent(), "ouracli/") {
		http.Error(w, "missing application User-Agent, got "+r.UserAgent(), http.StatusForbidden)
		return
	}
	switch {
	case r.Host == "cloud.ouraring.com" && r.URL.Path == "/oauth/authorize":
		if s.preflightStatus == http.StatusFound {
			w.Header().Set("Location", "/user/sign-in")
		}
		w.WriteHeader(s.preflightStatus)
	case r.Host == "api.ouraring.com" && r.URL.Path == "/oauth/token":
		// Parsed by hand rather than with Request.ParseForm: this package is
		// part of ./..., and govulncheck would otherwise trace production
		// HTTP servers into ParseForm through this handler.
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		s.tokenForms = append(s.tokenForms, form)
		if s.tokenStatus != http.StatusOK {
			w.WriteHeader(s.tokenStatus)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		s.issued++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token_type":    "bearer",
			"access_token":  fmt.Sprintf("access-%d", s.issued),
			"expires_in":    86400,
			"refresh_token": fmt.Sprintf("refresh-%d", s.issued),
		})
	default:
		http.Error(w, "unexpected request "+r.Host+r.URL.Path, http.StatusNotFound)
	}
}

type router struct {
	target *url.URL
	next   http.RoundTripper
}

func (rt router) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.URL.Host {
	case "cloud.ouraring.com", "api.ouraring.com":
	default:
		return nil, fmt.Errorf("oauthtest: refusing request to unexpected host %q", req.URL.Host)
	}
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	clone.Host = req.URL.Host // the handler routes on the original host
	return rt.next.RoundTrip(clone)
}
