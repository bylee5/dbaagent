-- Backup records reported by agents (DESIGN 4: backups, 8). The manifest in the bucket is the
-- source of truth for a restore; this table lists, filters and drives retention.
CREATE TABLE backups (
  id          VARCHAR(64)  NOT NULL PRIMARY KEY,
  agent_id    VARCHAR(64)  NOT NULL,
  hostname    VARCHAR(255) NOT NULL,
  env         VARCHAR(8)   NOT NULL,
  engine      VARCHAR(16)  NOT NULL,
  status      VARCHAR(16)  NOT NULL,
  message     TEXT         NOT NULL,
  job_id      VARCHAR(64)  NOT NULL DEFAULT '',
  manifest    JSON         NOT NULL,
  started_at  DATETIME(6)  NOT NULL,
  verified_at DATETIME(6)  NULL,
  deleted_at  DATETIME(6)  NULL,
  recorded_at DATETIME(6)  NOT NULL,
  KEY backups_host (hostname, engine, started_at),
  KEY backups_env (env, status, started_at)
);
