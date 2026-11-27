# An installation serves one company: one org, teams, no personal orgs

stewrd is installed by a company for its own people. An installation has one org that owns every stack, and teams inside it are given access to stacks (Read, Write or Admin) but never own them. There are no personal orgs, so no stack belongs to a single person and nothing is stranded when someone leaves. We don't build strong multi-tenancy (isolated customers sharing an installation) or a hosted multi-customer service.

## Considered options

- **Several orgs per installation** (e.g. one per department): harder separation, but teams and tokens can't span orgs, so they get duplicated. The data model keeps orgs, so this stays possible later.
- **Personal orgs, as in Pulumi Cloud:** convenient for experiments, but stacks end up owned by individuals.
- **Multi-tenant SaaS:** rejected. It raises the bar on isolation, security and licensing far beyond what an internal tool needs.
