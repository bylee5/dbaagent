-- log analysis L4 (docs/log-collection.md 5.2, 8, 11.4): where the controller event export
-- stands, and the known login failures the surge alert leaves out.

CREATE TABLE log_export_cursor (
  kind       VARCHAR(16)  NOT NULL COMMENT '내보내는 종류: job·audit·alert·conf_change·diag. _lease는 내보내는 controller',
  position   VARCHAR(800) NOT NULL COMMENT '마지막으로 넣은 위치. job·audit·alert는 id, conf_change·diag는 시각|키. _lease는 controller 이름',
  updated_at DATETIME(6)  NOT NULL COMMENT '바꾼 시각(UTC). _lease는 이 시각에서 2분이 지나면 다른 controller가 가져감',
  PRIMARY KEY (kind)
) COMMENT = '메타DB 이벤트를 ClickHouse events로 내보낸 위치';

CREATE TABLE log_auth_exceptions (
  id         BIGINT       NOT NULL AUTO_INCREMENT COMMENT '예외 ID',
  env        VARCHAR(8)   NOT NULL COMMENT '환경(prod·stg·dev)',
  host       VARCHAR(255) NOT NULL DEFAULT '' COMMENT '서버. 비면 env 전체',
  user       VARCHAR(255) NOT NULL DEFAULT '' COMMENT '실패한 사용자. 비면 모든 사용자',
  client     VARCHAR(255) NOT NULL DEFAULT '' COMMENT '접속 주소. 비면 모든 주소',
  note       VARCHAR(500) NOT NULL DEFAULT '' COMMENT '이유',
  expires_at DATETIME(6)  NOT NULL COMMENT '만료 시각(UTC). 꼭 있음',
  updated_by VARCHAR(255) NOT NULL COMMENT '넣은 사람',
  updated_at DATETIME(6)  NOT NULL COMMENT '넣은 시각(UTC)',
  PRIMARY KEY (id),
  KEY log_auth_exceptions_env (env, expires_at)
) COMMENT = '로그인 실패 급증 알림에서 뺄 알려진 반복 실패(사용자·주소)';
