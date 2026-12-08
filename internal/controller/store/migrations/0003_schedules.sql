-- schedules (DESIGN 4, 5.2): recurring or one-time jobs on several hosts, max_parallel at a time.

CREATE TABLE schedules (
  id               VARCHAR(40)               NOT NULL,
  name             VARCHAR(100)              NOT NULL,
  kind             VARCHAR(8)                NOT NULL,
  cron_expr        VARCHAR(100)              NOT NULL DEFAULT '',
  run_at           DATETIME(6)               NULL,
  tz               VARCHAR(64)               NOT NULL,
  job_type         VARCHAR(32)               NOT NULL,
  params           JSON                      NULL,
  target           JSON                      NOT NULL,
  env              ENUM('prod','stg','dev')  NOT NULL,
  max_parallel     INT                       NOT NULL,
  window_ns        BIGINT                    NOT NULL,
  halt_on_failure  BOOLEAN                   NOT NULL,
  misfire          VARCHAR(16)               NOT NULL,
  enabled          BOOLEAN                   NOT NULL,
  created_by       VARCHAR(64)               NOT NULL,
  created_at       DATETIME(6)               NOT NULL,
  next_run_at      DATETIME(6)               NULL,
  last_run_at      DATETIME(6)               NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_name (name),
  KEY idx_due (enabled, next_run_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE schedule_runs (
  id               VARCHAR(40)   NOT NULL,
  schedule_id      VARCHAR(40)   NOT NULL,
  run_at           DATETIME(6)   NOT NULL,
  fired_at         DATETIME(6)   NOT NULL,
  status           VARCHAR(16)   NOT NULL,
  message          TEXT          NULL,
  max_parallel     INT           NOT NULL,
  halt_on_failure  BOOLEAN       NOT NULL,
  jobs             INT           NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_schedule_slot (schedule_id, run_at),
  CONSTRAINT fk_runs_schedule FOREIGN KEY (schedule_id) REFERENCES schedules (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

ALTER TABLE jobs
  ADD COLUMN schedule_id VARCHAR(40) NULL,
  ADD COLUMN run_id      VARCHAR(40) NULL,
  ADD KEY idx_run_state (run_id, state),
  ADD CONSTRAINT fk_jobs_run FOREIGN KEY (run_id) REFERENCES schedule_runs (id);
