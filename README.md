# stewrd (prototype)

A minimal self-hosted backend that speaks the Pulumi Cloud REST protocol, so the stock `pulumi`
CLI can use it with `pulumi login http://your-server`. It provides:

- **State storage** with full version history (`stack export --version N`, `stack history`).
- **Locking**: one active update per stack, enforced through update leases. A crashed CLI's lock is
  freed when its lease expires, and `pulumi cancel` works.
- **Managed secrets** (the "service" secrets provider): users need no passphrase or KMS setup. The
  server owns the keys, using one AES-256-GCM data key per stack, wrapped by a master key.
  Ciphertext is bound to the stack's ID, so it can't be decrypted under another stack, and it still
  works after a rename.
- Tags, stack listing and filtering, rename, import/export, refresh, destroy, and `stack rm`.

Background research, including the API surface and source references: [docs/findings.md](docs/findings.md).

**Want to try it?** [docs/local-testing.md](docs/local-testing.md) walks through starting the
server, logging in, and deploying a throwaway stack from [examples/random-demo](examples/random-demo)
(random passwords and names only, no cloud credentials). After that,
[examples/aws-ec2-demo](examples/aws-ec2-demo/README.md) deploys a real EC2 web server in its own VPC,
using your own AWS credentials.

## Run

stewrd keeps metadata in Postgres and checkpoint contents in Google Cloud Storage (ADR 0004). For
local development, Docker Compose runs Postgres and a GCS stand-in:

```sh
make dev     # start Postgres (port 55432) and the GCS stand-in (54443); override with STEWRD_PG_PORT / STEWRD_GCS_PORT
make run     # build and run stewrd against it on :8080, with the token local-test-token
```

Or run the binary against any Postgres yourself:

```sh
go build -o bin/stewrd ./cmd/stewrd
STEWRD_DATABASE_URL=postgres://user:pass@host:5432/stewrd \
STEWRD_CHECKPOINT_STORE=gs://my-bucket/stewrd/ \
STEWRD_USER=alice STEWRD_ORG=acme ./bin/stewrd serve -addr :8080
# On first start, the first admin's access token is written to ./data/bootstrap-token (never to
# the log). Store it somewhere safe and delete the file.
```

The checkpoint store is required: a GCS bucket (`gs://bucket/prefix/`), or a local directory
(`file:///var/lib/stewrd/checkpoints`) when only one server will ever run. There's no default, so
a server can't quietly write checkpoints to a disk that another server can't see.

Schema migrations run automatically at startup. Several stewrd servers can share one database;
locking is enforced in Postgres. Checkpoints the CLI sends during an operation are buffered in
Postgres, and each version's final state is written to the checkpoint store once, as an immutable
object. On GCP, stewrd authenticates to GCS with Application Default Credentials (Workload Identity
on GKE); it needs `roles/storage.objectAdmin` on the bucket.

Running several servers: they're stateless apart from small per-server caches, so any request can
go to any server, even within one operation. The console's live view is woken by Postgres
`LISTEN/NOTIFY`, so it follows an update whichever server the CLI talks to. For Kubernetes probes,
`/healthz` reports the process is up and `/readyz` that it can reach Postgres and isn't shutting
down. On SIGTERM a server fails `/readyz` for `STEWRD_DRAIN_DELAY`, then ends open live streams
(browsers reconnect to another server) and lets in-flight requests finish.

Engine events (the step-by-step timelines) are the fastest-growing data. They're partitioned by
month, and an hourly job deletes them after the retention period (one server at a time). History,
change counts and resource counts are kept; the console says when a timeline has expired.

Then, on a client:

```sh
export PULUMI_ACCESS_TOKEN=<token>   # or paste it when `pulumi login` prompts
export PULUMI_SKIP_UPDATE_CHECK=true
pulumi login http://localhost:8080
pulumi stack init acme/myproject/dev
```

