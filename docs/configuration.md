# Configuration reference

`stewrd serve` reads its settings from environment variables. Most also have a command-line flag
(`stewrd serve -h` lists them); a flag overrides the variable. A test
(`cmd/stewrd/config_doc_test.go`) fails when the code reads a variable that isn't listed here.

## Ports and endpoints

| Port (image default) | Path | What |
|---|---|---|
| `8080` (`STEWRD_ADDR`) | `/api/…` | the REST API the pulumi CLI talks to |
| | `/…` | the web console (unless `STEWRD_NO_CONSOLE`) |
| | `/healthz` | liveness: the process is up. Never rate-limited, not logged |
| | `/readyz` | readiness: Postgres is reachable and the server isn't draining. Never rate-limited, not logged |
| `9090` (`STEWRD_METRICS_ADDR`) | `/metrics` | Prometheus metrics (a separate listener, so it isn't exposed with the API) |

The container image (`make image`) runs as a non-root user (UID 65532), with `/data` as its data
directory. It sets `STEWRD_ADDR=:8080`, `STEWRD_METRICS_ADDR=:9090`, `STEWRD_DATA_DIR=/data` and
`STEWRD_LOG_FORMAT=json`.

## Core

| Env / flag | Default | Meaning |
|---|---|---|
| `STEWRD_ADDR` / `-addr` (or `PORT`) | `:8080` | listen address |
| `STEWRD_DATABASE_URL` / `-database` | — (required) | Postgres connection URL |
| `STEWRD_CHECKPOINT_STORE` / `-checkpoints` | — (required) | where checkpoint contents go: `gs://bucket/prefix/`, or `file:///path` (an absolute path; only one server can use it) |
| `STEWRD_DATA_DIR` / `-data` | `./data` | the generated `master.key` and the `bootstrap-token` file |
| `STEWRD_ORG` / `-org` | `default` | the installation's org: the first part of every stack name (ADR 0001). These names, in any case, are refused because stewrd serves those paths itself: `api`, `auth`, `cli-login`, `healthz`, `login`, `logout`, `readyz`, `settings`, `static`, `welcome` |
| `STEWRD_USER` / `-user` | `admin` | the first admin; gets the bootstrap token |
| `STEWRD_BOOTSTRAP_TOKEN` | — | seed a known token for the first admin instead of generating one (handy for CI). A generated one is written to `<data>/bootstrap-token`, never to the log |
| `STEWRD_NO_CONSOLE` / `-no-console` | — | any value: serve only the API, no web console |
| `STEWRD_KEEP_VERSIONS` / `-keep-versions` | `0` (all) | keep checkpoints for this many newest versions per stack |
| `STEWRD_DRAIN_DELAY` / `-drain-delay` | `5s` | on SIGTERM, how long `/readyz` fails before the server stops accepting connections |
| `STEWRD_SHUTDOWN_TIMEOUT` / `-shutdown-timeout` | `30s` | on SIGTERM, after the drain delay, how long in-flight requests may take to finish before the server exits anyway. Keep drain delay plus this under your platform's kill deadline (Kubernetes: `terminationGracePeriodSeconds`; Cloud Run: 10s) |

## Data retention

| Env / flag | Default | Meaning |
|---|---|---|
| `STEWRD_PREVIEW_EVENT_RETENTION` / `-preview-event-retention` | `30d` | how long previews' step-by-step timelines are kept (`0` = forever) |
| `STEWRD_OPERATION_EVENT_RETENTION` / `-operation-event-retention` | `0` (forever) | the same for every other operation: updates, refreshes, destroys and imports |
| `STEWRD_AUDIT_RETENTION` / `-audit-retention` | `0` (forever) | how long audit log entries are kept, e.g. `400d` |

## Secrets and keys

| Env / flag | Default | Meaning |
|---|---|---|
| `STEWRD_KEY_PROVIDER` | `local` | where the master key comes from: `local`, `gcpkms://…` or `gcpsm://…` (see the README) |
| `STEWRD_PREVIOUS_KEY_PROVIDERS` | — | comma-separated providers kept only to read data keys they wrapped earlier |
| `STEWRD_MASTER_KEY` | (generated file) | for `local`: base64 32-byte master key; takes precedence over `master.key` |
| `STEWRD_KEY_CACHE_TTL` / `-key-cache-ttl` | `1h` | how long an unwrapped data key is used before the key provider is asked again |
| `STEWRD_KEY_CACHE_MAX_STALE` / `-key-cache-max-stale` | `24h` | while the key provider is unreachable, how much longer an expired data key may still be used. After that, the stack's secrets fail with 503 until the provider is back, so revoking stewrd's access to the key takes effect within `TTL + max stale` |

## Console and single sign-on

| Env / flag | Default | Meaning |
|---|---|---|
| `STEWRD_PUBLIC_URL` / `-public-url` | (from requests) | the console's external URL, e.g. `https://pulumi.example.com` (SSO callback, secure cookies) |
| `STEWRD_SESSION_TTL` / `-session-ttl` | `8h` | console session lifetime |
| `STEWRD_CONSOLE_TOKEN_LOGIN` / `-console-token-login` | `true` | `false` allows only single sign-on in the console |
| `STEWRD_OIDC_ISSUER`, `STEWRD_OIDC_CLIENT_ID`, `STEWRD_OIDC_CLIENT_SECRET` | — | single sign-on with an OpenID Connect provider |
| `STEWRD_OIDC_SCOPES` | `openid email profile` | add `groups` if your provider needs it for the groups claim |
| `STEWRD_OIDC_LOGIN_CLAIM` / `STEWRD_OIDC_GROUPS_CLAIM` | `preferred_username` (then `email`) / `groups` | which claims give the login and groups |
| `STEWRD_OIDC_GROUP_PREFIX` | — | only groups with this prefix become teams (prefix removed) |
| `STEWRD_OIDC_ADMIN_GROUP` | — | members of this group are org admins, everyone else members |
| `STEWRD_OIDC_KEEP_TEAMS` | `false` | `true`: don't create teams for groups; ignore groups without a team |

## CLI protocol

| Env / flag | Default | Meaning |
|---|---|---|
| `STEWRD_DELTA_CUTOFF_BYTES` / `-delta-cutoff-bytes` | `65536` | the CLI sends checkpoint deltas instead of the full state only for states at least this large |
| `STEWRD_DISABLE_CAPABILITIES` / `-disable-capabilities` | `false` | `true`: don't offer delta checkpoints or batch encryption (for benchmarks and troubleshooting) |

## TLS and reverse proxies

| Env / flag | Default | Meaning |
|---|---|---|
| `STEWRD_TLS_CERT`, `STEWRD_TLS_KEY` / `-tls-cert`, `-tls-key` | — | serve HTTPS (TLS 1.2+) with these PEM files. Renewed files are picked up within about 10 seconds, without a restart |
| `STEWRD_TRUSTED_PROXIES` / `-trusted-proxies` | — | comma-separated CIDRs or addresses of your reverse proxies / load balancers |

Behind a reverse proxy, stewrd trusts `X-Forwarded-For` and `X-Forwarded-Proto` **only** from
the addresses in `STEWRD_TRUSTED_PROXIES`, and drops them from anyone else:

- **Client IP:** stewrd walks `X-Forwarded-For` from the right and takes the first address that
  isn't a trusted proxy. That IP is used for rate limits, the audit log and tokens' last-used IP.
  Configure the proxy to append to the header (most do), not to pass a client-supplied one through
  unchanged.
- **Scheme:** `X-Forwarded-Proto: https` marks console cookies `Secure` and builds the SSO callback
  URL. Setting `STEWRD_PUBLIC_URL` to the `https://` address does both regardless.
- **Streaming:** the console's live view uses server-sent events; stewrd sets
  `X-Accel-Buffering: no`, but turn off response buffering for it if your proxy ignores that.
- **Body size:** checkpoints of large stacks can be tens of MB, so allow request bodies up to at
  least 512 MiB (stewrd's own limit).

## Rate limits

Each server counts on its own, in memory. The pulumi CLI retries `429 Too Many Requests` after the
`Retry-After` it gets. Probes are never limited. Rejections are counted in
`stewrd_rate_limited_total`.

| Env / flag | Default | Meaning |
|---|---|---|
| `STEWRD_RATE_LIMIT_TOKEN` / `-rate-limit-token` | `100` | requests per second per access token or operation's lease (`0`: no limit) |
| `STEWRD_RATE_LIMIT_TOKEN_BURST` / `-rate-limit-token-burst` | `300` | burst for the per-token limit |
| `STEWRD_RATE_LIMIT_IP` / `-rate-limit-ip` | `200` | requests per second per client IP, whatever the credentials (`0`: no limit) |
| `STEWRD_RATE_LIMIT_IP_BURST` / `-rate-limit-ip-burst` | `400` | burst for the per-IP limit |
| `STEWRD_RATE_LIMIT_SIGN_IN` / `-rate-limit-sign-in` | `10` | console sign-in attempts (token form, SSO start and callback) per minute per client IP (`0`: no limit) |

A large `pulumi up` sends dozens of checkpoint and event requests per second on one token, so
keep the per-token limit well above that. If many users share one egress IP (e.g. a CI farm
behind NAT), raise the per-IP limit.

## Logs, metrics and tracing

| Env / flag | Default | Meaning |
|---|---|---|
| `STEWRD_LOG_FORMAT` / `-log-format` | `json` | `json` (one object per line, to stderr) or `text` |
| `STEWRD_LOG_LEVEL` / `-log-level` | `info` | `debug`, `info`, `warn` or `error` |
| `STEWRD_METRICS_ADDR` / `-metrics-addr` | — (off; `:9090` in the image) | serve Prometheus metrics at `/metrics` on this address |
| `STEWRD_AUDIT_STDOUT` / `-audit-stdout` | `false` | also write every audit entry to stdout as a JSON line (logs go to stderr) |
| `OTEL_EXPORTER_OTLP_ENDPOINT` or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | — (tracing off) | send OpenTelemetry traces over OTLP/HTTP. The other standard `OTEL_*` variables (headers, `OTEL_TRACES_SAMPLER`, …) apply too |
| `OTEL_SERVICE_NAME` | `stewrd` | the service name on traces |

**Logs:** in JSON, every line has `level` (`DEBUG`, `INFO`, `WARN`, `ERROR`) and also `severity`
(`DEBUG`, `INFO`, `WARNING`, `ERROR`), the field Google Cloud Logging reads, so lines get the right
severity there. Every request is logged once, with `request_id`, `method`, `path`, `route` (the
matched pattern), `query`, `status`, `bytes` (request body size as sent), `ip` and `dur_ms`. The
request ID comes from an incoming `X-Request-Id` header (letters, digits, `._:-`, up to 128
characters) or is generated, and is returned in the response's `X-Request-Id`. Errors logged while
handling a request carry the same `request_id`. Tokens, the `Authorization` header and sensitive
query parameters (`accessToken`, `code`, `state`, `nonce`, …) are never logged.

**Metrics:**

| Metric | Labels | What |
|---|---|---|
| `stewrd_http_requests_total` | `route`, `method`, `code` | requests; `route` is the matched pattern, or `unmatched` |
| `stewrd_http_request_duration_seconds` | `route`, `method` | latency histogram |
| `stewrd_active_operations` | | operations running across all servers (from the database) |
| `stewrd_lease_expiries_total` | | operations abandoned because their lease expired |
| `stewrd_checkpoint_bytes` | `kind` (`full`, `verbatim`, `delta`) | size of checkpoints the CLI sent |
| `stewrd_key_service_calls_total` | `provider`, `op`, `result` | wrap/unwrap calls to key providers |
| `stewrd_blob_calls_total` | `op`, `result` | checkpoint store calls |
| `stewrd_live_view_connections` | | open live-view streams in the console |
| `stewrd_rate_limited_total` | `limit` | requests rejected with 429 |

Go runtime and process metrics (`go_*`, `process_*`) are included.

**Tracing:** each request is a server span named after its route, continuing an incoming W3C
`traceparent`. Database queries, checkpoint store calls (`blob.*`) and key provider calls
(`keys.*`) are child spans.
