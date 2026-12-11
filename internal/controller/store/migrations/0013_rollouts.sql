-- Rollouts (docs/package-view.md 6): one program action on many servers, one change per
-- server, run a few at a time and env by env.
CREATE TABLE rollouts (
  id                  VARCHAR(40)   NOT NULL,
  program             VARCHAR(64)   NOT NULL,
  action              VARCHAR(16)   NOT NULL,
  version             VARCHAR(128)  NOT NULL DEFAULT '',
  repo                VARCHAR(64)   NOT NULL DEFAULT '',
  start_mode          VARCHAR(16)   NOT NULL,
  max_parallel        INT           NOT NULL,
  continue_on_failure TINYINT(1)    NOT NULL DEFAULT 0,
  no_env_order        TINYINT(1)    NOT NULL DEFAULT 0,
  state               VARCHAR(16)   NOT NULL,
  message             TEXT          NULL,
  created_by          VARCHAR(128)  NOT NULL,
  created_at          DATETIME(6)   NOT NULL,
  finished_at         DATETIME(6)   NULL,
  excluded            JSON          NULL,
  PRIMARY KEY (id),
  KEY idx_state (state)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

ALTER TABLE changes
  ADD COLUMN rollout_id VARCHAR(40) NULL,
  ADD KEY idx_rollout (rollout_id),
  ADD CONSTRAINT fk_changes_rollout FOREIGN KEY (rollout_id) REFERENCES rollouts (id);
