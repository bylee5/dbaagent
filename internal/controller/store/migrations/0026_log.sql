-- log analysis L1 (docs/log-collection.md 5.2): local log policies per server and the source
-- states agents report. Remote sources, the EC2 host map, auth exceptions and the export cursor
-- come with the stages that use them.

CREATE TABLE log_policies (
  env               VARCHAR(8)   NOT NULL COMMENT '환경(prod·stg·dev)',
  hostname          VARCHAR(255) NOT NULL COMMENT '서버 hostname',
  enabled           BOOLEAN      NOT NULL DEFAULT FALSE COMMENT '로그 수집 켬',
  sources           JSON         NULL COMMENT '켠 로컬 출처 목록(mysql_error·mysql_slow·mysql_general·mysql_audit·mongod·journal:system·journal:dba-agent)',
  backfill_hours    INT          NOT NULL DEFAULT 0 COMMENT '처음 켤 때 이만큼 앞에서 읽기 시작(시간). 0=끝에서',
  max_lines_per_sec INT          NOT NULL DEFAULT 0 COMMENT '출처마다 초당 최대 건수. 0=기본값(5000, general 2000)',
  updated_by        VARCHAR(255) NOT NULL COMMENT '마지막으로 바꾼 사람',
  updated_at        DATETIME(6)  NOT NULL COMMENT '마지막으로 바꾼 시각(UTC)',
  PRIMARY KEY (env, hostname)
) COMMENT = '서버별 로컬 로그 수집 정책. 행이 없으면 꺼짐';

CREATE TABLE log_status (
  agent_id     VARCHAR(64)   NOT NULL COMMENT 'agent ID',
  source       VARCHAR(128)  NOT NULL COMMENT '출처 이름(mysql_error 등, 원격은 cw:·s3:·rds: 앞붙이)',
  env          VARCHAR(8)    NOT NULL COMMENT '환경(prod·stg·dev)',
  hostname     VARCHAR(255)  NOT NULL COMMENT '보고한 agent의 hostname',
  state        VARCHAR(16)   NOT NULL COMMENT '상태: ok·waiting(파일 없음)·failing(보내기 실패, 재시도 중)·stopped(4xx로 멈춤)',
  file         VARCHAR(1024) NOT NULL DEFAULT '' COMMENT '읽는 파일 경로(로컬 파일 출처)',
  lag_sec      DOUBLE        NOT NULL DEFAULT 0 COMMENT '지연(초): 보고 시각 - 마지막으로 보낸 건의 시각',
  last_sent_at DATETIME(6)   NULL COMMENT '마지막으로 보낸 건의 시각(UTC)',
  `lines`      BIGINT        NOT NULL DEFAULT 0 COMMENT 'agent가 시작한 뒤 보낸 행 수',
  gaps         INT           NOT NULL DEFAULT 0 COMMENT '회전으로 끝까지 못 읽은 파일 수',
  error        VARCHAR(1000) NOT NULL DEFAULT '' COMMENT '마지막 오류',
  cursor_pos   JSON          NULL COMMENT '원격 출처의 읽은 위치(담당이 바뀌어도 이어 읽음)',
  updated_at   DATETIME(6)   NOT NULL COMMENT '보고 받은 시각(UTC)',
  PRIMARY KEY (agent_id, source),
  KEY log_status_host (env, hostname)
) COMMENT = 'agent가 1분마다 보고하는 로그 출처별 상태';
