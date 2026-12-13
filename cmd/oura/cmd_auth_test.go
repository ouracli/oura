package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ouracli/oura/internal/envelope"
	"github.com/ouracli/oura/internal/oauthtest"
)

// runOura executes the real command tree with args, feeding stdin, and
// returns what it wrote to stdout plus the error main() would render.
func runOura(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	out, err := os.CreateTemp(dir, "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close() // closed before TempDir cleanup, which Windows requires
	in, err := os.CreateTemp(dir, "stdin")
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if _, err := in.WriteString(stdin); err != nil {
		t.Fatal(err)
	}
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	origOut, origIn := os.Stdout, os.Stdin
	os.Stdout, os.Stdin = out, in
	defer func() { os.Stdout, os.Stdin = origOut, origIn }()

	root := newRootCmd()
	root.SetArgs(args)
	runErr := root.Execute()

	b, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(b), runErr
}

func cliHeadless(t *testing.T, clientID, clientSecret string) {
	t.Helper()
	t.Setenv("OURA_CONFIG_DIR", t.TempDir())
	t.Setenv("OURA_KEYRING_BACKEND", "file")
	t.Setenv("OURA_REDIRECT_URI", "")
	t.Setenv("OURA_CLIENT_ID", clientID)
	t.Setenv("OURA_CLIENT_SECRET", clientSecret)
}

func TestAuthBeginAndCompleteCLI(t *testing.T) {
	for _, viaStdin := range []bool{false, true} {
		name := "url argument"
		if viaStdin {
			name = "url on stdin"
		}
		t.Run(name, func(t *testing.T) {
			oauthtest.Start(t)
			cliHeadless(t, "client-abc", "secret-xyz")

			stdout, err := runOura(t, "", "auth", "begin", "--scopes", "daily,personal")
			if err != nil {
				t.Fatalf("auth begin: %v", err)
			}
			var begun map[string]string
			if err := json.Unmarshal([]byte(stdout), &begun); err != nil {
				t.Fatalf("auth begin stdout is not one JSON object: %q", stdout)
			}
			if !strings.Contains(begun["instructions"], "oura auth complete") {
				t.Errorf("instructions %q do not name 'oura auth complete'", begun["instructions"])
			}
			authURL, _ := url.Parse(begun["authorize_url"])
			if authURL.Query().Get("scope") != "daily personal" {
				t.Errorf("authorize_url scope = %q", authURL.Query().Get("scope"))
			}
			landed := begun["redirect_uri"] + "?" + url.Values{
				"code": {"c"}, "state": {authURL.Query().Get("state")},
			}.Encode()

			args, stdin := []string{"auth", "complete", landed}, ""
			if viaStdin {
				args, stdin = []string{"auth", "complete", "-"}, landed+"\n"
			}
			stdout, err = runOura(t, stdin, args...)
			if err != nil {
				t.Fatalf("auth complete: %v", err)
			}
			var done map[string]any
			if err := json.Unmarshal([]byte(stdout), &done); err != nil {
				t.Fatalf("auth complete stdout is not one JSON object: %q", stdout)
			}
			if done["stored"] != true || done["method"] != "oauth" {
				t.Errorf("auth complete = %v", done)
			}
		})
	}
}

func TestAuthBeginCLIWithoutAppCredentials(t *testing.T) {
	oauthtest.Start(t)
	cliHeadless(t, "", "")
	stdout, err := runOura(t, "", "auth", "begin")
	var e *envelope.Error
	if !errors.As(err, &e) || e.Reason != "missing_app_credentials" || e.Code != envelope.ExitConfig {
		t.Fatalf("err = %v, want config/missing_app_credentials", err)
	}
	if stdout != "" {
		t.Errorf("stdout = %q; main() writes the envelope, the command must not", stdout)
	}
}

func TestAuthCompleteCLIRequiresTheURL(t *testing.T) {
	cliHeadless(t, "client-abc", "secret-xyz")
	_, err := runOura(t, "", "auth", "complete")
	var e *envelope.Error
	if !errors.As(classifyCobraError(err), &e) || e.Kind != envelope.KindUsage {
		t.Fatalf("err = %v, want a usage envelope", err)
	}
	_, err = runOura(t, "   \n", "auth", "complete", "-")
	if !errors.As(err, &e) || e.Reason != "invalid_redirect_url" {
		t.Fatalf("empty stdin: err = %v, want usage/invalid_redirect_url", err)
	}
}

func TestAuthBeginCompleteInSchema(t *testing.T) {
	auth := describeCommand(findCommand(newRootCmd(), "auth"))
	byName := map[string]schemaCommand{}
	for _, c := range auth.Commands {
		byName[c.Name] = c
	}
	for _, want := range []string{"login", "status", "logout", "begin", "complete"} {
		if _, ok := byName[want]; !ok {
			t.Errorf("auth schema lacks %q", want)
		}
	}

	begin := byName["begin"]
	if begin.Stdout != "json" || !slices.Equal(begin.ExitCodes, []int{0, 3, 4}) || len(begin.Args) != 0 {
		t.Errorf("begin schema = %+v", begin)
	}
	var flags []string
	for _, f := range begin.Flags {
		flags = append(flags, f.Name)
	}
	if !slices.Equal(flags, []string{"scopes"}) {
		t.Errorf("begin flags = %v, want only scopes (app credentials come from env or the store)", flags)
	}

	complete := byName["complete"]
	if complete.Stdout != "json" || !slices.Equal(complete.ExitCodes, []int{0, 2, 3, 4}) {
		t.Errorf("complete schema = %+v", complete)
	}
	if len(complete.Args) != 1 || complete.Args[0] != (schemaArg{Name: "redirect-url", Required: true}) {
		t.Errorf("complete args = %+v, want one required redirect-url", complete.Args)
	}
	if len(complete.Flags) != 0 {
		t.Errorf("complete flags = %+v, want none", complete.Flags)
	}
}
