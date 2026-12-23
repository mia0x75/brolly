# Interfaces

## REST API


??? abstract "OpenAPI specification"

    ```yaml
    --8<-- "api/openapi.yaml"
    ```

The HTTPS management listener (`ports.admin`) provides the REST API. The public
HTTP, HTTPS and HTTP/3 DoH listeners do not expose it. You can download the
[OpenAPI YAML](api/openapi.yaml) interface specification.

You can also browse the interactive API documentation (RapiDoc) documentation [online](rapidoc.html).

### Authentication

Configure the single administrator with `brolly auth --username admin`
([configuration details](configuration.md#management-authentication)). Open
`https://<brolly-host>:<admin-port>/login/` to log in; the dashboard is at `/`
on the same HTTPS origin. Use a trusted certificate matching this hostname/IP.

`GET /api/login` returns `enabled` and `authenticated` booleans without
exporting any credential. `authenticated` indicates a valid browser Cookie
session; it is false without one, including when authentication is disabled.

`POST /api/login` accepts `application/json` with `username` and `password`.
CLI clients keep the default response: `200` with `token` and `expiresAt`.
Use `Authorization: Bearer <token>` for subsequent API and debug requests.
This login does not set a browser Cookie. Wrong usernames and passwords both
return `401 invalid credentials`.

The dashboard uses the same login endpoint with `X-Brolly-Session: cookie`
and `X-Brolly-CSRF: 1`. Success returns `204` and sets
`__Host-brolly_session` with Secure, HttpOnly, SameSite=Strict and Path=/;
Domain, Expires and Max-Age are absent. The browser automatically sends this
Cookie for page, API and debug requests. The UI never receives or stores the
session secret. New tabs share the browser session. Session restoration may
preserve the Cookie, so closing a browser is not a guaranteed logout.

Cookie-authenticated API/debug writes require `X-Brolly-CSRF: 1`; GET, HEAD
and OPTIONS are read-only. This fixed custom header, strict Origin/Fetch
Metadata validation, and the absence of CORS authorization prevent cross-origin
form submissions from acting as authenticated browser writes. Same-site requests
from a different origin are also rejected. An explicit Authorization header
selects Bearer validation; an invalid header never falls back to a Cookie.
Cookie session secrets cannot be used as Bearer tokens or exchanged for them.

`POST /api/logout` revokes only the request's session and returns `204`.
Both session types expire seven days after login without renewal; a password
reset or server restart invalidates all sessions. Logout and expired-page
responses leave the shared Cookie unchanged so a late response cannot overwrite
a newer login in another tab. A revoked Cookie no longer authenticates requests.

The UI rechecks the current shared session after an API `401` or logout rather
than discarding a newer login. Successful login broadcasts a non-secret change
notification to other tabs, invalidating status checks still in flight.
Transport failures, HTTP server errors and
cancelled requests do not sign the administrator out; mutations are never
automatically retried. Cross-origin management requests and missing browser
write headers return `403`. Unreadable or invalid auth configuration fails
closed with `503`. HttpOnly prevents direct script access to the credential;
active same-origin XSS can still issue requests and read application data.

Authentication can be disabled only for explicit loopback management binds,
with a startup warning. Public DoH remains unauthenticated and separate.

### Dashboard content security policy

The management listener enforces CSP for the dashboard, login, error pages and
local API documentation. Scripts allow same-origin files and SHA-256 hashes of
trusted inline code; `unsafe-inline`, `unsafe-eval` and inline event handlers
are not permitted. The file handler computes page-specific hashes once from the
embedded HTML during initialization. Rebuild the dashboard and Go binary after
changing those assets; no Node server or separate hash manifest is required.

Style elements allow same-origin files, trusted content hashes and, on dashboard
pages, a fresh response-specific nonce. A hash-authorized bootstrap supplies
that nonce to the existing scroll-lock dependency, whose stylesheet depends on
the device's scrollbar width. This nonce authorizes styles only, never scripts.
Only its explicit attribute placeholder in trusted embedded HTML is substituted;
script contents and other attributes are unchanged. Fixed Sonner, Radix Select
and RapiDoc styles have pinned hashes in `server/content_security.go`. Recheck
their browser behavior when updating dependencies or the documentation theme.

`style-src-attr 'unsafe-inline'` is retained for measured component positioning,
chart dimensions and animations. It does not permit arbitrary `<style>` elements
or scripts. Fonts and API connections remain same-origin; API documentation does
not fetch external fonts. CSP reduces injection risk, but does not replace input
validation, output escaping or the existing Cookie and CSRF controls. JavaScript
that already executes with the application's authority can still make requests.

### Common endpoints

`POST /api/stats/cleanup?months=1` removes expired history in batches. If a later
batch or rollup update fails, HTTP `500` includes the committed
`queryLogsDeleted` and `metricsDeleted` counts, the selected `months`, and an
`error` message. Earlier deletions are not rolled back. The dashboard refreshes
its history and statistics after either outcome, and reports any partial
progress in the error message.

| Method | Path                  | Purpose                                              |
| ------ | --------------------- | ---------------------------------------------------- |
| GET    | `/api/login`            | Read authentication and browser-session status.    |
| POST   | `/api/login`            | Create a Bearer or browser Cookie session.         |
| POST   | `/api/logout`           | Revoke the current authenticated session.          |
| POST   | `/api/blocking/enable`  | Enable blocking globally.                          |
| POST   | `/api/blocking/disable` | Disable blocking globally (optional `duration`, `groups` query params). |
| GET    | `/api/blocking/status`  | Return current blocking status as JSON.            |
| POST   | `/api/lists/refresh`    | Reload blocking configuration and its allow/denylists. |
| POST   | `/api/cache/flush`      | Clear the entire DNS response cache.               |
| POST   | `/api/query`            | Run a DNS query through Brolly and return the result as JSON. |
| GET    | `/api/stats`            | In-memory DNS statistics over a rolling 24h window as JSON. Requires [statistics](configuration.md#statistics) to be enabled; returns `503` otherwise. |

!!! example "Flush the DNS cache"

    ```sh
    curl -X POST https://<brolly-host>:<admin-port>/api/cache/flush \
      -H "Authorization: Bearer <token>"
    ```

    Returns HTTP `200` on success. Useful after editing `customDNS`
    or `hostsFile` entries that may already be cached.

!!! note "Statistics semantics"

    For `/api/stats`, the `summary` fields are server-computed categories, so callers never
    interpret a raw response type:

    | Field      | Response types                                        |
    | ---------- | ----------------------------------------------------- |
    | `blocked`  | `BLOCKED` + `REBIND`                                  |
    | `filtered` | `FILTERED` + `NOTFQDN`                                |
    | `forwarded`| `RESOLVED` + `CONDITIONAL`                            |
    | `cached`   | `CACHED`                                              |
    | `local`    | `CUSTOMDNS` + `HOSTSFILE` + `SPECIAL` + `SYNTHESIZED` |
    | `errors`   | `BOGUS`, plus queries a resolver failed outright      |

    `blocked` counts only queries blocked to protect the client: denylist hits and
    [DNS rebinding](configuration.md#dns-rebinding-protection) hits. Two other outcomes are
    deliberately kept out of it, so they cannot inflate `blocked` or the `topBlockedDomains`
    list:

    - Query-type filtering (e.g. `AAAA` via `filtering.queryTypes`) and non-FQDN rejections are
      client-requested, not protective, and are counted as `filtered`.
    - A [DNSSEC](configuration.md#dnssec-validation) validation failure (`BOGUS`) is a SERVFAIL — brolly
      could not obtain a trustworthy answer — so it is a resolution error, not a block, and is
      counted as `errors` together with queries a resolver failed outright.

    An upstream failure reply, such as SERVFAIL or REFUSED, counts under its response type's
    category. It is a response rather than a query that failed without a reply.

    The `cached` / `blocked` / `filtered` categories also apply to the `perHour` series, which carries all three.
    Together with `dropped` (rate-limited), the categories above partition every query, so they
    always add up to `queries`.

    The `lists` and `cache` objects are point-in-time gauges
    (current values, not affected by the 24h window), while `start`/`end` bound the windowed fields
    only. All timestamps (`start`, `end`, `perHour[].hour`) are always returned in UTC (RFC 3339,
    `Z` suffix), regardless of the server's local time zone. Statistics are served as plain JSON.

## CLI

Brolly's management CLI connects only to `localhost` or a loopback IP address.
It rejects remote management hosts from the configuration or `--apiHost` before
sending a request. With authentication enabled, the CLI uses the configured
administrator username and prompts once for a hidden password. It sends the
credentials to `POST /api/login` and keeps the returned Bearer token only for
that command. Commands without authentication continue to make anonymous
requests. For non-interactive use, pass `--password-stdin` to a management
command and provide one password line on stdin.

The CLI verifies the management certificate by default. `--insecure` skips
certificate verification for the login and management API requests in that
invocation, including all requests made by `stats`; it does not allow remote
management hosts. Use it only for a trusted local debugging endpoint. Use
`--apiHost` and `--apiPort` to select a local management listener, not a DoH
listener.

To run the CLI, please ensure, that brolly DNS server is running, then execute `brolly help` for help or

- `./brolly blocking enable` to enable blocking
- `./brolly blocking disable` to disable blocking
- `./brolly blocking disable --duration [duration]` to disable blocking for a certain amount of time (30s, 5m, 10m30s,
  ...)
- `./brolly blocking disable --groups ads,othergroup` to disable blocking only for special groups
- `./brolly blocking status` to print current status of blocking
- `./brolly --insecure blocking status` to skip management certificate verification
- `./brolly -c config.yml blocking status --password-stdin` to read one password line from stdin
- `./brolly query <domain>` execute DNS query (A) (simple replacement for dig, useful for debug purposes)
- `./brolly query <domain> --type <queryType>` execute DNS query with passed query type (A, AAAA, MX, ...)
- `./brolly query <domain> --verbose` also shows matched denylist/allowlist rules, rule types, and sources
- `./brolly lists refresh` reloads the complete `blocking` section and its allow/denylists from the server's original configuration file or directory, without reloading other sections
- `./brolly stats` shows DNS statistics (requires `statistics.enable: true`)
- `./brolly validate [--config /path/to/config.yaml]` validates configuration file
- `./brolly auth --username admin` sets or resets credentials locally, without a running server
- `./brolly version` prints only Version, Build time and Architecture
