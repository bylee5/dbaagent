-- analyzer: the separate log analysis system (docs/log-collection.md 6.5, LA46).
-- SELECT on every dba_logs_* database (the diag tables included) and the table and part sizes.
-- apply.sh accounts runs this when CH_PW_ANALYZER is set; the password is never written to disk.

CREATE USER IF NOT EXISTS analyzer IDENTIFIED WITH sha256_password BY '__PW_ANALYZER__';

GRANT SELECT ON dba_logs_prod.*, SELECT ON dba_logs_stg.*, SELECT ON dba_logs_dev.*, SELECT ON dba_logs_global.*, SELECT ON dba_logs_all.* TO analyzer;
GRANT SELECT ON system.tables, SELECT ON system.parts, SELECT ON system.columns TO analyzer;
