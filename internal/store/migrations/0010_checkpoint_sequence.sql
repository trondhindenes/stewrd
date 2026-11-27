-- Delta checkpoints (TH-482): the sequence number of the change that produced the draft, so
-- retried requests are recognised and deltas apply to the right base text.
ALTER TABLE checkpoint_drafts ADD COLUMN seq INTEGER NOT NULL DEFAULT 0;
