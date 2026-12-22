-- diagnostic capture (docs/diag.md 7.1): policies per server and engine (off by default), the
-- captures the agents report, and their bundles. The list never reads diag_blobs.

CREATE TABLE diag_policies (
  env          VARCHAR(8)   NOT NULL,
  hostname     VARCHAR(255) NOT NULL,
  engine       VARCHAR(16)  NOT NULL,
  enabled      BOOLEAN      NOT NULL DEFAULT FALSE,
  interval_sec INT          NOT NULL,
  run_time_sec INT          NOT NULL,
  cooldown_sec INT          NOT NULL,
  max_per_hour INT          NOT NULL,
  keep_days    INT          NOT NULL,
  notify       VARCHAR(8)   NOT NULL,
  triggers     JSON         NULL,
  options      JSON         NULL,
  updated_by   VARCHAR(255) NOT NULL,
  updated_at   DATETIME(6)  NOT NULL,
  PRIMARY KEY (env, hostname, engine)
);

-- status: ok (the bundle is in diag_blobs), failed (no bundle), deleted (the bundle was removed:
-- retention, the total limit or a person).
CREATE TABLE diag_captures (
  id             VARCHAR(32)   NOT NULL PRIMARY KEY,
  agent_id       VARCHAR(64)   NOT NULL,
  hostname       VARCHAR(255)  NOT NULL,
  env            VARCHAR(8)    NOT NULL,
  engine         VARCHAR(16)   NOT NULL,
  trigger_name   VARCHAR(32)   NOT NULL,
  trigger_values JSON          NULL,
  job_id         VARCHAR(64)   NOT NULL DEFAULT '',
  status         VARCHAR(8)    NOT NULL,
  message        VARCHAR(1000) NOT NULL DEFAULT '',
  size           BIGINT        NOT NULL DEFAULT 0,
  sha256         CHAR(64)      NOT NULL DEFAULT '',
  files          JSON          NULL,
  dropped        JSON          NULL,
  errors         JSON          NULL,
  stopped        VARCHAR(8)    NOT NULL DEFAULT '',
  note           VARCHAR(500)  NOT NULL DEFAULT '',
  started_at     DATETIME(6)   NOT NULL,
  finished_at    DATETIME(6)   NOT NULL,
  recorded_at    DATETIME(6)   NOT NULL,
  deleted_at     DATETIME(6)   NULL,
  KEY diag_captures_host (env, hostname, started_at),
  KEY diag_captures_started (started_at)
);

CREATE TABLE diag_blobs (
  capture_id VARCHAR(32) NOT NULL PRIMARY KEY,
  data       LONGBLOB    NOT NULL
);
