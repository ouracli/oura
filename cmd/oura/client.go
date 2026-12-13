package main

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/ouracli/oura/internal/cliauth"
	"github.com/ouracli/oura/internal/envelope"
	"github.com/ouracli/oura/internal/ouraapi"
)

// apiClient builds the ouraapi.Client for a data command, resolving
// credentials in precedence order: --sandbox short-circuits to the
// credential-free sandbox; otherwise the explicit --token flag wins, then the
// OURA_TOKEN env var; otherwise stored credentials are loaded and, for OAuth,
// refreshed (rotation-safe) when expired or near expiry. With nothing available
// it returns a KindAuth envelope pointing at the ways to get credentials.
func apiClient(ctx context.Context) (*ouraapi.Client, error) {
	timeout := time.Duration(globals.timeout) * time.Second
	if globals.sandbox {
		return ouraapi.NewSandbox(timeout), nil
	}
	if globals.token != "" {
		return ouraapi.New(globals.token, timeout), nil
	}
	if t := os.Getenv("OURA_TOKEN"); t != "" {
		return ouraapi.New(t, timeout), nil
	}

	// LoadFresh refreshes (rotation-safe, serialized process-wide) when the
	// OAuth access token is expired or near expiry.
	creds, err := cliauth.LoadFresh(ctx, cliauth.Open(cliauth.ConfigDir()))
	if err != nil {
		if errors.Is(err, cliauth.ErrNotFound) {
			return nil, envelope.New(envelope.KindAuth, "no_credentials",
				"no Oura credentials are configured",
				"run 'oura auth login', set OURA_TOKEN, or use --sandbox for fake data")
		}
		if _, ok := errors.AsType[*cliauth.RefreshError](err); ok {
			return nil, envelope.New(envelope.KindAuth, "refresh_failed",
				err.Error(), "run 'oura auth login' to re-authorize")
		}
		return nil, envelope.New(envelope.KindConfig, "credential_load",
			err.Error(), "run 'oura doctor'")
	}

	if creds.AccessToken == "" {
		return nil, envelope.New(envelope.KindAuth, "no_credentials",
			"stored credentials contain no access token",
			"run 'oura auth login', set OURA_TOKEN, or use --sandbox for fake data")
	}
	return ouraapi.New(creds.AccessToken, timeout), nil
}

// storedAuthSummary reports whether the tool currently has usable credentials
// and by which method, without touching the network. root.go uses it for the
// bare-`oura` welcome object.
func storedAuthSummary() (authed bool, method string) {
	if globals.token != "" {
		return true, "flag"
	}
	if os.Getenv("OURA_TOKEN") != "" {
		return true, "env"
	}
	creds, err := cliauth.Open(cliauth.ConfigDir()).Load()
	if err != nil || creds.AccessToken == "" {
		return false, ""
	}
	return true, string(creds.Method)
}
