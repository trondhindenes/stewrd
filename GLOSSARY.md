# stewrd

A self-hosted backend for the `pulumi` CLI, installed by a company to keep its infrastructure state, secrets and update history in-house.

## Language

**Installation**:
One running deployment of stewrd, operated by one company for its own people and teams.
_Avoid_: Tenant, instance, cluster

### Stacks and operations

**Org**:
The namespace that owns stacks, and the first part of every stack name (`org/project/stack`).
_Avoid_: Organization (in prose, fine), account, workspace

**Project**:
A named Pulumi program; the second part of a stack name. Stacks are grouped under it.

**Stack**:
One deployed instance of a project, such as `acme/web/prod`, with its own config, secrets, state and history.
_Avoid_: Environment, workspace

**Operation**:
Any single run against a stack: an update, preview, refresh, destroy or import. Each one has a status and its own timeline.
_Avoid_: Update (as the generic word), run, job, deployment

**Update**:
The operation kind that `pulumi up` performs, which changes infrastructure to match the program.
_Avoid_: Using "update" for operations in general

**Preview**:
An operation that computes planned changes without making them. It never changes the stack's state.

**Version**:
A numbered point in a stack's history, created by each completed operation that changes state.
_Avoid_: Revision

**Checkpoint**:
The complete recorded state of a stack (its resources and outputs) at a version.
_Avoid_: Snapshot, statefile

**Lease**:
The time-limited lock an operation holds on its stack while it runs. Only one operation can hold a stack's lease at a time.
_Avoid_: Lock (in prose, fine)

### Secrets and keys

**Secret**:
A value the user marked secret (in config or outputs). It's only ever stored encrypted.

**Data key**:
The per-stack key that encrypts and decrypts that stack's secrets.
_Avoid_: DEK (in prose)

**Master key**:
The key that protects every stack's data key. Whoever holds it can read every secret in the installation.
_Avoid_: Root key, KEK (in prose)

**Key provider**:
Where an installation's master key comes from. It's either a key service or a secret store.
_Avoid_: Secrets backend, secrets provider (Pulumi uses that for something else)

**Key service**:
A key provider that keeps the master key to itself and wraps and unwraps data keys on request, such as Vault Transit or a cloud KMS.

**Secret store**:
A system that stores values and hands them back, such as Vault KV or Google Secret Manager. As a key provider, it gives the master key to stewrd.

**Secret reference** _(not built yet)_:
A config value that points at a secret held in an external secret store, instead of containing it.

### People and access

**User**:
A person who signs in to the installation.
_Avoid_: Account, login

**Team**:
A named group of users within the org. A team is given access to stacks; it never owns them.
_Avoid_: Group (that's the identity provider's word)

**Role**:
What a user may do across the whole org: Member or Admin.
_Avoid_: Permission, access level

**Access level**:
What a user or team may do with one stack: Read (view and preview), Write (also run every other operation, destroy included, change config and rename) or Admin (also delete the stack and manage access).
_Avoid_: Permission, role

**Default access level**:
The access level every member of the org has on stacks they haven't been given anything more specific for.

**Access token**:
A credential that the CLI or a script presents to stewrd in place of a password. It's a personal token, a team token or an org token.
_Avoid_: API key, PAT

**Personal token**:
An access token that acts as the user who created it, with that user's access.

**Team token**:
An access token that acts as a team, with that team's access, independent of any one person.

**Org token**:
An access token for automation such as CI, with its own explicit access level, recorded as the org rather than a person.
_Avoid_: Service account token, machine token

**Personal org** _(not supported)_:
A one-person org named after a user. stewrd deliberately doesn't have them, so no stack belongs to a single person.
