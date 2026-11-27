# Backup and restore

A stewrd installation has three parts. A restore needs all three, from compatible points in time:

| Part | Holds | Without it |
|---|---|---|
| **Postgres** | stacks, version history and metadata, in-progress checkpoints, users, teams, token hashes, the audit log, every stack's *wrapped* data keys | stewrd knows nothing |
| **Checkpoint bucket** (`STEWRD_CHECKPOINT_STORE`) | each version's state (`stacks/<stack-id>/<version>-<hash>.json`) | Pulumi no longer knows what infrastructure exists |
| **Key material** (`STEWRD_KEY_PROVIDER`) | the master key that unwraps the data keys | every secret in every stack is unrecoverable |

Back the key material up **separately** from the database. Anyone with both a database backup and
the master key can read every secret.

Practise the restore: `scripts/restore-drill.sh` does a full backup and restore against the local
Docker Compose stack, and checks the result (see [Restore drill](#restore-drill)).

## Postgres: point-in-time recovery with CloudNativePG

Use continuous WAL archiving plus regular base backups, so you can restore to any moment, not just
to the last nightly dump. With CloudNativePG this is the Barman Cloud plugin writing to a GCS
bucket. Use a bucket of its own, not the checkpoint bucket. The manifests below follow the
CloudNativePG 1.26+ / Barman Cloud plugin API; check them against the versions you run.

```yaml
apiVersion: barmancloud.cnpg.io/v1
kind: ObjectStore
metadata:
  name: stewrd-backups
spec:
  configuration:
    destinationPath: gs://ACME-stewrd-pg-backups/
    googleCredentials:
      gkeEnvironment: true # Workload Identity: no key file
    wal:
      compression: gzip
  retentionPolicy: "30d" # how far back you can restore
---
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: stewrd-db
spec:
  instances: 3
  storage:
    size: 20Gi
  serviceAccountTemplate:
    metadata:
      annotations:
        iam.gke.io/gcp-service-account: stewrd-db-backup@PROJECT.iam.gserviceaccount.com
  plugins:
    - name: barman-cloud.cloudnative-pg.io
      isWALArchiver: true
      parameters:
        barmanObjectName: stewrd-backups
---
apiVersion: postgresql.cnpg.io/v1
kind: ScheduledBackup
metadata:
  name: stewrd-db-daily
spec:
  schedule: "0 0 3 * * *" # daily base backup; WAL fills the gaps in between
  cluster:
    name: stewrd-db
  method: plugin
  pluginConfiguration:
    name: barman-cloud.cloudnative-pg.io
```

The backup service account needs `roles/storage.objectAdmin` on the backup bucket. Turn on
object versioning or a soft-delete policy on that bucket too, so a compromised cluster can't
erase its own backups.

**Restoring** always creates a *new* cluster, bootstrapped from the backups up to a target time:

```yaml
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: stewrd-db-restored
spec:
  instances: 3
  storage:
    size: 20Gi
  bootstrap:
    recovery:
      source: origin
      recoveryTarget:
        targetTime: "2026-11-27 09:00:00+00" # leave out to replay all archived WAL
  externalClusters:
    - name: origin
      plugin:
        name: barman-cloud.cloudnative-pg.io
        parameters:
          barmanObjectName: stewrd-backups
          serverName: stewrd-db
```

Then point `STEWRD_DATABASE_URL` at the new cluster. stewrd runs any pending migrations on start.

## The checkpoint bucket: object versioning

Checkpoint objects are content-addressed and never rewritten. They are deleted, though:

- when a stack is removed (`pulumi stack rm`);
- when `STEWRD_KEEP_VERSIONS` prunes old versions;
- by accident.

If Postgres is restored to an earlier point in time, its metadata can refer to objects that were
deleted after that point. Keep deleted objects for at least as long as your Postgres recovery
window:

```sh
gcloud storage buckets update gs://ACME-stewrd-checkpoints --versioning
# delete non-current versions after 35 days (longer than the 30-day PITR window)
cat > lifecycle.json <<'EOF'
{"rule": [{"action": {"type": "Delete"}, "condition": {"daysSinceNoncurrentTime": 35}}]}
EOF
gcloud storage buckets update gs://ACME-stewrd-checkpoints --lifecycle-file=lifecycle.json
```

GCS soft delete (on by default, 7 days) does a similar job for a shorter window. If you use it
instead of versioning, set its retention to match your recovery window.

stewrd's service account needs `roles/storage.objectAdmin` on the checkpoint bucket, but nothing
that can change versioning, soft delete or lifecycle rules.

### After a restore: `stewrd check`

`stewrd check` compares the metadata in Postgres with the objects in the bucket:

```sh
stewrd check            # do the objects exist?
stewrd check -verify    # also read every object and compare its SHA-256 (slower)
stewrd check -json
```

- **MISSING / CORRUPT** (exit code 1): a version points at an object that doesn't exist, or whose
  contents don't match its recorded hash. Restore that object from its non-current version:

  ```sh
  gcloud storage ls --all-versions gs://ACME-stewrd-checkpoints/PREFIX/stacks/STACK-ID/
  gcloud storage cp "gs://ACME-stewrd-checkpoints/PREFIX/stacks/STACK-ID/7-abc….json#GENERATION" \
                    gs://ACME-stewrd-checkpoints/PREFIX/stacks/STACK-ID/7-abc….json
  ```

  Then run the check again.
- **orphaned** (exit code 0): an object that no version refers to. After a restore to an earlier
  point in time, these are typically versions written after that point. They also appear when an
  operation failed after writing its object, or is finishing while the check runs. They're
  harmless. Delete them once no operation is running, or leave them.

## Key material

The data keys in Postgres are useless without the master key that wraps them. Which part needs
protecting depends on `STEWRD_KEY_PROVIDER`:

**Cloud KMS (`gcpkms://…`):** the key material can't leave KMS, so you can't back it up. Protect it
from destruction instead:

- Create the key with the longest scheduled-destruction delay
  (`gcloud kms keys create … --destroy-scheduled-duration=120d`). A destroyed version can then still
  be restored during that time.
- Give stewrd only `roles/cloudkms.cryptoKeyEncrypterDecrypter` on that one key. Give destroy and
  disable rights (`roles/cloudkms.admin`) to a small break-glass group, not to people's daily
  identities or CI.
- **Never disable or destroy a key version** that still wraps data keys. KMS decrypts with whichever
  version encrypted. After rotating the KMS key, run `stewrd keys rewrap -all`. Only then can
  old versions be disabled, once they're no longer needed for restoring older database backups.
- Use a multi-region or dual-region key ring location (e.g. `europe`), if a region outage
  must not stop stewrd.

**Secret Manager (`gcpsm://…`):** the master key is a secret version you can read. Export it once to
an offline place that's separate from the database backups (e.g. a sealed password-manager
entry). Never destroy the secret version that's in use. Lock down IAM as for KMS.

**Local key file (`local`):** back up `<data>/master.key` (or the `STEWRD_MASTER_KEY` value) when it's
created, and again after `stewrd keys new-local-key`. Keep it apart from the database backups.
Retired key files (`master.key.retired-*`) are needed until `stewrd keys status` shows that nothing
is wrapped by them any more. That includes older database backups you might still restore.

**After a key rotation**, old database backups still contain data keys wrapped by the old key.
Keep old key material, and keep it configured in `STEWRD_PREVIOUS_KEY_PROVIDERS` after a restore,
for as long as you keep those backups.

## Restore procedure

1. **Key material first:** make sure the master key (and any previous providers) is reachable, as
   described above. Without it, nothing else matters.
2. **Postgres:** restore a new cluster to the chosen point in time.
3. **Checkpoint bucket:** use the same bucket (with versioning), or copy it, and point
   `STEWRD_CHECKPOINT_STORE` at it.
4. **`stewrd check -verify`** against the restored database and bucket. Fix every MISSING and CORRUPT
   object before letting users in.
5. **Start the servers**, then sign in and spot-check:
   - `pulumi stack export` for a few stacks;
   - `pulumi config get <secret>` in a project, which proves secrets decrypt;
   - `pulumi preview` shows the expected drift. If the restore point is older than the last
     changes, Pulumi doesn't know about resources created since then, so import or refresh them.
6. **Operations that were running at the restore point** appear as running. Their leases have
   expired, so the next operation on the stack marks them failed, keeping their last checkpoint. You
   can also run `pulumi cancel`.
7. **Tokens and sessions** are as they were at the restore point: tokens created later don't
   exist, and tokens revoked later work again. Review `Settings → Access tokens`.

## Restore drill

```sh
make dev
PORT=8080 scripts/restore-drill.sh
```

It builds a stack with two versions and secrets, backs it up (`pg_dump`, a copy of the checkpoint
objects, the master key), and restores everything into a fresh database, bucket prefix and data
directory. Then it checks:

- `stewrd check -verify` passes;
- the exported state matches the original;
- secrets decrypt from both config and state;
- `pulumi preview` shows no changes and the history is complete;
- `stewrd check` catches a deleted object.

In production, run the same checks against a scratch environment restored from your real backups
(a new CloudNativePG cluster from the object store, a copy of the bucket). Do it on a schedule,
e.g. quarterly, and after changing anything about backups or keys.
