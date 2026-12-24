-- log analysis L2 (docs/log-collection.md 5.2, 7): remote sources, the EC2 host map, collector
-- agents and the positions of remote streams. Positions live in their own table, not only in
-- log_status, so a new collector goes on where the old one stopped (7.3).

CREATE TABLE log_sources (
  name               VARCHAR(63)   NOT NULL COMMENT '출처 이름',
  env                VARCHAR(8)    NOT NULL COMMENT '환경. rds는 env 태그가 없는 인스턴스의 env, ec2·upload는 고칠 권한을 정하는 env',
  kind               VARCHAR(16)   NOT NULL COMMENT '종류: s3·cloudwatch·rds·ec2·upload',
  location           JSON          NOT NULL COMMENT '위치: region·endpoint·bucket·prefix·groups·group_prefix·stream_prefix·engines·types·interval_sec·mssql_audit_user',
  format             VARCHAR(32)   NOT NULL DEFAULT '' COMMENT '형식(s3·cloudwatch). 다른 종류는 서버마다 정해짐',
  variant            VARCHAR(16)   NOT NULL DEFAULT '' COMMENT '형식 변형(rds)',
  encoding           VARCHAR(16)   NOT NULL DEFAULT '' COMMENT 'BOM 없는 S3 파일의 인코딩. 비면 utf-8',
  host_from          VARCHAR(512)  NOT NULL DEFAULT '' COMMENT '서버 이름을 찾는 정규식(host 그룹, s3·cloudwatch)',
  skip_managed       BOOLEAN       NOT NULL DEFAULT TRUE COMMENT 'dba-agent가 로컬로 읽는 서버·종류는 건너뜀',
  collector_agent_id VARCHAR(64)   NOT NULL DEFAULT '' COMMENT '읽는 수집 agent ID',
  start_at           DATETIME(6)   NULL COMMENT '이보다 오래된 로그는 읽지 않음(UTC)',
  enabled            BOOLEAN       NOT NULL DEFAULT FALSE COMMENT '켬',
  note               VARCHAR(500)  NOT NULL DEFAULT '' COMMENT '메모',
  updated_by         VARCHAR(255)  NOT NULL COMMENT '마지막으로 바꾼 사람',
  updated_at         DATETIME(6)   NOT NULL COMMENT '마지막으로 바꾼 시각(UTC)',
  PRIMARY KEY (name)
) COMMENT = '원격 로그 출처(RDS·EC2 CloudWatch·S3 업로드 등)';

CREATE TABLE log_host_map (
  hostname   VARCHAR(255) NOT NULL COMMENT 'dba-agent 없는 EC2 서버 hostname(소문자)',
  env        VARCHAR(8)   NOT NULL COMMENT '환경(prod·stg·dev)',
  engine     VARCHAR(16)  NOT NULL COMMENT '엔진: mysql·mongodb·postgresql·mssql',
  pg_prefix  VARCHAR(255) NOT NULL DEFAULT '' COMMENT 'PostgreSQL log_line_prefix. 비면 기본값',
  encoding   VARCHAR(16)  NOT NULL DEFAULT '' COMMENT 'BOM 없는 S3 파일의 인코딩. 비면 utf-8',
  updated_by VARCHAR(255) NOT NULL COMMENT '마지막으로 바꾼 사람',
  updated_at DATETIME(6)  NOT NULL COMMENT '마지막으로 바꾼 시각(UTC)',
  PRIMARY KEY (hostname)
) COMMENT = 'dba-agent 없는 EC2 서버의 env·엔진(운영자가 정함)';

CREATE TABLE log_collectors (
  agent_id   VARCHAR(64)  NOT NULL COMMENT '수집 agent ID',
  hostname   VARCHAR(255) NOT NULL COMMENT '수집 agent hostname',
  updated_by VARCHAR(255) NOT NULL COMMENT '지정한 사람',
  updated_at DATETIME(6)  NOT NULL COMMENT '지정한 시각(UTC)',
  PRIMARY KEY (agent_id)
) COMMENT = '원격 출처를 읽는 수집 agent. 새 출처의 기본 담당';

CREATE TABLE log_cursors (
  source     VARCHAR(512) NOT NULL COMMENT '원격 출처 흐름 이름(rds:이름/인스턴스/종류 등)',
  agent_id   VARCHAR(64)  NOT NULL COMMENT '마지막으로 보고한 수집 agent ID',
  cursor_pos JSON         NOT NULL COMMENT '읽은 위치',
  updated_at DATETIME(6)  NOT NULL COMMENT '보고 받은 시각(UTC)',
  PRIMARY KEY (source)
) COMMENT = '원격 출처 흐름의 읽은 위치. 담당이 바뀌어도 이어 읽음';
