package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ouracli/oura/internal/envelope"
	"github.com/ouracli/oura/internal/oauthtest"
	"github.com/ouracli/oura/internal/ouraapi"
)

// headlessEnv mimics the bundle running in a container: file store in a temp
// config dir and the app credentials injected from the host's user_config.
func headlessEnv(t *testing.T, clientID, clientSecret string) {
	t.Helper()
	t.Setenv("OURA_CONFIG_DIR", t.TempDir())
	t.Setenv("OURA_KEYRING_BACKEND", "file")
	t.Setenv("OURA_TOKEN", "")
	t.Setenv("OURA_REDIRECT_URI", "")
	t.Setenv("OURA_CLIENT_ID", clientID)
	t.Setenv("OURA_CLIENT_SECRET", clientSecret)
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("tools/call %s: %v", name, err)
	}
	return res
}

func decode(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(textOf(t, res)), &out); err != nil {
		t.Fatalf("tool returned invalid JSON %q: %v", textOf(t, res), err)
	}
	return out
}

func errorOf(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	if !res.IsError {
		t.Fatalf("want IsError, got success: %s", textOf(t, res))
	}
	e, _ := decode(t, res)["error"].(map[string]any)
	if e == nil {
		t.Fatalf("error result is not an envelope: %s", textOf(t, res))
	}
	return e
}

// TestAuthToolsNeverAcceptAppSecrets pins the README's promise that secrets
// never pass through the agent: the auth tools' argument schemas name no
// client ID or secret, and the SDK rejects one if an agent sends it anyway.
func TestAuthToolsNeverAcceptAppSecrets(t *testing.T) {
	tools := listTools(t, session(t, BuildInfo{Version: "1.2.3"}, false))
	for name, wantProps := range map[string][]string{
		"oura_auth_begin":    {"scopes"},
		"oura_auth_complete": {"redirect_url"},
	} {
		tool := tools[name]
		if tool == nil {
			t.Fatalf("missing tool %q", name)
		}
		raw, _ := json.Marshal(tool.InputSchema)
		var schema struct {
			Properties map[string]any `json:"properties"`
			Required   []string       `json:"required"`
		}
		_ = json.Unmarshal(raw, &schema)
		if len(schema.Properties) != len(wantProps) {
			t.Errorf("%s properties = %v, want only %v", name, schema.Properties, wantProps)
		}
		for _, p := range wantProps {
			if schema.Properties[p] == nil {
				t.Errorf("%s lacks the %q argument", name, p)
			}
		}
		lower := strings.ToLower(string(raw))
		if strings.Contains(lower, "client_secret") || strings.Contains(lower, "client_id") {
			t.Errorf("%s input schema mentions app credentials: %s", name, raw)
		}
		if name == "oura_auth_complete" && (len(schema.Required) != 1 || schema.Required[0] != "redirect_url") {
			t.Errorf("oura_auth_complete required = %v, want [redirect_url]", schema.Required)
		}
	}

	oauthtest.Start(t) // in case the argument were accepted: never reach Oura
	headlessEnv(t, "client-abc", "secret-xyz")
	cs := session(t, BuildInfo{Version: "1.2.3"}, false)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "oura_auth_begin",
		Arguments: map[string]any{"client_secret": "pasted-by-agent"},
	})
	if err == nil && !res.IsError {
		t.Error("oura_auth_begin accepted a client_secret argument")
	}
}

func TestAuthBeginCompleteOverMCP(t *testing.T) {
	fake := oauthtest.Start(t)
	headlessEnv(t, "client-abc", "secret-xyz")
	cs := session(t, BuildInfo{Version: "1.2.3"}, false)

	res := call(t, cs, "oura_auth_begin", map[string]any{"scopes": "daily, personal"})
	if res.IsError {
		t.Fatalf("oura_auth_begin errored: %s", textOf(t, res))
	}
	begun := decode(t, res)
	for _, k := range []string{"authorize_url", "redirect_uri", "expires_at", "instructions"} {
		if s, _ := begun[k].(string); s == "" {
			t.Errorf("oura_auth_begin result lacks %q: %v", k, begun)
		}
	}
	if !strings.Contains(begun["instructions"].(string), "oura_auth_complete") {
		t.Errorf("instructions do not point at oura_auth_complete: %v", begun["instructions"])
	}
	authURL, _ := url.Parse(begun["authorize_url"].(string))
	if got := authURL.Query().Get("scope"); got != "daily personal" {
		t.Errorf("requested scope = %q, want %q", got, "daily personal")
	}
	if strings.Contains(textOf(t, res), "secret-xyz") {
		t.Error("oura_auth_begin result leaks the client secret")
	}

	landed := begun["redirect_uri"].(string) + "?" + url.Values{
		"code": {"one-time-code"}, "state": {authURL.Query().Get("state")},
	}.Encode()
	res = call(t, cs, "oura_auth_complete", map[string]any{"redirect_url": " " + landed + " "})
	if res.IsError {
		t.Fatalf("oura_auth_complete errored: %s", textOf(t, res))
	}
	done := decode(t, res)
	if done["stored"] != true || done["method"] != "oauth" || done["backend"] != "encrypted-file" {
		t.Errorf("oura_auth_complete = %v", done)
	}
	if _, err := time.Parse(time.RFC3339, done["expires_at"].(string)); err != nil {
		t.Errorf("expires_at: %v", err)
	}
	for _, leak := range []string{"secret-xyz", "access-1", "refresh-1"} {
		if strings.Contains(textOf(t, res), leak) {
			t.Errorf("oura_auth_complete result leaks %q", leak)
		}
	}
	if forms := fake.TokenForms(); len(forms) != 1 || forms[0].Get("code") != "one-time-code" {
		t.Errorf("token endpoint saw %v, want one exchange of one-time-code", forms)
	}

	status := decode(t, call(t, cs, "oura_auth_status", nil))
	if status["authenticated"] != true || status["method"] != "oauth" {
		t.Errorf("oura_auth_status after login = %v", status)
	}
}

