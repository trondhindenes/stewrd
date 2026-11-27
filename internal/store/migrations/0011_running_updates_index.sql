-- The stewrd_active_operations metric counts running operations on every scrape.
CREATE INDEX updates_running ON updates (status) WHERE status = 'running';
