CREATE TABLE tokens (
	hash       TEXT PRIMARY KEY,
	user_login TEXT NOT NULL,
	name       TEXT NOT NULL,
	created    BIGINT NOT NULL,
	last_used  BIGINT
);

CREATE TABLE sessions (
	hash       TEXT PRIMARY KEY,
	user_login TEXT NOT NULL,
	expires    BIGINT NOT NULL
);

CREATE TABLE stacks (
	id            TEXT PRIMARY KEY,
	org           TEXT NOT NULL,
	project       TEXT NOT NULL,
	name          TEXT NOT NULL,
	tags          JSONB NOT NULL DEFAULT '{}',
	version       INTEGER NOT NULL DEFAULT 0,
	active_update TEXT NOT NULL DEFAULT '',
	dek           BYTEA NOT NULL,
	created       BIGINT NOT NULL,
	UNIQUE (org, project, name)
);

CREATE TABLE updates (
	id               TEXT PRIMARY KEY,
	stack_id         TEXT NOT NULL REFERENCES stacks(id) ON DELETE CASCADE,
	kind             TEXT NOT NULL,
	status           TEXT NOT NULL,
	version          INTEGER NOT NULL DEFAULT 0,
	created          BIGINT NOT NULL,
	start_time       BIGINT NOT NULL DEFAULT 0,
	end_time         BIGINT NOT NULL DEFAULT 0,
	program          JSONB NOT NULL DEFAULT '{}',
	lease_hash       TEXT NOT NULL DEFAULT '',
	lease_expires    BIGINT NOT NULL DEFAULT 0,
	resource_changes JSONB,
	resource_count   INTEGER NOT NULL DEFAULT 0,
	-- Position of the last stored engine event; events are numbered under this row's lock so
	-- live viewers never skip an event that commits late.
	event_pos        BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX updates_stack ON updates (stack_id, version);

-- Checkpoint contents are kept verbatim (BYTEA, not JSONB) so exports round-trip exactly.
CREATE TABLE checkpoints (
	stack_id   TEXT NOT NULL REFERENCES stacks(id) ON DELETE CASCADE,
	version    INTEGER NOT NULL,
	deployment BYTEA NOT NULL,
	PRIMARY KEY (stack_id, version)
);

CREATE TABLE events (
	update_id TEXT NOT NULL REFERENCES updates(id) ON DELETE CASCADE,
	pos       BIGINT NOT NULL,
	seq       INTEGER NOT NULL,
	body      JSONB NOT NULL,
	PRIMARY KEY (update_id, pos),
	UNIQUE (update_id, seq)
);