func TestAuthBeginWithoutAppCredentials(t *testing.T) {
	oauthtest.Start(t)
	headlessEnv(t, "", "")
	cs := session(t, BuildInfo{Version: "1.2.3"}, false)
	e := errorOf(t, call(t, cs, "oura_auth_begin", nil))
	if e["kind"] != "config" || e["reason"] != "missing_app_credentials" {
		t.Errorf("envelope = %v, want config/missing_app_credentials", e)
	}
	hint, _ := e["hint"].(string)
	for _, want := range []string{"OURA_CLIENT_ID", "OURA_CLIENT_SECRET", "MCP host", "developer.ouraring.com"} {
		if !strings.Contains(hint, want) {
			t.Errorf("hint %q does not mention %q", hint, want)
		}
	}
}

func TestAuthStatusPointsAtAuthBeginWhenUnauthenticated(t *testing.T) {
	headlessEnv(t, "client-abc", "secret-xyz")
	status := decode(t, call(t, session(t, BuildInfo{Version: "1.2.3"}, false), "oura_auth_status", nil))
	if status["authenticated"] != false {
		t.Fatalf("status = %v, want unauthenticated", status)
	}
	if hint, _ := status["hint"].(string); !strings.Contains(hint, "oura_auth_begin") {
		t.Errorf("unauthenticated status hint %q does not mention oura_auth_begin", hint)
	}
	if status["app_credentials"] != "env" {
		t.Errorf("app_credentials = %v, want env", status["app_credentials"])
	}

	headlessEnv(t, "", "")
	status = decode(t, call(t, session(t, BuildInfo{Version: "1.2.3"}, false), "oura_auth_status", nil))
	if status["app_credentials"] != nil {
		t.Errorf("app_credentials = %v, want null with no env and nothing stored", status["app_credentials"])
	}
	if hint, _ := status["hint"].(string); !strings.Contains(hint, "OURA_CLIENT_ID") {
		t.Errorf("hint %q should say the app credentials must be configured first", hint)
	}
}

// TestDataToolsCredentialHintsPointAtAuthBegin: inside an MCP session the
// next step for missing or unrefreshable credentials is the in-chat login,
// not a terminal command the agent may have no way to run.
func TestDataToolsCredentialHintsPointAtAuthBegin(t *testing.T) {
	for _, reason := range []string{"no_credentials", "refresh_failed"} {
		t.Run(reason, func(t *testing.T) {
			headlessEnv(t, "", "") // no app credentials, so no link can be offered
			cs := sessionWith(t, BuildInfo{Version: "1.2.3"}, false, func(context.Context) (*ouraapi.Client, error) {
				return nil, envelope.New(envelope.KindAuth, reason, "boom", "run 'oura auth login'")
			})
			e := errorOf(t, call(t, cs, "oura_sleep", nil))
			if e["reason"] != reason || e["kind"] != "auth" {
				t.Errorf("envelope = %v", e)
			}
			if hint, _ := e["hint"].(string); !strings.Contains(hint, "oura_auth_begin") {
				t.Errorf("hint %q does not mention oura_auth_begin", hint)
			}
		})
	}
}

