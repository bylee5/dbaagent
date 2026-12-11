-- Server changes (docs/server-edit.md): the program actions chosen for one server, run as
-- jobs one step at a time, now or in the server's maintenance window.
CREATE TABLE changes (
  id           VARCHAR(40)               NOT NULL,
  agent_id     VARCHAR(40)               NOT NULL,
  hostname     VARCHAR(255)              NOT NULL,
  env          ENUM('prod','stg','dev')  NOT NULL,
  created_by   VARCHAR(128)              NOT NULL,
  created_at   DATETIME(6)               NOT NULL,
  start_mode   VARCHAR(16)               NOT NULL,
  not_before   DATETIME(6)               NOT NULL,
  not_after    DATETIME(6)               NOT NULL,
  state        VARCHAR(16)               NOT NULL,
  message      TEXT                      NULL,
  finished_at  DATETIME(6)               NULL,
  items        JSON                      NOT NULL,
  steps        JSON                      NOT NULL,
  PRIMARY KEY (id),
  KEY idx_agent_state (agent_id, state),
  KEY idx_state (state),
  CONSTRAINT fk_changes_agent FOREIGN KEY (agent_id) REFERENCES agents (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

ALTER TABLE jobs
  ADD COLUMN change_id VARCHAR(40) NULL,
  ADD COLUMN step      INT         NOT NULL DEFAULT 0,
  ADD KEY idx_change_step (change_id, step),
  ADD CONSTRAINT fk_jobs_change FOREIGN KEY (change_id) REFERENCES changes (id);

ALTER TABLE agents
  ADD COLUMN maint_window VARCHAR(16) NOT NULL DEFAULT '';
