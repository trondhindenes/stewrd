-- Key rotation (TH-480). A stack's data key has versions: stacks.dek is the current one, older
-- versions stay in stack_old_keys so existing ciphertexts remain readable. wrapped_at records when
-- each key was last wrapped, so a re-wrap of every key can resume where it stopped.
ALTER TABLE stacks
	ADD COLUMN dek_version    INTEGER NOT NULL DEFAULT 0,
	ADD COLUMN dek_wrapped_at BIGINT  NOT NULL DEFAULT 0;

CREATE TABLE stack_old_keys (
	stack_id     TEXT    NOT NULL REFERENCES stacks(id) ON DELETE CASCADE,
	version      INTEGER NOT NULL,
	dek          BYTEA   NOT NULL,
	dek_provider TEXT    NOT NULL,
	wrapped_at   BIGINT  NOT NULL DEFAULT 0,
	retired      BIGINT  NOT NULL,
	PRIMARY KEY (stack_id, version)
);

-- wrapped_at / dek_wrapped_at are unix microseconds.
