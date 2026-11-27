-- Checkpoint contents move to the blob store (TH-471). Rows keep the metadata; `deployment` stays
-- only for rows written before this migration.
ALTER TABLE checkpoints ALTER COLUMN deployment DROP NOT NULL;
ALTER TABLE checkpoints
	ADD COLUMN object_key TEXT,
	ADD COLUMN size       BIGINT NOT NULL DEFAULT 0,
	ADD COLUMN sha256     TEXT   NOT NULL DEFAULT '';
CREATE INDEX checkpoints_object ON checkpoints (object_key);

-- The latest in-progress checkpoint of a running operation. The CLI sends one after every step,
-- far more often than object storage accepts writes to one object, so it's buffered here and only
-- becomes an object when the operation completes, is cancelled, or its lease is taken over.
CREATE TABLE checkpoint_drafts (
	update_id  TEXT PRIMARY KEY REFERENCES updates(id) ON DELETE CASCADE,
	deployment BYTEA  NOT NULL,
	updated    BIGINT NOT NULL
);
