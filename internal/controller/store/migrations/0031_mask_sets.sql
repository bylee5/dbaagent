-- masking for restores into another env (docs/masking.md 2): named rule sets, picked by a restore
-- of a prod backup on a stg or dev server.

CREATE TABLE mask_sets (
  name       VARCHAR(64)  NOT NULL PRIMARY KEY COMMENT '규칙 묶음 이름(소문자·숫자·-·_)',
  engine     VARCHAR(16)  NOT NULL COMMENT '엔진: mysql·mongodb·postgresql',
  rules      JSON         NOT NULL COMMENT '마스킹 규칙 목록(db·table·column·method·value)',
  note       VARCHAR(500) NOT NULL DEFAULT '' COMMENT '설명',
  updated_by VARCHAR(64)  NOT NULL COMMENT '마지막으로 바꾼 사용자',
  updated_at DATETIME(6)  NOT NULL COMMENT '마지막으로 바꾼 시각(UTC)'
) COMMENT = '다른 환경 DB복구 마스킹 규칙 묶음(docs/masking.md 2)';
