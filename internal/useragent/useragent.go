// Package useragent identifies ouracli to Oura. Since OpenAPI 1.44 Oura
// requires every request to carry a User-Agent naming the application and may
// reject requests without one, so Go's default value is not good enough.
package useragent

import "net/http"

// version is set once by main, before any request is made.
var version = "dev"

// SetVersion records the build version reported in the User-Agent.
func SetVersion(v string) {
	if v != "" {
		version = v
	}
}

// String returns the User-Agent value, e.g.
// "ouracli/1.2.3 (+https://github.com/ouracli/oura)".
func String() string {
	return "ouracli/" + version + " (+https://github.com/ouracli/oura)"
}

// Set puts the User-Agent on an outgoing request.
func Set(req *http.Request) {
	req.Header.Set("User-Agent", String())
}