Create more tokens with `./bin/stewrd token create -user bob -name laptop` (with
`STEWRD_DATABASE_URL` set).
Tokens are stored as SHA-256 hashes.

Every setting (environment variables and flags, with defaults), the ports and the probe endpoints
are listed in [docs/configuration.md](docs/configuration.md). The ones you always need are
`STEWRD_DATABASE_URL`, `STEWRD_CHECKPOINT_STORE`, `STEWRD_ORG` and `STEWRD_KEY_PROVIDER`.

## Running in production

- **Container image:** `make image` builds `stewrd:dev`, a static binary on distroless, running as
  a non-root user (UID 65532). It listens on 8080 (API, console, `/healthz`, `/readyz`), and serves
  Prometheus metrics on 9090. It isn't published to a registry yet. How you deploy it (Kubernetes,
  Cloud Run, Compose) is up to you (ADR 0004). For Cloud Run, see
  [docs/cloud-run.md](docs/cloud-run.md).
- **Shutdown:** on SIGTERM, stewrd fails `/readyz` for `STEWRD_DRAIN_DELAY`, then gives in-flight
  requests up to `STEWRD_SHUTDOWN_TIMEOUT` to finish. Keep the two together under your platform's
  kill deadline.
- **TLS:** either terminate TLS at a load balancer or reverse proxy, and list it in
  `STEWRD_TRUSTED_PROXIES` so client IPs and the scheme come through, or let stewrd serve HTTPS
  itself with `STEWRD_TLS_CERT` and `STEWRD_TLS_KEY`. Renewed certificate files are picked up
  without a restart. The proxy setup, and which headers stewrd trusts, are in
  [docs/configuration.md](docs/configuration.md#tls-and-reverse-proxies).
- **Logs:** JSON lines on stderr, one per request, with a request ID (taken from `X-Request-Id`,
  or generated) that's also returned to the client and attached to errors. Each line carries a
  `severity` field for Google Cloud Logging. Tokens and sensitive
  query parameters are never logged.
- **Metrics and tracing:** Prometheus metrics for requests per route, running operations, lease
  expiries, checkpoint sizes, key service and checkpoint store calls, live-view connections and
  rate limiting. OpenTelemetry tracing turns on with the standard `OTEL_EXPORTER_OTLP_ENDPOINT`;
  spans cover requests, database queries, checkpoint store and key service calls.
- **Rate limits:** per access token, per client IP, and a stricter limit on console sign-in. The
  pulumi CLI retries after a 429. Defaults and tuning are in the configuration reference.

## Secrets and the master key

Each stack's secrets are encrypted with that stack's own data key. Data keys are stored wrapped by
the installation's **master key**, which comes from a **key provider** (ADR 0003):

| `STEWRD_KEY_PROVIDER` | What it is | GCP permission |
|---|---|---|
| `gcpkms://projects/P/locations/L/keyRings/R/cryptoKeys/K` | **Recommended.** Google Cloud KMS wraps and unwraps data keys; the master key never leaves KMS. Rotating the key in KMS needs nothing from stewrd. | `roles/cloudkms.cryptoKeyEncrypterDecrypter` on the key |
| `gcpsm://projects/P/secrets/S[/versions/V]` | Google Secret Manager holds a 32-byte master key (raw or base64), read once at startup. Cheaper than KMS, but the key is then in stewrd's memory. | `roles/secretmanager.secretAccessor` on the secret |
| `local` (default) | A `master.key` file in the data directory (or `STEWRD_MASTER_KEY`). Allowed, but stewrd warns at startup and shows org admins a console banner. **Back the file up separately from the database**: without it every secret is unrecoverable. | — |

Both GCP providers use Application Default Credentials, so Workload Identity works on GKE.

Every wrapped data key records which provider wrapped it. **Moving from the local file to Cloud
KMS:** set `STEWRD_KEY_PROVIDER=gcpkms://…` and restart. New stacks use KMS, and existing ones still
work, because an existing `master.key` stays available for reading. Then run `stewrd keys rewrap`
(with the same environment) to re-wrap every existing data key with KMS. It's safe to run while
serving and to re-run. After that the old key is no longer needed; keep a backup until you're
sure. To move away from any other provider, list it in `STEWRD_PREVIOUS_KEY_PROVIDERS` until the
rewrap is done.

**Rotating keys:**

- **The master key in Cloud KMS:** rotate it in KMS as usual; KMS keeps old key versions working.
  To move every data key onto the newest version, run `stewrd keys rewrap -all`, or POST
  `{"all":true}` to `/api/orgs/<org>/keys/rewrap` as an org admin. An interrupted run resumes where
  it stopped.
- **The local master key file:** `stewrd keys new-local-key` retires `master.key` (renamed, and still
  loaded for reading) and generates a new one. Restart every server, run `stewrd keys rewrap`, and
  once `stewrd keys status` (or `GET /api/orgs/<org>/keys`) shows nothing left on the old key, back
  it up and delete it.
- **A stack's data key:** `stewrd keys rotate-stack org/project/stack`, or POST
  `/api/stacks/<org>/<project>/<stack>/keys/rotate` as an admin of that stack, adds a new key
  version. Existing secrets stay readable with the old version (ADR 0006). To re-encrypt them, run
  `pulumi stack change-secrets-provider default` in the stack's project. It re-encrypts the config in
  `Pulumi.<stack>.yaml` (commit the change) and the state.

Every rotation and rewrap is recorded in the audit log.

**During a key provider outage:** each server caches unwrapped data keys for an hour, and keeps
using a cached key past that (with a warning) while the provider is unreachable, for up to another
24 hours (`STEWRD_KEY_CACHE_TTL`, `STEWRD_KEY_CACHE_MAX_STALE`). So stacks in use keep working
through a short outage, and revoking stewrd's access to the key still takes effect. Requests that need a key not in the cache, such as creating a
stack or the first request for a stack after a restart, fail with 503 until the provider is back,
and the CLI retries them.

**Verifying the GCP providers** (there's no emulator for KMS or Secret Manager): with credentials
for a test project, create a key (`gcloud kms keyrings create stewrd --location europe-north1` and
`gcloud kms keys create master --keyring stewrd --location europe-north1 --purpose encryption`),
run `make run` with `STEWRD_KEY_PROVIDER=gcpkms://projects/<p>/locations/europe-north1/keyRings/stewrd/cryptoKeys/master`,
then follow `docs/local-testing.md`: `pulumi config set --secret` and `pulumi up` must work, and
stewrd's log shows `key provider active=gcpkms:…`.

## Backup and restore

A restore needs three things from compatible points in time: Postgres, the checkpoint bucket and
the key material. [docs/backup-restore.md](docs/backup-restore.md) covers:

- point-in-time recovery with CloudNativePG;
- object versioning for the checkpoint bucket;
- how to protect each kind of key;
- the restore procedure.

After a restore, `stewrd check` (or `stewrd check -verify`, which also compares hashes) reports
versions whose checkpoint object is missing or corrupt, and orphaned objects. Practise the whole
thing locally with `PORT=8080 scripts/restore-drill.sh` (`make restore-drill`).

## People and access

An installation has **one org** (`STEWRD_ORG`); there are no personal orgs (ADR 0001).

- **Roles:** members, and admins who manage people and teams and have admin access to every stack.
- **Access levels on a stack:** read (view, read outputs and secrets, preview; ADR 0005), write
  (also update, refresh, destroy, import, rename, edit tags) and admin (also delete the stack and
  its history, manage access, rotate the data key). Destroying is day-to-day work, so it needs
  write; deleting the stack loses its history, so it needs admin.
- **Default access level:** what every member has on stacks they haven't been given anything more
  specific for (`read` unless changed; `none` or `write` are possible).
- **Teams:** get access levels on stacks; they never own them. Whoever creates a stack gets admin
  on it.
- **Without access:** a user with no access to a stack gets 404, as if it didn't exist; too little
  access gets 403.

### Access tokens

The CLI authenticates with an access token (`PULUMI_ACCESS_TOKEN`, or pasted into `pulumi login`).
There are three kinds, as in Pulumi Cloud:

- **Personal tokens** act as you, with your access. Anyone can create them for themselves.
- **Team tokens** act as a team, with the team's access, and keep working when their creator
  leaves. Org admins create them.
- **Org tokens** are for automation such as CI. They have their own access level on every stack,
  and are recorded as the org rather than a person. Org admins create them.

A token can be limited to **read** or **write** access (it never exceeds what its user or team may
do), and to particular projects (`web`) or stacks (`web/dev`). It can have an expiry, and admins
can set a **maximum lifetime** that new tokens may not exceed. Tokens are shown once when created and
stored only as a hash. The console shows when and from where each was last used. Revoking one takes
effect on every server immediately, and a disabled user's tokens stop working at once.

Tokens look like `stewrd_p_…`, `stewrd_t_…` or `stewrd_o_…` with a checksum. Add the pattern
`stewrd_[pto]_[0-9A-Za-z]{36}` to your secret scanner (GitHub or GitLab custom patterns) to catch
leaked ones.

Manage tokens in the console under **Settings → Tokens**, or through the API: `/api/user/tokens`,
`/api/orgs/<org>/teams/<team>/tokens` and `/api/orgs/<org>/tokens` (GET to list, POST
`{"name","level","stacks","expires"}` to create, DELETE `…/<id>` to revoke).

Admins manage members, teams and the default level in the console under **Settings**, and access
to a stack on its **Access** tab, which the stack's own admins can use too. From the command line,
`stewrd users set -login alice -role admin` creates or promotes a user, e.g. if no admin can sign
in, and `stewrd token create -user bob` creates a member with a token.

## Single sign-on

With `STEWRD_OIDC_ISSUER`, `STEWRD_OIDC_CLIENT_ID` and `STEWRD_OIDC_CLIENT_SECRET`, people sign in to
the console with your identity provider (Google, Entra ID, Okta, Keycloak, Dex, … — anything that
speaks OpenID Connect). Register `https://<your stewrd>/auth/callback` as the redirect URI, and set
`STEWRD_PUBLIC_URL` if stewrd sits behind a proxy.

- **Users:** created on their first sign-in, with name and email from the provider.
- **Teams:** at every sign-in, the user's groups (the `groups` claim) set their SSO-managed team
  memberships. Missing teams are created, unless `STEWRD_OIDC_KEEP_TEAMS=true`. Memberships an
  admin set by hand are left alone. `STEWRD_OIDC_GROUP_PREFIX` keeps unrelated groups out.
- **Role:** with `STEWRD_OIDC_ADMIN_GROUP`, the role follows that group too.
- **When changes apply:** at the next sign-in. Console sessions last `STEWRD_SESSION_TTL` (8 hours
  by default), and admins can end a user's sessions from **Settings → Members**. Disabling a user
  ends their sessions and stops their tokens immediately. Instant deprovisioning from the provider
  (SCIM) is planned.
- **Token sign-in:** `STEWRD_CONSOLE_TOKEN_LOGIN=false` turns off signing in to the console with an
  access token.

**`pulumi login` through the browser:** run `pulumi login https://<your stewrd>` without a token and
press Enter at the prompt. The CLI opens the console's `/cli-login` page. After you sign in (any
method) and click **Authorize**, a personal token is created for the CLI and handed to it. The CLI
must be able to work out the console's address:

- either set `PULUMI_CONSOLE_DOMAIN=<host[:port]>` on the client,
- or serve stewrd as both `api.<domain>` (log in to that) and `app.<domain>`; the CLI maps `api.`
  to `app.` itself.

**Trying SSO locally:** `docker compose --profile sso up -d` starts Dex, which signs everyone in as a
test user. Then run stewrd on port 8080 with:

```sh
STEWRD_OIDC_ISSUER=http://127.0.0.1:5556/dex STEWRD_OIDC_CLIENT_ID=stewrd \
STEWRD_OIDC_CLIENT_SECRET=stewrd-dev-secret STEWRD_OIDC_SCOPES="openid email profile groups" make run
```

## Audit log

Every change and every decryption is recorded: who (user, team or org token, or the operator for
command-line tools), which token, from which IP, when, to what, and whether it was allowed. Denied
attempts are recorded too. That covers:

- stack create, delete, rename, tags and import; operations started, cancelled and completed;
- `secrets.decrypt` and `secrets.batch-decrypt`, with the number of values;
- members, roles, teams, stack access, the default access level, tokens and the token lifetime;
- console sign-ins, successful or not;
- `stewrd keys rewrap`, `users set` and `token create`.

Completing an operation (which the CLI does with only its lease token) is attributed to whoever
started it. Reads aren't recorded, and neither are the CLI's per-step checkpoints.

Org admins browse and filter the log in the console (**Settings → Audit log**) and export it as JSON
lines. For a SIEM, set `STEWRD_AUDIT_STDOUT=true` and collect stdout: it carries only audit entries,
since request logs go to stderr. stewrd never edits or deletes entries, except through
`STEWRD_AUDIT_RETENTION`.

## Web console

The server also has a small read-only web console at its root URL (`http://localhost:8080/`).
Sign in with an access token. It shows:

- **Stacks**: every stack in your orgs, grouped under its project, with the last update's status,
  its age and the resource count. Projects with the most recent update come first. You can filter
  by name.
- **Stack overview**: the last update, resource count and version, outputs (secrets masked), tags,
  and recent updates.
- **Resources**: the parent/child resource tree, with each resource's health (ok, failed,
  interrupted, pending delete, tainted) and its last change (for example "updated in #3").
  You can filter by type or by name/URN/ID, and click a resource to see its URN, ID, parent,
  provider, dependencies, inputs and outputs.
