-- Backup storage (docs/backup-redesign.md 8, 13): where automatic backups go, named S3
-- storages, and a daily snapshot of what each storage holds (the storage page's trend).

-- Settings: location (s3, local or both), the named storage ('' the agents' own bucket), the
-- local directory and how many full backups stay there; physical incrementals between fulls.
ALTER TABLE backup_policies
  ADD COLUMN location   VARCHAR(8)   NOT NULL DEFAULT 's3',
  ADD COLUMN storage    VARCHAR(64)  NOT NULL DEFAULT '',
  ADD COLUMN local_path VARCHAR(255) NOT NULL DEFAULT '/backup',
  ADD COLUMN local_keep INT          NOT NULL DEFAULT 2,
  ADD COLUMN incr_cron  VARCHAR(64)  NOT NULL DEFAULT '0 */6 * * *',
  ADD COLUMN incr_max   INT          NOT NULL DEFAULT 13;

-- Named S3 storages. The agents reach them with their own credentials (instance role); no
-- secret is stored here.
CREATE TABLE storages (
  name       VARCHAR(64)  NOT NULL PRIMARY KEY,
  bucket     VARCHAR(255) NOT NULL,
  region     VARCHAR(64)  NOT NULL,
  endpoint   VARCHAR(255) NOT NULL DEFAULT '',
  prefix     VARCHAR(255) NOT NULL DEFAULT '',
  sse        VARCHAR(16)  NOT NULL DEFAULT '',
  kms_key    VARCHAR(255) NOT NULL DEFAULT '',
  note       VARCHAR(500) NOT NULL DEFAULT '',
  updated_by VARCHAR(255) NOT NULL,
  updated_at DATETIME(6)  NOT NULL
);

-- What each copy location held per server and engine, once a day (retention writes it).
-- target is s3:<storage> or local:<dir>.
CREATE TABLE storage_usage (
  day      DATE         NOT NULL,
  target   VARCHAR(300) NOT NULL,
  hostname VARCHAR(255) NOT NULL,
  engine   VARCHAR(16)  NOT NULL,
  env      VARCHAR(8)   NOT NULL,
  backups  INT          NOT NULL,
  bytes    BIGINT       NOT NULL,
  PRIMARY KEY (day, target, hostname, engine)
);
