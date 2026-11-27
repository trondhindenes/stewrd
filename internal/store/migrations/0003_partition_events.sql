-- Engine events become a partitioned table (TH-473), one partition per calendar month (UTC) of the
-- operation's creation time. All of an operation's events land in the same partition, so whole
-- months of expired events can be dropped cheaply. stewrd creates upcoming partitions itself;
-- events_default only catches anything outside them.
ALTER TABLE events RENAME TO events_unpartitioned;

CREATE TABLE events (
	update_id      TEXT   NOT NULL REFERENCES updates(id) ON DELETE CASCADE,
	update_created BIGINT NOT NULL,
	pos            BIGINT NOT NULL,
	seq            INTEGER NOT NULL,
	body           JSONB  NOT NULL,
	PRIMARY KEY (update_id, pos, update_created),
	UNIQUE (update_id, seq, update_created)
) PARTITION BY RANGE (update_created);

CREATE TABLE events_default PARTITION OF events DEFAULT;

-- Partitions for every month that already has operations, plus the current month.
DO $$
DECLARE
	m timestamptz;
BEGIN
	FOR m IN
		SELECT DISTINCT date_trunc('month', to_timestamp(created) AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' FROM updates
		UNION
		SELECT date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'
	LOOP
		EXECUTE format('CREATE TABLE IF NOT EXISTS %I PARTITION OF events FOR VALUES FROM (%s) TO (%s)',
			'events_' || to_char(m AT TIME ZONE 'UTC', 'YYYY_MM'),
			extract(epoch FROM m)::bigint,
			extract(epoch FROM (m + interval '1 month'))::bigint);
	END LOOP;
END $$;

INSERT INTO events (update_id, update_created, pos, seq, body)
SELECT e.update_id, u.created, e.pos, e.seq, e.body
FROM events_unpartitioned e JOIN updates u ON u.id = e.update_id;

DROP TABLE events_unpartitioned;

-- Set when retention deletes an operation's events, so the console can say so.
ALTER TABLE updates ADD COLUMN events_expired BOOLEAN NOT NULL DEFAULT false;
