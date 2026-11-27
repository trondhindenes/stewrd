-- Which key provider wrapped each stack's data key (TH-479), e.g. "gcpkms:projects/…" or
-- "local:<fingerprint>". Empty means the local master key file, from before this was recorded.
ALTER TABLE stacks ADD COLUMN dek_provider TEXT NOT NULL DEFAULT '';
