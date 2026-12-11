-- Server maintenance (docs/server-maintenance.md): weekdays in the maintenance window, the
-- automatic minor upgrade of each server and env, and the recommended version per package.
ALTER TABLE agents
  MODIFY COLUMN maint_window VARCHAR(64) NOT NULL DEFAULT '',
  ADD COLUMN auto_upgrade VARCHAR(8) NOT NULL DEFAULT '';

CREATE TABLE env_auto_upgrade (
  env          ENUM('prod','stg','dev')  NOT NULL,
  enabled      TINYINT(1)                NOT NULL,
  updated_by   VARCHAR(128)              NOT NULL,
  updated_at   DATETIME(6)               NOT NULL,
  PRIMARY KEY (env)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE package_recommend (
  program      VARCHAR(64)   NOT NULL,
  repo         VARCHAR(64)   NOT NULL,
  version      VARCHAR(128)  NOT NULL,
  set_by       VARCHAR(128)  NOT NULL,
  set_at       DATETIME(6)   NOT NULL,
  halted_at    DATETIME(6)   NULL,
  halt_reason  TEXT          NULL,
  PRIMARY KEY (program, repo)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