- **Updates**: history with change counts, and an update page with a timeline built from the
  engine events (including errors), plus the outputs, config and resources at that version.
- **Live view**: while an update or preview runs, its page streams progress over server-sent
  events. Like the CLI, it shows a resource tree where each resource goes from "creating (5s)…" to
  "created (5s)", plus the timeline as it happens. The page reloads with the final results when the
  update completes. "Update in progress — watch live" on any stack page links to it.

The console never decrypts secrets. It shows `[secret]` instead.

Its paths match the links the CLI prints. Set this on the client:

```sh
export PULUMI_CONSOLE_DOMAIN=localhost:8080   # host[:port] of this server
```

With that set, the CLI's "View Live" links for updates and previews, and the URL column in
`pulumi stack ls`, open the console. Disable the console with `-no-console` / `STEWRD_NO_CONSOLE=1`.

## Test

```sh
make test    # starts the compose Postgres; each test gets its own database
PORT=8080 make e2e   # fresh server, throwaway database and isolated PULUMI_HOME, driven by the real CLI
```

The e2e script covers: login/whoami, `config set --secret`, up, secret outputs, locking (409) and
`pulumi cancel`, export/import, refresh, preview, tags, `stack ls --tag`, history,
`export --version`, rename (secrets still decrypt), `rm` refused while resources exist, destroy, and
`stack rm`, plus console sign-in, pages and secret masking, access levels, key rotation and
re-encryption, and delta checkpoints. It fails if the CLI called any route the server doesn't
handle (logged as `unhandled route`).

