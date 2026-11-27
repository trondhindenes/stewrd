-- Users, teams and stack access (TH-474, ADR 0001). The installation has one org; roles are
-- member or admin; teams are given access levels on stacks and never own them.
CREATE TABLE users (
	login    TEXT PRIMARY KEY,
	name     TEXT NOT NULL DEFAULT '',
	email    TEXT NOT NULL DEFAULT '',
	role     TEXT NOT NULL DEFAULT 'member' CHECK (role IN ('member', 'admin')),
	disabled BOOLEAN NOT NULL DEFAULT false,
	created  BIGINT NOT NULL
);

-- Everyone who already has a token or session becomes a member.
INSERT INTO users (login, created)
SELECT user_login, extract(epoch FROM now())::bigint FROM tokens
UNION
SELECT user_login, extract(epoch FROM now())::bigint FROM sessions
ON CONFLICT DO NOTHING;

CREATE TABLE teams (
	name    TEXT PRIMARY KEY,
	created BIGINT NOT NULL
);

CREATE TABLE team_members (
	team  TEXT NOT NULL REFERENCES teams(name) ON DELETE CASCADE,
	login TEXT NOT NULL REFERENCES users(login) ON DELETE CASCADE,
	PRIMARY KEY (team, login)
);

CREATE TABLE stack_access (
	stack_id TEXT NOT NULL REFERENCES stacks(id) ON DELETE CASCADE,
	kind     TEXT NOT NULL CHECK (kind IN ('user', 'team')),
	name     TEXT NOT NULL,
	level    TEXT NOT NULL CHECK (level IN ('read', 'write', 'admin')),
	PRIMARY KEY (stack_id, kind, name)
);
CREATE INDEX stack_access_principal ON stack_access (kind, name);

CREATE TABLE settings (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
INSERT INTO settings (key, value) VALUES ('default_access_level', 'read');
