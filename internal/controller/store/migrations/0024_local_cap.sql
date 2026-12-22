-- local size caps (docs/backup-redesign.md 8.1, docs/conf-backup-redesign.md 8.1): past a cap
-- the oldest automatic backups (copies) in the local directory go. 0 is no cap. Each copy of a
-- file records its size so the controller can add them up.

ALTER TABLE backup_policies
  ADD COLUMN local_max_gb INT NOT NULL DEFAULT 0 COMMENT '로컬 백업 용량 상한(GB, 엔진별). 넘으면 오래된 자동 백업부터 삭제. 0=제한 없음' AFTER local_keep;

ALTER TABLE conf_policies
  ADD COLUMN local_max_mb INT NOT NULL DEFAULT 0 COMMENT '로컬 파일백업 사본 용량 상한(MB, 서버별). 넘으면 오래된 자동 사본부터 삭제. 0=제한 없음' AFTER local_keep;

ALTER TABLE conf_copies
  ADD COLUMN bytes BIGINT NOT NULL DEFAULT 0 COMMENT '사본 크기(바이트). 0=크기를 기록하기 전 사본' AFTER local_path;
