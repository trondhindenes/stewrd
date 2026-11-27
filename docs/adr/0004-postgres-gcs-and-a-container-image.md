# Postgres only, checkpoints in GCS, and we ship a container image

Metadata lives in Postgres (CloudNativePG on Kubernetes in our setup), and checkpoint contents live in object storage, Google Cloud Storage first, because they're large and every version is kept. SQLite is dropped, even for development: local development and tests run Postgres and a GCS stand-in through Docker Compose, so there's one storage code path and it matches production. What stewrd delivers is a plain container image and a documented configuration. How an installation is deployed (Helm, Pulumi, anything else) is up to whoever installs it.

## Considered options

- **Keeping SQLite for development:** zero-setup trials, but every storage change would need two implementations, and Postgres-only features (such as notifications for the live view) would need workarounds.
- **Checkpoints as database rows:** simpler, but bloats Postgres and its backups as stacks grow.
- **Shipping a Helm chart or a Pulumi program for installation:** out of scope; installers already have their own tooling.
