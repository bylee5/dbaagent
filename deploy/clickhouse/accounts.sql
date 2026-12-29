-- ClickHouse accounts for log analysis (docs/log-collection.md 6.5).
-- apply.sh fills the __PW_*__ placeholders from environment variables and
-- never writes them to disk. Insert accounts get INSERT only, no SELECT.

CREATE USER IF NOT EXISTS relay IDENTIFIED WITH sha256_password BY '__PW_RELAY__';
CREATE USER IF NOT EXISTS ingest_collector IDENTIFIED WITH sha256_password BY '__PW_COLLECTOR__';
CREATE USER IF NOT EXISTS events IDENTIFIED WITH sha256_password BY '__PW_EVENTS__';
CREATE USER IF NOT EXISTS reader IDENTIFIED WITH sha256_password BY '__PW_READER__';

GRANT INSERT ON dba_logs_prod.logs, INSERT ON dba_logs_prod.slow_queries, INSERT ON dba_logs_prod.query_events, INSERT ON dba_logs_prod.change_events TO relay, ingest_collector;
GRANT INSERT ON dba_logs_stg.logs, INSERT ON dba_logs_stg.slow_queries, INSERT ON dba_logs_stg.query_events, INSERT ON dba_logs_stg.change_events TO relay, ingest_collector;
GRANT INSERT ON dba_logs_dev.logs, INSERT ON dba_logs_dev.slow_queries, INSERT ON dba_logs_dev.query_events, INSERT ON dba_logs_dev.change_events TO relay, ingest_collector;

GRANT INSERT ON dba_logs_prod.events, INSERT ON dba_logs_stg.events, INSERT ON dba_logs_dev.events, INSERT ON dba_logs_global.events TO events;

GRANT SELECT ON dba_logs_prod.*, SELECT ON dba_logs_stg.*, SELECT ON dba_logs_dev.*, SELECT ON dba_logs_global.*, SELECT ON dba_logs_all.* TO reader;
GRANT SELECT ON system.tables, SELECT ON system.parts TO reader; -- the storage tab (9 ④)
GRANT SELECT ON system.disks TO reader; -- free space on the system page (webui.md 6.15)

-- diagnostic captures (docs/diag.md 6.1, schema version 3): the controller inserts and deletes as relay
GRANT INSERT, ALTER DELETE ON dba_logs_prod.diag_captures, INSERT, ALTER DELETE ON dba_logs_prod.diag_bundles, INSERT, ALTER DELETE ON dba_logs_prod.diag_sessions, INSERT, ALTER DELETE ON dba_logs_prod.diag_status, INSERT, ALTER DELETE ON dba_logs_prod.diag_os TO relay;
GRANT INSERT, ALTER DELETE ON dba_logs_stg.diag_captures, INSERT, ALTER DELETE ON dba_logs_stg.diag_bundles, INSERT, ALTER DELETE ON dba_logs_stg.diag_sessions, INSERT, ALTER DELETE ON dba_logs_stg.diag_status, INSERT, ALTER DELETE ON dba_logs_stg.diag_os TO relay;
GRANT INSERT, ALTER DELETE ON dba_logs_dev.diag_captures, INSERT, ALTER DELETE ON dba_logs_dev.diag_bundles, INSERT, ALTER DELETE ON dba_logs_dev.diag_sessions, INSERT, ALTER DELETE ON dba_logs_dev.diag_status, INSERT, ALTER DELETE ON dba_logs_dev.diag_os TO relay;