### Supported pulumi CLI versions

stewrd supports pulumi CLI releases from the last three months (ADR 0002). The pulumi CLI's API to
the backend is private and unversioned, and new releases sometimes add calls, so compatibility is
tested, not assumed:

```sh
PORT=8080 scripts/cli-matrix.sh                    # latest release + the newest ones ≥30 and ≥60 days old
PORT=8080 scripts/cli-matrix.sh v3.278.0 v3.272.0  # specific versions
```

It downloads the CLI tarballs from get.pulumi.com into `~/.cache/stewrd/pulumi-cli` (override with
`PULUMI_CLI_CACHE`) and runs `scripts/e2e.sh` with each one. Older releases aren't tested. A weekly
GitHub Actions workflow (`.github/workflows/cli-compat.yml`) runs it against the newest release, and
opens an issue when it fails. It takes effect once the repository has a GitHub remote.

## How it works

- `GET /api/capabilities` offers two capabilities: delta checkpoints (`delta-checkpoint-uploads-v2`)
  and batch encryption (`batch-encrypt`). Everything else (journaling, begin-update, …) is left out,
  so the CLI uses its plain code paths for those.
- Delta checkpoints: for a small state, or when it has no base yet, the CLI sends the full text
  (`PATCH …/checkpointverbatim`). Otherwise it sends only text edits against the previous text, with
  the SHA-256 of the result (`PATCH …/checkpointdelta`). stewrd applies the edits to the text it
  saved last and checks the hash. It answers 409 on a mismatch, or when there is no base, and the
  CLI then falls back to a full checkpoint. Each request carries a sequence number: a retry of a
  delta that was already applied is accepted, and an out-of-order one is rejected. Run
  `scripts/bench-checkpoints.sh` to compare uploads with and without deltas. One local run
  (2,000 `random` resources, then an update changing every 10th one, all on one laptop):

  | | checkpoint requests | uploaded (gzipped) | create | update |
  |---|---|---|---|---|
  | full checkpoints only | 4,806 | 982 MiB | 1,068 s | 143 s |
  | with delta checkpoints | 4,806 | 95 MiB | 190 s | 68 s |
