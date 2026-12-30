-- alert control (DESIGN 9.7): the kind of each alert, and the rules that decide which kinds go
-- to Slack and how often.

ALTER TABLE alert_log
  ADD COLUMN kind VARCHAR(64) NOT NULL DEFAULT '' COMMENT '알림 종류 키(agent.offline 등). 빈 값=종류 없음' AFTER host;

CREATE TABLE alert_rule (
  env          VARCHAR(8)   NOT NULL COMMENT 'prod·stg·dev, env 없는 알림은 global',
  kind         VARCHAR(64)  NOT NULL COMMENT '알림 종류 키, *는 그 env의 기본값',
  enabled      BOOLEAN      NOT NULL DEFAULT TRUE COMMENT 'FALSE면 Slack으로 보내지 않음(이력 muted)',
  repeat_sec   INT          NULL COMMENT '반복 묶기 초. NULL=위(* 또는 기본 30분)를 따름, 0=묶지 않음',
  min_severity VARCHAR(16)  NOT NULL DEFAULT '' COMMENT '* 행만: 이보다 낮은 등급은 보내지 않음. 빈 값=info',
  updated_by   VARCHAR(128) NOT NULL COMMENT '바꾼 사람(OS 계정, 웹 계정 또는 slack:<사용자 ID>)',
  updated_at   DATETIME(6)  NOT NULL COMMENT '바꾼 시각(UTC)',
  PRIMARY KEY (env, kind)
) COMMENT = '알림 조절 규칙(DESIGN 9.7): env·종류마다 켜기·끄기, 반복 묶기, 최소 등급';
