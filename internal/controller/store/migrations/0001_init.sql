-- dba-controller metadata schema v1 (DESIGN 4)
-- All DATETIME values are UTC.

CREATE TABLE enroll_tokens (
  hash        CHAR(64)                  NOT NULL,
  hostname    VARCHAR(255)              NOT NULL,
  env         ENUM('prod','stg','dev')  NOT NULL,
  created_by  VARCHAR(64)               NOT NULL,
  created_at  DATETIME(6)               NOT NULL,
  expires_at  DATETIME(6)               NOT NULL,
  used_at     DATETIME(6)               NULL,
  PRIMARY KEY (hash),
  KEY idx_expires (expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE agents (
  id             VARCHAR(40)               NOT NULL,
  hostname       VARCHAR(255)              NOT NULL,
  env            ENUM('prod','stg','dev')  NOT NULL,
  os             VARCHAR(32)               NOT NULL DEFAULT '',
  arch           VARCHAR(32)               NOT NULL DEFAULT '',
  agent_version  VARCHAR(64)               NOT NULL DEFAULT '',
  cert_serial    VARCHAR(64)               NOT NULL,
  enrolled_at    DATETIME(6)               NOT NULL,
  last_seen      DATETIME(6)               NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_hostname (hostname)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE jobs (
  id           VARCHAR(40)               NOT NULL,
  type         VARCHAR(32)               NOT NULL,
  agent_id     VARCHAR(40)               NOT NULL,
  hostname     VARCHAR(255)              NOT NULL,
  env          ENUM('prod','stg','dev')  NOT NULL,
  params       JSON                      NULL,
  state        VARCHAR(16)               NOT NULL,
  message      TEXT                      NULL,
  result       JSON                      NULL,
  created_by   VARCHAR(64)               NOT NULL,
  created_at   DATETIME(6)               NOT NULL,
  not_before   DATETIME(6)               NULL,
  not_after    DATETIME(6)               NULL,
  started_at   DATETIME(6)               NULL,
  finished_at  DATETIME(6)               NULL,
  PRIMARY KEY (id),
  KEY idx_agent_state (agent_id, state, created_at),
  KEY idx_state_created (state, created_at),
  KEY idx_created (created_at),
  CONSTRAINT fk_jobs_agent FOREIGN KEY (agent_id) REFERENCES agents (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE job_events (
  id        BIGINT UNSIGNED  NOT NULL AUTO_INCREMENT,
  job_id    VARCHAR(40)      NOT NULL,
  ts        DATETIME(6)      NOT NULL,
  state     VARCHAR(16)      NOT NULL DEFAULT '',
  message   TEXT             NULL,
  progress  DOUBLE           NOT NULL DEFAULT 0,
  result    JSON             NULL,
  PRIMARY KEY (id),
  KEY idx_job (job_id, id),
  CONSTRAINT fk_events_job FOREIGN KEY (job_id) REFERENCES jobs (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE user_roles (
  user  VARCHAR(64)                         NOT NULL,
  env   ENUM('prod','stg','dev')            NOT NULL,
  role  ENUM('viewer','operator','admin')   NOT NULL,
  PRIMARY KEY (user, env)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE audit_log (
  id      BIGINT UNSIGNED  NOT NULL AUTO_INCREMENT,
  ts      DATETIME(6)      NOT NULL,
  actor   VARCHAR(128)     NOT NULL,
  action  VARCHAR(64)      NOT NULL,
  target  VARCHAR(255)     NOT NULL DEFAULT '',
  env     VARCHAR(8)       NOT NULL DEFAULT '',
  params  JSON             NULL,
  PRIMARY KEY (id),
  KEY idx_ts (ts),
  KEY idx_target (target)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
