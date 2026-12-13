# MCP server

`oura mcp serve` runs a [Model Context Protocol](https://modelcontextprotocol.io)
server on stdio, built with the official
[`modelcontextprotocol/go-sdk`](https://github.com/modelcontextprotocol/go-sdk).
It registers one tool per entry in `internal/ouraapi/endpoints.go` — the same
registry that generates the `oura` cobra commands and the `oura schema`
manifest — plus the auth tools `oura_auth_status`, `oura_auth_begin` and
`oura_auth_complete`, and `oura_version`. Because all three
surfaces are generated from the same list, the tool set below can never drift
from what the CLI supports; regenerate it yourself at any time with
`oura mcp serve` and a `tools/list` call (see the bottom of this file), or by
reading `internal/ouraapi/endpoints.go` directly.

Add `--sandbox` to the serve command to route every tool call to Oura's
credential-free sandbox environment instead of the real API — handy for
trying the server with zero setup.

```sh
oura mcp serve             # real API, needs credentials (stored, OURA_TOKEN, or log in from the chat)
oura mcp serve --sandbox   # fake data, no credentials needed
```

stdout is owned entirely by the MCP transport once `serve` starts; human
progress (e.g. the startup banner) goes to stderr.


## MCP Registry and the bundle

It is listed in the official [MCP Registry](https://registry.modelcontextprotocol.io)
as `io.github.ouracli/oura`, and each release carries an MCP bundle
(`oura_X.Y.Z.mcpb`) for clients that install bundles, such as Claude Desktop
(Settings, Extensions, "Install extension"). The bundle contains its own copy
of `oura`. When installed it asks for the client ID and client secret of your
Oura app (`user_config.client_id`, and `user_config.client_secret` marked
sensitive) and passes them to the server as `OURA_CLIENT_ID` and
`OURA_CLIENT_SECRET`; then log in from the chat (below).

How it is built and published:

- `scripts/build-mcpb.sh` packs `oura_X.Y.Z.mcpb` during the GoReleaser run
  (the `universal_binaries` post hook). It holds a universal macOS binary, a
  Windows amd64 binary, and Linux amd64 and arm64 binaries behind
  `mcpb/launch-linux.sh`, because a bundle manifest can pick a command per
  operating system but not per CPU.
- `mcpb/manifest.json` lists the tools; a test fails if that list and the
  server's disagree. It and `server.json` are committed with version `0.0.0`;
  the release fills in the version, download URL and SHA-256
  (`scripts/mcp-server-json.sh`).
- `.github/workflows/publish-mcp.yml` publishes to the registry with GitHub
  OIDC, so no token is stored. `release.yml` calls it after GoReleaser; it can
  also be run by hand: `gh workflow run publish-mcp.yml -f tag=vX.Y.Z`.

## Logging in from the chat (headless hosts)

`oura auth login` needs a browser on the machine running oura that can reach
a loopback listener there. A server hosted headless (say, a container that
runs MCP bundles and exposes them over HTTP) has neither, and the person
using it is on another device. The paste-back flow covers that case.

**Setup, once:**

1. Create an OAuth app at <https://developer.ouraring.com/> and register the
   redirect URI `http://localhost:8989/callback` on it, exactly. (Use
   another URI by setting `OURA_REDIRECT_URI` on the server and registering
   that one instead.) The page never has to load; only its address matters.
2. Give the server the app's credentials as environment variables:
   `OURA_CLIENT_ID` and `OURA_CLIENT_SECRET`. For the bundle, that means
   filling in the client ID and secret fields in the MCP host's settings for
   this server. Nothing else reads them: no tool accepts a client ID or
   secret as an argument, so the secret never enters the agent's context.

**Flow:**

1. The agent calls `oura_auth_begin` (optional `scopes`, comma or space
   separated; omit for all). The server saves a pending record and returns
   the link plus instructions to relay.
2. The user opens `authorize_url` on any device and approves. The browser
   is sent to `http://localhost:8989/callback?code=...&state=...`, which
   fails to load. That is expected.
3. The user copies the full address from the address bar into the chat, and
   the agent calls `oura_auth_complete` with it as `redirect_url` within 15
   minutes. The server checks the state, exchanges the code, and stores the
   tokens (and the app credentials, so refresh keeps working if the env vars
   are later removed) in the OS keyring or, in a container, the encrypted
   file under the config dir.

Example exchange:

```json
→ {"name":"oura_auth_begin","arguments":{"scopes":"daily personal"}}
← {"authorize_url":"https://cloud.ouraring.com/oauth/authorize?client_id=...&redirect_uri=http%3A%2F%2Flocalhost%3A8989%2Fcallback&response_type=code&scope=daily+personal&state=Pl4h...","redirect_uri":"http://localhost:8989/callback","expires_at":"2026-12-13T02:45:58Z","instructions":"Ask the user to open authorize_url in a web browser on any device (phone or laptop), sign in to Oura and approve access. Oura then sends the browser to http://localhost:8989/callback?code=...; that page will fail to load, which is expected (nothing is listening there). Ask the user to copy the full address from the browser's address bar and give it to you, then call oura_auth_complete with that address as redirect_url. ..."}
→ {"name":"oura_auth_complete","arguments":{"redirect_url":"http://localhost:8989/callback?code=Xy...&state=Pl4h..."}}
← {"backend":"encrypted-file","expires_at":"2026-12-14T02:40:12Z","method":"oauth","scopes":["daily","personal"],"stored":true}
```

Failures are envelopes like every other tool's. The ones specific to this
flow:

| reason | kind | meaning |
|---|---|---|
| `missing_app_credentials` | `config` | neither `OURA_CLIENT_ID`/`OURA_CLIENT_SECRET` nor stored credentials provide the app credentials; set them in the host's settings |
| `redirect_uri_not_registered` | `config` | Oura rejected the redirect URI up front; register it on the app |
| `invalid_redirect_uri` | `config` | `OURA_REDIRECT_URI` is not an absolute http(s) URL |
| `no_pending_authorization` | `auth` | `oura_auth_complete` without a prior `oura_auth_begin` (or after it already succeeded) |
| `authorization_expired` | `auth` | more than 15 minutes since `oura_auth_begin` |
| `state_mismatch` | `auth` | the address is from a different or older attempt; use the newest link |
| `authorization_denied` | `auth` | the user clicked Deny |
| `invalid_redirect_url` | `usage` | the pasted text is not a redirect address with a code |
| `app_credentials_changed` | `config` | the client ID changed between begin and complete |
| `oauth_failed` | `auth` | Oura refused the code (single-use, expires within minutes) or the client secret |

**Offered without asking.** The agent does not have to know about step 1.
When the app credentials are configured, a data tool called without a usable
login (`no_credentials` or `refresh_failed`) answers with the same login
`oura_auth_begin` would return, under a `login` key next to the error, so the
first failed call already carries the link to show the user:

```json
{"error":{"kind":"auth","code":2,"reason":"no_credentials","message":"...","hint":"the user is not logged in to Oura: show them login.authorize_url and follow login.instructions ..."},
 "login":{"authorize_url":"https://cloud.ouraring.com/oauth/authorize?...","redirect_uri":"http://localhost:8989/callback","expires_at":"...","instructions":"..."}}
```

A data tool never replaces a login in flight: while a pending login for
the same app has not expired, its link is handed out again, whatever scopes
it asked for, so tools called together get the same link and a login begun
with `oura_auth_begin` keeps working while the user approves it. Without app credentials, or if the link
cannot be made (for example the redirect URI is not registered), the error
carries only the hint pointing at `oura_auth_begin`.

**Security notes.** The client secret only ever comes from the server's
environment or its encrypted store. The authorization code does pass
through the agent, but it is single-use, expires within minutes, and cannot
be exchanged without the client secret. The `state` is 32 random bytes,
saved only on the server (`oauth-pending.json` in the config dir, mode
`0600`, no secrets), and checked before anything else in the pasted address
is trusted; a new `oura_auth_begin` replaces the previous attempt (a link
offered with a data tool's error reuses a pending one instead, see above).

The same flow exists on the CLI as `oura auth begin` and
`oura auth complete <redirect-url>` (or `-` to read the address from stdin).

## Result and error shape

Every tool returns a single `text` content block. On success it's the raw
Oura JSON (the `{"data":[...],"next_token":...}` envelope for collections, or
a bare object for `oura_profile`/`oura_auth_status`). On failure it's the
same envelope the CLI prints to stdout, with `isError: true` set on the
result so a model sees the failure and can self-correct:

```json
{"content":[{"type":"text","text":"{\"error\":{\"kind\":\"auth\",\"code\":2,\"reason\":\"no_credentials\",\"message\":\"no Oura credentials are configured\",\"hint\":\"call oura_auth_begin to log in from this chat (needs OURA_CLIENT_ID and OURA_CLIENT_SECRET set in the MCP host's settings for this server), or run 'oura auth login' in a terminal on the server's machine; set OURA_TOKEN, or use --sandbox for fake data\"}}"}],"isError":true}
```

That is the shape without app credentials; with them, a `login` object
rides next to `error`, as described under the paste-back login.

See `AGENTS.md` / `README.md` for the full `.error.kind` → exit-code →
reaction table; it applies identically here.

## Tool list

Every data tool accepts a subset of these arguments, depending on the
endpoint's parameter style (shown per tool below):

| arg | meaning |
|---|---|
| `start_date` / `end_date` | `YYYY-MM-DD`; default window 7 days ago through tomorrow. **`end_date` is exclusive on several endpoints** (activity, sleep periods, workouts) — to get day D pass `end_date` of D+1 and filter on `day`; `start_date=end_date` returns nothing there |
| `start_datetime` / `end_datetime` | RFC3339, e.g. `2026-07-01T00:00:00Z` |
| `latest` | bool — only the single most recent sample (datetime-series tools only) |
| `next_token` | pagination cursor from a previous call's response |
| `fields` | comma-separated field projection; each tool's description lists its valid names, and unknown names are rejected client-side (the API would silently ignore them and return full documents) |

| tool | endpoint | args | notes |
|---|---|---|---|
| `oura_sleep` | `daily_sleep` | date range + fields | |
| `oura_sleep_periods` | `sleep` | date range + fields | |
| `oura_sleep_time` | `sleep_time` | date range + fields | |
| `oura_activity` | `daily_activity` | date range + fields | |
| `oura_readiness` | `daily_readiness` | date range + fields | |
| `oura_stress` | `daily_stress` | date range + fields | |
| `oura_resilience` | `daily_resilience` | date range (no `fields`) | the API accepts but ignores a projection here, so the tool rejects one |
| `oura_spo2` | `daily_spo2` | date range + fields | |
| `oura_cardio_age` | `daily_cardiovascular_age` | date range + fields | |
| `oura_vo2max` | `vO2_max` | date range + fields | |
| `oura_heartrate` | `heartrate` | datetime range + `latest` + fields | |
| `oura_battery` | `ring_battery_level` | datetime range + `latest` + fields | |
| `oura_workouts` | `workout` | date range + fields | |
| `oura_sessions` | `session` | date range + fields | |
| `oura_tags` | `enhanced_tag` | date range + fields | |
| `oura_tags_legacy` | `tag` | date range + fields | deprecated — prefer `oura_tags` |
| `oura_rest_mode` | `rest_mode_period` | date range + fields | |
| `oura_ring` | `ring_configuration` | `next_token` + `fields` only | no date window |
| `oura_profile` | `personal_info` | none | bare object, not a collection; **no sandbox route** |
| `oura_auth_status` | — | none | reports auth method/backend/scopes/expiry, `app_credentials` (`env`/`stored`/null) and a `hint` when unauthenticated; no secrets, no network call |
| `oura_auth_begin` | — | `scopes` (optional) | starts the paste-back login; returns `authorize_url`, `redirect_uri`, `expires_at`, `instructions` |
| `oura_auth_complete` | — | `redirect_url` (required) | finishes it; returns `stored`, `backend`, `method`, `scopes`, `expires_at` |
| `oura_version` | — | none | reports the build serving this session: version, commit, build date, sandbox flag; no network call |

Every tool's `description` (visible via `tools/list`) is generated from the
endpoint's `Short` summary plus a parameter guide, so a client that only
reads tool descriptions still has enough to call it correctly without this
file.

## Example: `tools/list` and `tools/call`

Piping raw JSON-RPC at `oura mcp serve --sandbox` (as an MCP client library
would over stdio) — request an initialize handshake, then list tools, then
call one:

```json
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"probe","version":"0.0.1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"oura_sleep","arguments":{"start_date":"2026-07-01","end_date":"2026-07-02"}}}
```

produces, among the `tools/list` results, this entry for `oura_sleep`:

```json
{
  "name": "oura_sleep",
  "description": "Daily sleep score (0-100) with contributor breakdown: deep sleep, REM, latency, efficiency, restfulness, and timing. Params: start_date/end_date (YYYY-MM-DD; default window 7 days ago through tomorrow; CAUTION: end_date is EXCLUSIVE on several endpoints — to get day D use end_date of D+1, never start_date=end_date), next_token to paginate, fields to project columns. Valid fields: contributors, day, id, score, timestamp.",
  "inputSchema": {
    "type": "object",
    "properties": {
      "start_date": {"type": "string", "description": "start date YYYY-MM-DD (default: 7 days ago)"},
      "end_date": {"type": "string", "description": "end date YYYY-MM-DD (default: tomorrow). CAUTION: end_date is EXCLUSIVE on several endpoints (activity, sleep periods, workouts) — to get day D pass end_date of D+1; start_date=end_date returns nothing there"},
      "next_token": {"type": "string", "description": "pagination cursor: pass a previous response's next_token to fetch the next page"},
      "fields": {"type": "string", "description": "comma-separated field projection; valid names are listed in this tool's description"}
    },
    "additionalProperties": false
  }
}
```

and the `tools/call` on `oura_sleep` returns:

```json
{
  "content": [
    {
      "type": "text",
      "text": "{\"data\":[{\"id\":\"daily_sleep-0-2026-7-1\",\"contributors\":{\"deep_sleep\":70,\"efficiency\":80,\"latency\":90,\"rem_sleep\":60,\"restfulness\":70,\"timing\":80,\"total_sleep\":90},\"day\":\"2026-07-01\",\"score\":80,\"timestamp\":\"2026-07-01T00:00:00.000+00:00\"}],\"next_token\":null}"
    }
  ]
}
```

## Registering with a client

```sh
claude mcp add oura -- oura mcp serve
claude mcp add oura-sandbox -- oura mcp serve --sandbox
```

or in `claude_desktop_config.json`:

```json
{
  "mcpServers": {
    "oura": {
      "command": "oura",
      "args": ["mcp", "serve"]
    }
  }
}
```

To log in from the chat instead of a terminal, give the server the app
credentials in its environment:

```json
{
  "mcpServers": {
    "oura": {
      "command": "oura",
      "args": ["mcp", "serve"],
      "env": {
        "OURA_CLIENT_ID": "your-client-id",
        "OURA_CLIENT_SECRET": "your-client-secret"
      }
    }
  }
}
```
