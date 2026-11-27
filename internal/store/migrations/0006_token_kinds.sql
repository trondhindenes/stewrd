-- Access tokens become personal, team or org tokens (TH-475), with an optional access level cap,
-- stack scope and expiry. Existing tokens are personal tokens without a cap.
ALTER TABLE tokens RENAME COLUMN user_login TO owner;
ALTER TABLE tokens
	ADD COLUMN id           TEXT,
	ADD COLUMN kind         TEXT   NOT NULL DEFAULT 'personal' CHECK (kind IN ('personal', 'team', 'org')),
	ADD COLUMN level        TEXT   NOT NULL DEFAULT 'admin' CHECK (level IN ('read', 'write', 'admin')),
	ADD COLUMN stacks       TEXT[] NOT NULL DEFAULT '{}',
	ADD COLUMN expires      BIGINT,
	ADD COLUMN last_used_ip TEXT   NOT NULL DEFAULT '',
	ADD COLUMN created_by   TEXT   NOT NULL DEFAULT '';
UPDATE tokens SET id = substr(hash, 1, 16) WHERE id IS NULL;
ALTER TABLE tokens ALTER COLUMN id SET NOT NULL;
CREATE UNIQUE INDEX tokens_id ON tokens (id);
CREATE INDEX tokens_owner ON tokens (kind, owner);

-- 0 means tokens may live forever.
INSERT INTO settings (key, value) VALUES ('token_max_lifetime_seconds', '0') ON CONFLICT DO NOTHING;