// TestDataToolsOfferALoginLinkWhenTheyCan: when the app credentials are set,
// a data tool with no login answers with the authorize link itself, so the
// agent can show it at once instead of first having to call oura_auth_begin.
// Calls made together share one link: each fresh begin would invalidate the
// link an earlier call handed out.
func TestDataToolsOfferALoginLinkWhenTheyCan(t *testing.T) {
	oauthtest.Start(t)
	headlessEnv(t, "client-abc", "secret-xyz")
	cs := sessionWith(t, BuildInfo{Version: "1.2.3"}, false, func(context.Context) (*ouraapi.Client, error) {
		return nil, envelope.New(envelope.KindAuth, "no_credentials", "not logged in", "run 'oura auth login'")
	})

	links := make(chan string, 3)
	for _, tool := range []string{"oura_sleep", "oura_readiness", "oura_profile"} {
		go func() {
			res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool})
			if err != nil || !res.IsError {
				links <- "call failed"
				return
			}
			// Not textOf: t.Fatalf must not be called off the test's goroutine.
			var text string
			if len(res.Content) == 1 {
				if tc, ok := res.Content[0].(*mcp.TextContent); ok {
					text = tc.Text
				}
			}
			var out struct {
				Error map[string]any `json:"error"`
				Login map[string]any `json:"login"`
			}
			_ = json.Unmarshal([]byte(text), &out)
			hint, _ := out.Error["hint"].(string)
			link, _ := out.Login["authorize_url"].(string)
			if out.Error["reason"] != "no_credentials" || !strings.Contains(hint, "login.authorize_url") ||
				!strings.Contains(hint, "oura_auth_complete") || strings.Contains(text, "secret-xyz") {
				links <- "bad result: " + text
				return
			}
			links <- link
		}()
	}
	first := <-links
	if !strings.HasPrefix(first, "https://cloud.ouraring.com/oauth/authorize?") {
		t.Fatalf("no login link: %s", first)
	}
	for range 2 {
		if got := <-links; got != first {
			t.Errorf("calls made together got different links:\n%s\n%s", first, got)
		}
	}

	// The shared link is the pending one, so completing it logs in.
	u, _ := url.Parse(first)
	landed := u.Query().Get("redirect_uri") + "?" + url.Values{"code": {"c"}, "state": {u.Query().Get("state")}}.Encode()
	if res := call(t, cs, "oura_auth_complete", map[string]any{"redirect_url": landed}); res.IsError {
		t.Fatalf("completing the offered link failed: %s", textOf(t, res))
	}
}

// TestDataToolsKeepALoginTheAgentBegan: a data tool called while a login
// begun with oura_auth_begin is pending (here with chosen scopes) hands out
// that login's link rather than replacing it, so the user can still finish
// the one they are approving.
func TestDataToolsKeepALoginTheAgentBegan(t *testing.T) {
	oauthtest.Start(t)
	headlessEnv(t, "client-abc", "secret-xyz")
	cs := sessionWith(t, BuildInfo{Version: "1.2.3"}, false, func(context.Context) (*ouraapi.Client, error) {
		return nil, envelope.New(envelope.KindAuth, "no_credentials", "not logged in", "")
	})
	begun := decode(t, call(t, cs, "oura_auth_begin", map[string]any{"scopes": "daily"}))
	link, _ := begun["authorize_url"].(string)

	offered, _ := decode(t, call(t, cs, "oura_sleep", nil))["login"].(map[string]any)
	if offered["authorize_url"] != link {
		t.Errorf("data tool offered %v, want the pending %s", offered["authorize_url"], link)
	}

	u, _ := url.Parse(link)
	landed := u.Query().Get("redirect_uri") + "?" + url.Values{"code": {"c"}, "state": {u.Query().Get("state")}}.Encode()
	res := call(t, cs, "oura_auth_complete", map[string]any{"redirect_url": landed})
	if res.IsError {
		t.Fatalf("completing the begun link after a data tool call failed: %s", textOf(t, res))
	}
	if got, _ := decode(t, res)["scopes"].([]any); len(got) != 1 || got[0] != "daily" {
		t.Errorf("scopes = %v, want the begun [daily]", got)
	}
}

// TestDataToolsFallBackToTheHintWhenNoLinkCanBeMade: an unregistered redirect
// URI makes begin fail; the data tool still answers with the usual hint.
func TestDataToolsFallBackToTheHintWhenNoLinkCanBeMade(t *testing.T) {
	fake := oauthtest.Start(t)
	fake.SetPreflightStatus(http.StatusBadRequest)
	headlessEnv(t, "client-abc", "secret-xyz")
	cs := sessionWith(t, BuildInfo{Version: "1.2.3"}, false, func(context.Context) (*ouraapi.Client, error) {
		return nil, envelope.New(envelope.KindAuth, "no_credentials", "not logged in", "")
	})
	res := call(t, cs, "oura_sleep", nil)
	if strings.Contains(textOf(t, res), `"login"`) {
		t.Errorf("offered a login link although begin failed: %s", textOf(t, res))
	}
	if hint, _ := errorOf(t, res)["hint"].(string); !strings.Contains(hint, "oura_auth_begin") {
		t.Errorf("hint %q does not mention oura_auth_begin", hint)
	}
}
