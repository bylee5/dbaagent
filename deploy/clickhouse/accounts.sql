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
