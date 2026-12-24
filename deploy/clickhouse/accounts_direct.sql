-- Optional: per-env insert account for DB server agents set to sink "direct"
-- (docs/log-collection.md 5.1, 6.5). apply.sh direct <env> runs this.

CREATE USER IF NOT EXISTS ingest___ENV__ IDENTIFIED WITH sha256_password BY '__PW_INGEST__';
GRANT INSERT ON dba_logs___ENV__.logs, INSERT ON dba_logs___ENV__.slow_queries, INSERT ON dba_logs___ENV__.query_events, INSERT ON dba_logs___ENV__.change_events TO ingest___ENV__;
