-- the alert log (DESIGN 9.6): every notification the controller sends to Slack and how its
-- delivery ended. Kept AlertKeepDays (90) days.

CREATE TABLE alert_log (
  id         BIGINT        NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT '알림 ID(증가)',
  created_at DATETIME(6)   NOT NULL COMMENT '알림을 만든 시각(UTC)',
  env        VARCHAR(8)    NOT NULL DEFAULT '' COMMENT '환경(prod·stg·dev). 빈 값=전역',
  severity   VARCHAR(16)   NOT NULL COMMENT '등급(info·warning·critical). prod warning은 critical로 올려 보냄',
  text       TEXT          NOT NULL COMMENT '알림 내용(앞 4000바이트)',
  status     VARCHAR(16)   NOT NULL COMMENT '결과: queued(보내는 중)·sent·failed·dropped(큐가 참)·no_channel(채널 없음)·off(Slack 설정 없음)',
  channel    VARCHAR(16)   NOT NULL DEFAULT '' COMMENT '보낸 webhook 키(prod·stg·dev·default). URL은 남기지 않음',
  attempts   INT           NOT NULL DEFAULT 0 COMMENT '전송 시도 횟수',
  error      VARCHAR(500)  NOT NULL DEFAULT '' COMMENT '실패 이유',
  done_at    DATETIME(6)   NULL COMMENT '전송이 끝난 시각(UTC). NULL=아직 보내는 중',
  KEY alert_log_created (created_at),
  KEY alert_log_env (env, id)
) COMMENT = 'controller가 Slack으로 보낸 알림 기록(발송 결과 포함). 알림마다 1행, 90일 보존';
