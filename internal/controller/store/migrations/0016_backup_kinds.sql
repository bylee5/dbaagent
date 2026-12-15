-- Backup redesign v0.2 (docs/backup-redesign.md 12, 14): auto and manual backups, settings per
-- server (off by default), PITR as its own switch.

-- Backups: kind (auto or manual), who ran a manual backup, who deleted one. Existing records
-- are auto (D7).
ALTER TABLE backups
  ADD COLUMN kind       VARCHAR(8)   NOT NULL DEFAULT 'auto',
  ADD COLUMN note       VARCHAR(500) NOT NULL DEFAULT '',
  ADD COLUMN created_by VARCHAR(255) NOT NULL DEFAULT '',
  ADD COLUMN deleted_by VARCHAR(255) NOT NULL DEFAULT '',
  ADD KEY backups_kind (kind, env, started_at);

-- Settings: method, mode, PITR.
ALTER TABLE backup_policies
  ADD COLUMN method       VARCHAR(16) NOT NULL DEFAULT 'logical',
  ADD COLUMN mode         VARCHAR(16) NOT NULL DEFAULT 'full',
  ADD COLUMN pitr_enabled BOOLEAN     NOT NULL DEFAULT FALSE;

-- Existing servers keep what they ran (D3): every server the agent reported gets its own row
-- with its effective policy (its override, else its env's, else the old default, which was
-- on). Their binary logs were shipped whenever possible, so PITR is on.
UPDATE backup_policies SET pitr_enabled = TRUE WHERE hostname <> '';

INSERT INTO backup_policies (env, hostname, engine, enabled, cron_expr, tz, threads, keep_daily,
  keep_weekly, keep_monthly, binlog_days, updated_by, updated_at, method, mode, pitr_enabled)
SELECT a.env, a.hostname, i.engine,
  COALESCE(e.enabled, TRUE), COALESCE(e.cron_expr, '0 3 * * *'), COALESCE(e.tz, 'Asia/Seoul'),
  COALESCE(e.threads, 4), COALESCE(e.keep_daily, 7), COALESCE(e.keep_weekly, 4),
  COALESCE(e.keep_monthly, 12), COALESCE(e.binlog_days, 7), 'migration', UTC_TIMESTAMP(6),
  'logical', 'full', TRUE
FROM agents a
JOIN JSON_TABLE(a.inventory, '$.instances[*]' COLUMNS (engine VARCHAR(16) PATH '$.engine')) i
LEFT JOIN backup_policies h ON BINARY h.env = BINARY a.env AND BINARY h.hostname = BINARY a.hostname
  AND BINARY h.engine = BINARY i.engine
LEFT JOIN backup_policies e ON BINARY e.env = BINARY a.env AND e.hostname = ''
  AND BINARY e.engine = BINARY i.engine
WHERE BINARY i.engine IN ('mysql', 'mongodb') AND h.env IS NULL;

-- Settings are per server now: the env rows have been copied to their servers.
DELETE FROM backup_policies WHERE hostname = '';
