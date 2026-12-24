-- dba_logs_all: read-only views across env databases (docs/log-collection.md 6.1).
-- Grant SELECT here only to people who may read every env.

CREATE DATABASE IF NOT EXISTS dba_logs_all;

CREATE OR REPLACE VIEW dba_logs_all.logs AS
    SELECT * FROM merge(REGEXP('^dba_logs_(prod|stg|dev)$'), '^logs$');
CREATE OR REPLACE VIEW dba_logs_all.slow_queries AS
    SELECT * FROM merge(REGEXP('^dba_logs_(prod|stg|dev)$'), '^slow_queries$');
CREATE OR REPLACE VIEW dba_logs_all.query_events AS
    SELECT * FROM merge(REGEXP('^dba_logs_(prod|stg|dev)$'), '^query_events$');
CREATE OR REPLACE VIEW dba_logs_all.change_events AS
    SELECT * FROM merge(REGEXP('^dba_logs_(prod|stg|dev)$'), '^change_events$');
CREATE OR REPLACE VIEW dba_logs_all.events AS
    SELECT * FROM merge(REGEXP('^dba_logs_(prod|stg|dev|global)$'), '^events$');
