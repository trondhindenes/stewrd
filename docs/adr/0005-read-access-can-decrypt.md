# Read access to a stack is enough to decrypt its secrets

Anyone with Read access to a stack can have stewrd decrypt that stack's secrets, as in Pulumi Cloud. Requiring Write would stop read-only users from running `pulumi preview` (which decrypts config) and break StackReferences to stacks with secret outputs. The audit log records every decryption, single or batch, so read access to secrets stays traceable rather than restricted.
