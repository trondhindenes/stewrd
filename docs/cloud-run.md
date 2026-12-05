# Running on Google Cloud Run

stewrd runs on Cloud Run as a single instance that can scale to zero. This page lists the settings
that matter there and what to expect. Every setting is described in
[configuration.md](configuration.md). How you create the service (gcloud, Terraform, Pulumi) is up to
you (ADR 0004).

## The setup this page assumes

- One Cloud Run service with **maximum instances 1**. Several instances also work (stewrd is
  stateless apart from small caches), but this page doesn't cover it.
- **Request-based billing**, so the CPU is throttled outside requests, and scaling to zero when idle.
- **Cloud SQL for Postgres**, reached through Cloud Run's built-in Cloud SQL connection (the
  `/cloudsql` unix socket).
- A **GCS bucket** for checkpoints and **Cloud KMS** as the key provider.
- HTTPS terminated by Cloud Run, on the `run.app` address or a domain mapping.

## Settings

| Setting | Value | Why |
|---|---|---|
| `STEWRD_DATABASE_URL` | `postgres://USER:PASSWORD@/DB?host=/cloudsql/PROJECT:REGION:INSTANCE` | the Cloud SQL socket. Add the instance to the service's Cloud SQL connections, and put the password (or the whole URL) in Secret Manager. Cloud SQL IAM database authentication isn't supported |
| `STEWRD_CHECKPOINT_STORE` | `gs://BUCKET/PREFIX/` | the service account needs `roles/storage.objectAdmin` on the bucket |
| `STEWRD_KEY_PROVIDER` | `gcpkms://projects/…/cryptoKeys/K` | the service account needs `roles/cloudkms.cryptoKeyEncrypterDecrypter` on the key. Don't use `local`: the container's filesystem doesn't survive a restart |
| `STEWRD_PUBLIC_URL` | `https://…` (the `run.app` address or your domain) | the SSO callback URL and secure console cookies, independent of forwarded headers |
| `STEWRD_DRAIN_DELAY` | `0s` | Cloud Run stops sending requests before it sends SIGTERM, and never reads `/readyz`, so there's nothing to wait for |
| `STEWRD_SHUTDOWN_TIMEOUT` | `8s` | Cloud Run kills the container 10 seconds after SIGTERM |
| `STEWRD_BOOTSTRAP_TOKEN` | from Secret Manager, for the first deploy only | see [The first admin](#the-first-admin) |
| `STEWRD_ORG` | your org name | see [One hostname](#one-hostname-for-the-api-and-the-console) |

On the service itself:

- **Request timeout: 3600s** (the maximum). The console's live view is a long-running request; see
  [The live view](#the-live-view).
- **Startup probe:** HTTP `GET /readyz` on port 8080. It succeeds once Postgres is reachable and the
  schema migrations have run.
- **Container port:** 8080 (the image's default).

## The first admin

The container's filesystem is in memory and nobody can read it, so the token stewrd generates on
first start (written to `<data>/bootstrap-token`) would be lost. Set `STEWRD_BOOTSTRAP_TOKEN` from
Secret Manager instead. The first admin (`STEWRD_USER`, default `admin`) gets that token.

stewrd adds this token again on **every** start, so as long as the variable is set it's a permanent
admin token. Once SSO or another admin works, remove the variable, redeploy, and revoke the
`bootstrap` token in **Settings → Tokens**.

Locked out later? Run `stewrd users set -login alice -role admin` or `stewrd token create -user
alice` as a Cloud Run job, with the same image, `STEWRD_DATABASE_URL` and Cloud SQL connection.

## Client IP addresses

stewrd uses the client's IP for rate limits, the audit log and each token's "last used from". On
Cloud Run every request arrives from Google's front end, and Google doesn't publish an address range
to put in `STEWRD_TRUSTED_PROXIES`. Until stewrd can trust a fixed number of proxy hops instead
(TH-787), leave `STEWRD_TRUSTED_PROXIES` unset. Requests then appear to come from Google's internal
address: the audit log and token pages show that address, and all clients share one per-IP rate
limit. Access control doesn't use the IP, so this costs audit detail, not security. Don't set
`STEWRD_TRUSTED_PROXIES=0.0.0.0/0`: that lets any client choose the IP stewrd records.

## Background work and scaling to zero

With request-based billing, the CPU is throttled outside requests. Everything stewrd does for the
pulumi CLI and the console happens inside requests, so that's unaffected. Lease expiry needs no
background work either: an expired lease is noticed by the next request to the stack.

**Maintenance** (creating event partitions and applying retention) runs at startup and then
hourly. Between requests it may stall, which does no harm: partitions are created two months ahead,
every cold start runs maintenance again, and its lock is released when the instance goes away. An
installation that's idle for long stretches applies retention only when it next starts.

**The key cache:** each instance keeps unwrapped data keys in memory, and keeps using them for up to
`STEWRD_KEY_CACHE_MAX_STALE` while Cloud KMS is unreachable. Scaling to zero empties that cache, so
during a KMS outage the first requests after a cold start fail with 503 until KMS is back. If that
matters more than the cost, set minimum instances to 1.

## The live view

The console follows a running operation over server-sent events. Cloud Run ends a request at the
request timeout; the browser then reconnects and carries on from the last event it saw. While a
live view is open, the instance is busy and doesn't scale to zero. The stream ends when the
operation does.

## Request size

Cloud Run limits HTTP/1 request bodies to 32 MiB. The pulumi CLI gzips checkpoint uploads, and
stewrd's own 512 MiB limit applies after decompression, so the 32 MiB is on the compressed size.
For large stacks the CLI mostly sends small deltas. Very large stacks (tens of thousands of
resources) might hit the limit on a full upload; watch `stewrd_checkpoint_bytes`. Lifting the limit
needs HTTP/2 end to end, which stewrd doesn't serve yet (TH-790).

## One hostname for the API and the console

One address serves both: `/api/…` goes to the API and everything else to the console. For
`pulumi login` through the browser, users set `PULUMI_CONSOLE_DOMAIN` to the same host (see the
README's single sign-on section). stewrd refuses to start with an org name that is also one of its
own paths, such as `api` or `settings` (the full list is under `STEWRD_ORG` in
[configuration.md](configuration.md)).

## Logs, metrics and tracing

- **Logs:** JSON lines on stderr, with a `severity` field that Cloud Logging reads.
- **Metrics:** Cloud Run exposes only one port, so the Prometheus listener (`:9090` in the image)
  can't be scraped from outside. Use Google Cloud Managed Service for Prometheus with a sidecar, or
  rely on traces.
- **Tracing:** set `OTEL_EXPORTER_OTLP_ENDPOINT` to an OpenTelemetry collector (for example a
  collector sidecar that exports to Cloud Trace).
