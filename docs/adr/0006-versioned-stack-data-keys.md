# Stack data keys are versioned, and old versions are kept

Rotating a stack's data key adds a new version; earlier versions stay available for decryption. Each ciphertext names its key version (format 0x02 with a 4-byte version, which is also part of the authenticated data; format 0x01 means version 0), so stewrd decrypts with the right one. We keep old versions because the pulumi CLI reuses an existing ciphertext for an unchanged secret, so ciphertexts from before a rotation remain in `Pulumi.<stack>.yaml` and in state indefinitely. To move everything to the new version, users run `pulumi stack change-secrets-provider default`, which re-encrypts the stack's config and state (verified in `scripts/e2e.sh`).

## Considered options

- **Re-encrypting server-side:** stewrd can't, because config ciphertexts live in the user's repository, not in stewrd.
- **Dropping old versions after a grace period:** that would silently break stacks whose secrets were never re-encrypted. Removing old versions stays a deliberate, manual decision.
