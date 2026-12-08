-- Recurring backup policies (DESIGN 4: backup_policies, D5). hostname '' is the env's policy;
-- a row with a hostname overrides it for that host. Retention runs on the controller (D9).
CREATE TABLE backup_policies (
  env          VARCHAR(8)   NOT NULL,
  hostname     VARCHAR(255) NOT NULL DEFAULT '',
  engine       VARCHAR(16)  NOT NULL,
  enabled      BOOLEAN      NOT NULL,
  cron_expr    VARCHAR(128) NOT NULL,
  tz           VARCHAR(64)  NOT NULL,
  threads      INT          NOT NULL,
  keep_daily   INT          NOT NULL,
  keep_weekly  INT          NOT NULL,
  keep_monthly INT          NOT NULL,
  binlog_days  INT          NOT NULL,
  updated_by   VARCHAR(255) NOT NULL,
  updated_at   DATETIME(6)  NOT NULL,
  PRIMARY KEY (env, hostname, engine)
);
