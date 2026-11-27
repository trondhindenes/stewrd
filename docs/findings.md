# Self-hosted Pulumi Cloud-compatible backend: findings

Source: pulumi/pulumi repo at /Users/trond/Documents/projects/pulumi-pulumi (master @ 110572fb4e).
Status: research from reading source only. Nothing here has been run against a real CLI yet.
Items marked (UNVERIFIED) are inferred and must be confirmed while you build.

## 1. Core idea

- `pulumi login <url>` dispatch: any URL whose scheme is not a gocloud blob scheme (file://, s3://, gs://,
  azblob://) or postgres:// goes to the "httpstate" (Pulumi Cloud) backend.
  See pkg/backend/diy/backend.go:204 (IsDIYBackendURL).
  So `pulumi login http://localhost:8080` talks to your server with the Pulumi Cloud REST protocol.
- Cloud stacks use the "service" secrets manager (pkg/secrets/service/manager.go). The CLI holds NO keys.
  Each secret is sent to POST .../encrypt and .../decrypt. That is how users get zero-config encryption:
  your server owns the key (e.g. AES-GCM with a per-stack data key wrapped by a master key/KMS/Vault).
- Feature negotiation: GET /api/capabilities. Advertise nothing (`{"capabilities":[]}`) and the CLI falls
  back to the simplest paths: full-checkpoint PATCH, no batch encrypt, no begin-update, no journaling,
  no delta checkpoints, no stack policy packs.
  Parsing: sdk/go/common/apitype/service.go (CapabilitiesResponse.Parse).

## 2. Where the API is defined

- pkg/backend/httpstate/client/client.go — every call the CLI makes (about 160 methods).
- pkg/backend/httpstate/client/api_endpoints.go — route table (59 routes) with friendly names.
- pkg/backend/httpstate/client/api.go — HTTP plumbing, headers, auth, gzip, retries.
- sdk/go/common/apitype/*.go — wire types (stacks.go, updates.go, core.go, history.go, events.go,
  service.go, journal.go).
- github.com/pulumi/pulumi-cloud-sdk/go (Apache-2.0, module dep v1.20261104.0) — about 1,000 generated
  types plus apiclient/ with 513 /api paths, generated from Pulumi's OpenAPI spec ("pulumi-codegen").
  Local copy: /Users/trond/go/pkg/mod/github.com/pulumi/pulumi-cloud-sdk/go@v1.20261104.0
  If you write the server in Go, you can import sdk/go/common/apitype directly and get exact wire shapes.
- pkg/backend/httpstate/backend.go — high-level flow (login, stack ops, update lifecycle; BeginUpdate at ~1908).
- pkg/backend/httpstate/*_test.go use httptest.NewServer fakes (login_test.go, backend_test.go,
  snapshot_test.go) — good reference for minimal responses.
- doc.go warning: "This client is not versioned, and not intended for external use at this time."

## 3. HTTP conventions

- JSON bodies, `Content-Type: application/json`. CLI sends `Accept-Encoding: gzip`, and request bodies may be
  gzip-compressed (`Content-Encoding: gzip`) for large payloads such as checkpoints. Support decompressing
  request bodies. (Check api.go for the threshold.)
- `Accept: application/vnd.pulumi+<N>` API-version header (acceptAPIVersionHeader in api.go). Can be ignored.
- Auth header: `Authorization: token <access-token>` for normal calls;
  `Authorization: update-token <lease-token>` for calls inside an update (checkpoint, events, renew_lease,
  complete). Token kinds: api.go:164-172.
- Go `[]byte` fields serialize as base64 strings in JSON (encrypt/decrypt plaintext/ciphertext).
- Errors: return non-2xx with `{"code": <int>, "message": "..."}` (apitype.ErrorResponse). 404 on GET stack
  means "stack does not exist"; 409 means conflict (e.g. an update is already in progress).
- Login: `pulumi login http://host` prompts for an access token, or reads PULUMI_ACCESS_TOKEN. It then calls
  GET /api/user. Credentials are stored in ~/.pulumi/credentials.json keyed by URL.
- Also called, and fine to 404 or return a stub: GET /api/cli/version (version check; set
  PULUMI_SKIP_UPDATE_CHECK=true to skip).

## 4. Minimal endpoint set

Path prefix for a stack: /api/stacks/{org}/{project}/{stack}
Update path: /api/stacks/{org}/{project}/{stack}/{kind}/{updateID}, where kind is update | preview | refresh |
destroy | import.

### Identity
- GET /api/capabilities -> `{"capabilities": []}`
- GET /api/user -> serviceUser (client.go ~ line 580):
  `{"id","githubLogin" (REQUIRED, non-empty),"name","email","avatarUrl",
    "organizations":[{"githubLogin" (REQUIRED),"name","avatarUrl"}], "identities":[], "tokenInfo":{...}?}`
- GET /api/user/organizations/default -> `{"GitHubLogin": "<org>"}` (UNVERIFIED casing; check
  GetDefaultOrg in client.go). Used to pick the default org when stack names have no org.
- GET /api/user/stacks?organization=&project=&tagName=&tagValue=&continuationToken=
  -> ListStacksResponse `{"stacks":[StackSummary], "continuationToken"?}`
  StackSummary: `{id, orgName, projectName, stackName, lastUpdate?(unix s), resourceCount?}`

### Stacks
- HEAD /api/stacks/{org}/{project} -> 200 if the project exists, 404 otherwise (DoesProjectExist).
- POST /api/stacks/{org}/{project} with CreateStackRequest
  `{stackName, tags?, teams?, state?: UntypedDeployment, config?}` -> `{}`
  (CreateStackResponse; messages/managedEnvironment optional)
  UNVERIFIED: the route table lists POST /api/stacks/{orgName}; confirm which path CreateStack uses
  (client.go:1306).
- GET /api/stacks/{org}/{project}/{stack} -> apitype.Stack
  `{id, orgName, projectName, stackName, activeUpdate:"", tags:{}, version:<int>, currentOperation?}`
- DELETE .../{stack}[?force=true] -> 204. Refuse if resources exist unless force.
- POST .../rename `{newName, newProject}`
- PATCH .../tags with map<string,string> (replace tags)
- GET .../export[/{version}] -> UntypedDeployment `{version:3, features?:[], deployment:{...}}`
- POST .../import with UntypedDeployment -> `{"updateId": "..."}`. The CLI then polls
  GET .../import/{updateId} until status is terminal (see GetUpdateEvents below).
- GET .../updates?pageSize=&page= -> `{"updates":[UpdateInfo]}` (history)
  UpdateInfo: `{kind,startTime,message,environment,config,result:"succeeded"|"failed"|"in-progress",endTime,
  version,resourceChanges?,resourceCount?}`
- GET .../updates/latest -> latest UpdateInfo (used by GetLatestConfiguration for `pulumi config refresh`)
- PUT .../config — only for service-backed stack config (StackConfig); can 404 initially.

### Secrets (the managed-encryption feature)
- POST .../encrypt `{"plaintext": b64}` -> `{"ciphertext": b64}`
- POST .../decrypt `{"ciphertext": b64}` -> `{"plaintext": b64}`
- Optional: advertise capability "batch-encrypt" and implement
  POST .../batch-encrypt `{"plaintexts":[b64]}` -> `{"ciphertexts":[b64]}` and
  POST .../batch-decrypt `{"ciphertexts":[b64]}` -> `{"plaintexts": {ciphertext->plaintext}}`
  (UNVERIFIED exact shapes; see BatchEncryptRequest/BatchDecryptResponse in sdk/go/common/apitype/stacks.go).
- Ciphertext should be bound to the stack (e.g. AAD = org/project/stack) so it can't be replayed elsewhere.
  The ciphertext is opaque to the CLI; it is stored in Pulumi.<stack>.yaml config and in state.
- The secrets provider recorded in state will be type "service". Keep stack identity stable across
  rename (or re-encrypt).

### Update lifecycle (pulumi up / preview / refresh / destroy)
1. POST /api/stacks/{o}/{p}/{s}/{update|preview|refresh|destroy} with UpdateProgramRequest
   `{name, runtime, main, description, options:{...}, config:{k:{string,secret,object}}, metadata:{message,
   environment:{}}}` -> UpdateProgramResponse `{"updateID": "<uuid>"}`
2. POST .../{kind}/{updateID} with StartUpdateRequest `{tags?, journalVersion?}` -> StartUpdateResponse
   `{"version": <next stack version, or current for previews>, "token": "<lease token>",
     "tokenExpiration": <unix seconds>, "journalVersion": 0}`
   Return journalVersion 0 (or omit it) so the CLI doesn't use journaling.
   Reject with 409 if the stack already has an active update (this is the locking mechanism).
3. During the update (Authorization: update-token <lease>):
   - POST .../renew_lease `{token, duration:<seconds>}` -> `{token, tokenExpiration}`
   - PATCH .../checkpoint PatchUpdateCheckpointRequest `{isInvalid, version:3, features?, deployment:{...}}`
     -> store as the latest state for the stack. This is sent many times (after each step), so it must be
     idempotent and fast.
   - POST .../events/batch `{"events":[EngineEvent]}` -> 200 (you can store or discard; used for the
     console log and `pulumi logs`).
     Possibly POST .../events (single); implement both as no-ops at first.
4. POST .../complete CompleteUpdateRequest `{status:"succeeded"|"failed"|"cancelled", outputs?,
   secretsProviders?}` -> 200. Release the lock, bump stack.version (not for previews), and record history.
- GET .../{kind}/{updateID}[?continuationToken=] -> UpdateResults `{status, events:[], continuationToken?}`
  (used for import polling and `pulumi cancel` flows).
- POST /api/stacks/{o}/{p}/{s}/cancel (or similar) for `pulumi cancel` — UNVERIFIED path; grep
  CancelUpdate in client.go.
- Previews: same flow, but the CLI does not send checkpoints, and version is not bumped.

## 5. Storage design (suggested)

- Postgres (or SQLite for the prototype) tables:
  orgs, users, access_tokens (hashed), projects, stacks(org, project, name, tags jsonb, version, active_update,
  dek_wrapped), updates(id, stack_id, kind, status, version, start/end, metadata jsonb, lease_token_hash,
  lease_expires), checkpoints(stack_id, version, deployment jsonb or blob), events(update_id, seq, jsonb).
- Store only the latest checkpoint per stack, plus a snapshot per completed version (history/export by version).
- Locking: a single active update per stack, enforced in a transaction; lease expiry frees stuck locks.
- Encryption: per-stack DEK (AES-256-GCM), wrapped with a master KEK from env/KMS/Vault. Nonce || ct, base64.

## 6. Recommended stack

- Go: reuse github.com/pulumi/pulumi/sdk/v3/go/common/apitype for exact wire types and avoid shape drift.
  Router: chi or net/http 1.22 patterns. The CLI uses gorilla/mux route templates you can copy verbatim from
  api_endpoints.go.
- Build order: capabilities + /api/user, then stacks CRUD, then encrypt/decrypt, then the update lifecycle,
  then export/import, then history.
- Log every unknown route (method + path + body) with a 404, so you can discover what the CLI calls.

## 7. Gotchas

- The API is unversioned and private; new CLI versions add paths. Pin the CLI version in tests and keep
  /api/capabilities empty unless you implement a feature fully.
- /api/user must return non-empty githubLogin values or login fails with "unexpected response from server".
- Org name: stack refs are org/project/stack. The default org comes from /api/user/organizations/default or
  the first org.
- The CLI emits Pulumi Cloud–specific hints and calls (Neo, Copilot, deployments, insights, policy packs,
  github-app integration, resource summary). Most degrade quietly on 404, but some may print warnings.
  Setting PULUMI_SKIP_UPDATE_CHECK=true and not advertising those capabilities helps.
- Console URLs: the CLI prints "View in browser" links derived from the API URL (api.* -> app.*). This is
  cosmetic. (Check CloudConsoleURL in pkg/backend/httpstate/console.go.)
- Large checkpoints: accept gzip request bodies and set a generous max body size (tens of MB).
- Use a 2xx status with an empty JSON object where the CLI expects a body; some calls pass nil and ignore it.
- Licensing: Pulumi sells self-hosted Pulumi Cloud. Consider its terms if this is for commercial use.

## 8. End-to-end test plan

1. Run the server on a whamming-claimed port: PORT=$(whamming port claim --prefer 8080 --purpose "pulumi selfhosted").
2. export PULUMI_ACCESS_TOKEN=<token seeded in server>; export PULUMI_SKIP_UPDATE_CHECK=true
   pulumi login http://localhost:$PORT
   pulumi whoami -v
3. mkdir /tmp/x && cd /tmp/x && pulumi new random-typescript --yes -s <org>/demo
   (or a YAML program, which needs no language toolchain: `pulumi new yaml`). Use the
   pulumi-random provider so no cloud credentials are needed.
4. pulumi config set --secret mysecret hunter2  -> must hit /encrypt; check Pulumi.demo.yaml has `secure:`.
5. pulumi up --yes; pulumi stack output; pulumi stack export > s.json; pulumi stack import < s.json
6. pulumi refresh --yes; pulumi preview; pulumi stack history; pulumi stack ls; pulumi stack tag set a b
7. Kill pulumi mid-update and verify `pulumi cancel` or the lease-expiry behaviour.
8. pulumi destroy --yes; pulumi stack rm --yes
9. Run with `-v=9 --logtostderr --logflow` (or PULUMI_DEBUG_COMMANDS) to see every HTTP call the CLI makes;
   compare against your unknown-route log.
- Automate the above as a Go test or a shell script in CI, pinned to a CLI version.
