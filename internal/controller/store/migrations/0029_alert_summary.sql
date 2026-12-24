-- alert summaries (log-collection.md 10, step L5): the alert's server and Slack thread, and the
-- model's summary of the logs around it.

ALTER TABLE alert_log
  ADD COLUMN host          VARCHAR(255) NOT NULL DEFAULT '' COMMENT '알림 대상 서버(hostname). 빈 값=서버 없음' AFTER env,
  ADD COLUMN slack_channel VARCHAR(32)  NOT NULL DEFAULT '' COMMENT '보낸 Slack 채널 ID(bot token 전송만)',
  ADD COLUMN slack_ts      VARCHAR(32)  NOT NULL DEFAULT '' COMMENT '보낸 메시지의 Slack ts. 요약을 이 스레드에 붙임';

CREATE TABLE alert_summary (
  id            BIGINT        NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT '요약 ID(증가)',
  alert_id      BIGINT        NOT NULL COMMENT 'alert_log.id',
  created_at    DATETIME(6)   NOT NULL COMMENT '요약을 시작한 시각(UTC)',
  env           VARCHAR(8)    NOT NULL DEFAULT '' COMMENT '환경',
  host          VARCHAR(255)  NOT NULL COMMENT '읽은 서버(hostname)',
  status        VARCHAR(16)   NOT NULL COMMENT 'running·done·failed·refused(모델이 거절)',
  model         VARCHAR(64)   NOT NULL DEFAULT '' COMMENT '모델 ID',
  prompt        MEDIUMTEXT    NOT NULL COMMENT '모델에 보낸 입력(시스템 지시 제외, 64KiB 이내)',
  response      TEXT          NOT NULL COMMENT '모델의 요약(글자만)',
  error         VARCHAR(500)  NOT NULL DEFAULT '' COMMENT '실패 이유',
  input_bytes   INT           NOT NULL DEFAULT 0 COMMENT '입력 바이트 수',
  input_tokens  BIGINT        NOT NULL DEFAULT 0 COMMENT '입력 토큰(모델 응답 기준)',
  output_tokens BIGINT        NOT NULL DEFAULT 0 COMMENT '출력 토큰',
  posted        BOOLEAN       NOT NULL DEFAULT FALSE COMMENT 'Slack 스레드에 붙였는지',
  done_at       DATETIME(6)   NULL COMMENT '끝난 시각(UTC)',
  KEY alert_summary_alert (alert_id),
  KEY alert_summary_created (created_at)
) COMMENT = '알림 요약(로그 분석 L5): 알림 전후 같은 서버 로그를 모델로 요약한 입력·응답. alert_log와 같이 90일 보존';
