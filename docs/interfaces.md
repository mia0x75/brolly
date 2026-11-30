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

`GET /api/login` returns `{"enabled":true}` or `{"enabled":false}` without
authentication. When the request carries a valid page cookie it also returns that
session's `token`, so a second tab or a restarted browser continues the same
session. `POST /api/login` accepts `application/json` with `username` and
`password`, and returns `token` and `expiresAt`. Wrong usernames and passwords
both return `401 invalid credentials`.

Include `Authorization: Bearer <token>` on all other API and debug requests.
`POST /api/logout` revokes the current token and returns
`204`. Tokens expire seven days after login without renewal, and all tokens are
invalidated by a password reset or server restart. Cookies authenticate pages
only; the dashboard keeps its API token in `sessionStorage` and clears it before
returning to `/login/` on a `401`. Transport failures, HTTP server errors and
cancelled requests keep the session: a network blip does not sign the
administrator out, and a regenerated self-signed certificate surfaces as a
connection error telling the user to reload. Cross-origin management requests are rejected with `403`.
An unreadable or invalid auth configuration fails closed with `503`.

Logout revokes only the request's session, and the dashboard clears its local token only if it still belongs to that request. Logout and expired-page responses leave the shared page cookie unchanged, so a late response cannot overwrite a newer login in another tab. A revoked session's cookie no longer authenticates requests; the next login replaces it, or it expires on its own.

Authentication can be disabled only for explicit loopback management binds,
with a startup warning. Public DoH remains unauthenticated and separate.

### Common endpoints

`POST /api/stats/cleanup?months=1` removes expired history in batches. If a later
batch or rollup update fails, HTTP `500` includes the committed
`queryLogsDeleted` and `metricsDeleted` counts, the selected `months`, and an
`error` message. Earlier deletions are not rolled back. The dashboard refreshes
its history and statistics after either outcome, and reports any partial
progress in the error message.

| Method | Path                  | Purpose                                              |
| ------ | --------------------- | ---------------------------------------------------- |
| GET    | `/api/login`            | Check whether authentication is enabled.           |
| POST   | `/api/login`            | Create a seven-day administrator session.          |
| POST   | `/api/logout`           | Revoke the current Bearer session.                 |
| POST   | `/api/blocking/enable`  | Enable blocking globally.                          |
| POST   | `/api/blocking/disable` | Disable blocking globally (optional `duration`, `groups` query params). |
| GET    | `/api/blocking/status`  | Return current blocking status as JSON.            |
| POST   | `/api/lists/refresh`    | Refresh all allow/denylists.                       |
| POST   | `/api/cache/flush`      | Clear the entire DNS response cache.               |
| POST   | `/api/query`            | Run a DNS query through Brolly and return the result as JSON. |
| GET    | `/api/stats`            | In-memory DNS statistics over a rolling 24h window as JSON. Requires [statistics](configuration.md#statistics) to be enabled; returns `503` otherwise. |

!!! example "Flush the DNS cache"

    ```sh
    curl -X POST https://<brolly-host>:<admin-port>/api/cache/flush \
      -H "Authorization: Bearer $BROLLY_API_TOKEN"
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

    The `blocked` / `filtered` split also applies to the `perHour` series, which carries both.
    Together with `dropped` (rate-limited), the categories above partition every query, so they
    always add up to `queries`.

    The `lists` and `cache` objects are point-in-time gauges
    (current values, not affected by the 24h window), while `start`/`end` bound the windowed fields
    only. All timestamps (`start`, `end`, `perHour[].hour`) are always returned in UTC (RFC 3339,
    `Z` suffix), regardless of the server's local time zone. Statistics are served as plain JSON.

## CLI

Brolly's management CLI uses the HTTPS REST API and takes its Bearer token from
`BROLLY_API_TOKEN`. Set it to the `token` returned by `POST /api/login`.
The CLI verifies the management certificate; there is no insecure TLS flag.
Use `--apiHost` and `--apiPort` to select the management host and `ports.admin`
port, not a DoH listener.

To run the CLI, please ensure, that brolly DNS server is running, then execute `brolly help` for help or

- `./brolly blocking enable` to enable blocking
- `./brolly blocking disable` to disable blocking
- `./brolly blocking disable --duration [duration]` to disable blocking for a certain amount of time (30s, 5m, 10m30s,
  ...)
- `./brolly blocking disable --groups ads,othergroup` to disable blocking only for special groups
- `./brolly blocking status` to print current status of blocking
- `./brolly query <domain>` execute DNS query (A) (simple replacement for dig, useful for debug purposes)
- `./brolly query <domain> --type <queryType>` execute DNS query with passed query type (A, AAAA, MX, ...)
- `./brolly lists refresh` reloads all allow/denylists
- `./brolly stats` shows DNS statistics (requires `statistics.enable: true`)
- `./brolly validate [--config /path/to/config.yaml]` validates configuration file
- `./brolly auth --username admin` sets or resets credentials locally, without a running server
- `./brolly version` prints only Version, Build time and Architecture

!!! tip 

    Pass the token into a running container with
    `docker exec -e BROLLY_API_TOKEN brolly ./brolly blocking status`.
    Its configured management host must also match a trusted certificate.
