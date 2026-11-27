-- The audit log (TH-477): who did what, when, from where, to what, and whether it was allowed.
-- stewrd only ever inserts into it; rows are removed only by the retention job.
CREATE TABLE audit_log (
	id         BIGSERIAL PRIMARY KEY,
	time       BIGINT NOT NULL,
	actor_kind TEXT   NOT NULL,           -- user, team, org or anonymous
	actor      TEXT   NOT NULL,
	token_id   TEXT   NOT NULL DEFAULT '', -- empty for console sessions
	via        TEXT   NOT NULL,           -- api, console or cli
	ip         TEXT   NOT NULL DEFAULT '',
	action     TEXT   NOT NULL,
	target     TEXT   NOT NULL DEFAULT '',
	result     TEXT   NOT NULL,           -- ok, denied or failed
	details    JSONB  NOT NULL DEFAULT '{}'
);
CREATE INDEX audit_log_time ON audit_log (time);
CREATE INDEX audit_log_actor ON audit_log (actor, id);
CREATE INDEX audit_log_action ON audit_log (action, id);
CREATE INDEX audit_log_target ON audit_log (target, id);

-- Who started each operation, so its completion (authenticated only by the lease token) can be
-- attributed.
ALTER TABLE updates
	ADD COLUMN started_by_kind TEXT NOT NULL DEFAULT '',
	ADD COLUMN started_by      TEXT NOT NULL DEFAULT '';
