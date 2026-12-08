-- offline agent detection: set when heartbeats stop, cleared by the next heartbeat.

ALTER TABLE agents ADD COLUMN offline_since DATETIME(6) NULL;