- Request and response types come from `github.com/pulumi/pulumi/sdk/v3/go/common/apitype`, so the
  wire shapes match the CLI exactly.
- Update lifecycle: `POST …/{update|preview|refresh|destroy}` creates the update, and
  `POST …/update/{id}` takes the lock and returns a lease token. Then the CLI sends
  `PATCH …/checkpoint`, `POST …/events/batch` and `POST …/renew_lease`, all authenticated with
  `update-token <lease>`, and finishes with `POST …/complete`.
- Things found while testing that `docs/findings.md` didn't predict:
  - The CLI puts `update` in the URL kind segment for refresh, preview and import, so updates are
    looked up by ID only.
  - The preview phase of `pulumi up` is `POST …/update` with `options.dryRun=true`. It's recorded
    as a preview, so it doesn't bump the stack version.
  - The state stores the stack's name in `secrets_providers.state`, and the CLI uses it to call
    `/decrypt`. A rename rewrites it in every stored checkpoint, otherwise `destroy` after a rename
    fails with a 404.
  - Cancelled and failed updates still take a version, as in Pulumi Cloud.
- Unknown routes return 404 and are logged as `unhandled route`.

## Not implemented (prototype limits)

- SCIM provisioning (SSO changes apply at the next sign-in).
- `pulumi logs`, Deployments, ESC environments, policy packs, service-backed stack
  config (`PUT …/config`), webhooks, and the registry.
- Journaling (`journalentries`) is not supported, by decision (TH-482). With journaling, the CLI
  sends engine-level journal entries, and the server must replay them into a state (operations,
  pending replacements, refresh semantics). That means reimplementing part of the Pulumi engine and
  keeping it in step with every CLI release. Delta checkpoints already cut the upload volume. Revisit
  this if stacks with tens of thousands of resources become common.
- The API is private and unversioned on Pulumi's side, and new CLI versions may call new routes.
  Use a CLI release from the supported window (see "Supported pulumi CLI versions").
- Licensing: Pulumi sells a self-hosted Pulumi Cloud. Check its terms before commercial use.

## License

MIT. See [LICENSE](LICENSE).
