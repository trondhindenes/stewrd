-- Single sign-on (TH-476).

-- Team memberships say where they came from: set by an admin ('manual') or from the identity
-- provider's groups at sign-in ('sso'). Signing in only ever changes 'sso' memberships.
ALTER TABLE team_members ADD COLUMN source TEXT NOT NULL DEFAULT 'manual' CHECK (source IN ('manual', 'sso'));

-- In-flight OIDC sign-ins: state, nonce and PKCE verifier, kept in the database so the callback
-- can land on any app server.
CREATE TABLE oidc_states (
	state_hash TEXT PRIMARY KEY,
	nonce      TEXT   NOT NULL,
	verifier   TEXT   NOT NULL,
	next       TEXT   NOT NULL,
	expires    BIGINT NOT NULL
);
