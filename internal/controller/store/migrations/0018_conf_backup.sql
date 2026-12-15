-- conf backup, step 1 (docs/conf-backup-redesign.md 5, 6.3, 4.2, 14): settings per server (off
-- by default), the controller's record of every copy the agents report, manual conf backups.

CREATE TABLE conf_policies (
  hostname     VARCHAR(255) NOT NULL PRIMARY KEY,
  env          VARCHAR(8)   NOT NULL,
  enabled      BOOLEAN      NOT NULL DEFAULT FALSE,
  interval_min INT          NOT NULL DEFAULT 5,
  keep_days    INT          NOT NULL DEFAULT 400,
  keep_min     INT          NOT NULL DEFAULT 10,
  notify       VARCHAR(8)   NOT NULL DEFAULT '',
  updated_by   VARCHAR(255) NOT NULL,
  updated_at   DATETIME(6)  NOT NULL
);

-- One row per copy object. kind: auto (the file changed), manual (a manual conf backup, set_id),
-- backup (taken with a backup while the server's conf backup is off). Copies made before this
-- table are not here; they are all auto.
CREATE TABLE conf_copies (
  object_key  VARCHAR(700) NOT NULL PRIMARY KEY,
  env         VARCHAR(8)   NOT NULL,
  hostname    VARCHAR(255) NOT NULL,
  engine      VARCHAR(16)  NOT NULL,
  path        VARCHAR(500) NOT NULL,
  kind        VARCHAR(8)   NOT NULL,
  set_id      VARCHAR(64)  NOT NULL DEFAULT '',
  change_kind VARCHAR(16)  NOT NULL,
  job_id      VARCHAR(64)  NOT NULL DEFAULT '',
  sha256      CHAR(64)     NOT NULL DEFAULT '',
  detected_at DATETIME(6)  NOT NULL,
  deleted_at  DATETIME(6)  NULL,
  KEY conf_copies_host (hostname, detected_at),
  KEY conf_copies_set (set_id)
);

CREATE TABLE conf_sets (
  id         VARCHAR(64)  NOT NULL PRIMARY KEY,
  env        VARCHAR(8)   NOT NULL,
  hostname   VARCHAR(255) NOT NULL,
  note       VARCHAR(500) NOT NULL,
  job_id     VARCHAR(64)  NOT NULL DEFAULT '',
  created_by VARCHAR(255) NOT NULL,
  created_at DATETIME(6)  NOT NULL,
  deleted_by VARCHAR(255) NOT NULL DEFAULT '',
  deleted_at DATETIME(6)  NULL,
  KEY conf_sets_host (hostname, created_at)
);

-- Servers whose engine configuration history ran before (every agent that reported an engine)
-- keep it: their policy is on. New servers start off (D1).
INSERT INTO conf_policies (hostname, env, enabled, updated_by, updated_at)
SELECT DISTINCT a.hostname, a.env, TRUE, 'migration', UTC_TIMESTAMP(6)
FROM agents a
JOIN JSON_TABLE(a.inventory, '$.instances[*]' COLUMNS (engine VARCHAR(16) PATH '$.engine')) i
WHERE BINARY i.engine IN ('mysql', 'mongodb');
