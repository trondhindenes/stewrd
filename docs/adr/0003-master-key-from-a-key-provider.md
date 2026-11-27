# The master key comes from a key provider, Google Cloud KMS first

Each stack's secrets are encrypted with its own data key, and only the data keys are protected by the installation's master key. The master key comes from a pluggable key provider: preferably a key service that never reveals it (Google Cloud KMS first, since we run on GCP; Vault Transit and AWS KMS later), or more cheaply a secret store that hands it to stewrd (e.g. Google Secret Manager). A local key file stays allowed in production, with a loud warning, so a small installation without KMS can still run.

## Considered options

- **Encrypting every secret through the key provider directly:** simpler, but one provider call per secret makes updates slow and expensive, and ties availability to the provider on every request. Wrapping only data keys means one call per stack, which can be cached.
- **Refusing a local key file in production:** safer on paper, but it pushes small installations into worse workarounds, such as keys committed to repositories.
- **Secret references** (config values pointing at secrets in an external store) are a separate, later feature, not a way of supplying the master key.
