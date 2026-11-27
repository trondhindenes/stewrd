# The unmodified pulumi CLI is the only client

Users point the normal `pulumi` CLI at stewrd and change nothing else: no fork, wrapper or plugin. So stewrd mirrors Pulumi Cloud's REST API, which is private and unversioned, follows its wire formats exactly (by importing Pulumi's own `apitype` package), and must keep up as new CLI releases add calls. We support CLI releases from the last three months, tested against the latest release plus two or three recent ones, and treat any route the CLI calls that we don't handle as a bug.

## Consequences

- Features the CLI has no flow for are out of scope rather than worked around with our own tooling. CI OIDC token exchange was deferred for this reason.
- Behaviour that looks odd in isolation (e.g. "update" in the URL of a refresh, rewriting the secrets provider's stack name on rename) is there because the CLI expects it. Don't "fix" it without checking the CLI.
