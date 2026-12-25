-- a job that waits for another job, maybe of another server (docs/ha.md 6: replica setup).

ALTER TABLE jobs
  ADD COLUMN after_job VARCHAR(64) NULL COMMENT '먼저 성공해야 하는 Job ID(다른 서버의 Job일 수 있음)';
