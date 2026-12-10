-- Web UI accounts and sessions (docs/webui.md 4, 8). user is the operator's OS user name,
-- the same ID as user_roles (D19). The TOTP secret is sealed by the vault like secrets.
CREATE TABLE web_users (
  `user`               VARCHAR(128)   NOT NULL,
  password_hash        VARCHAR(255)   NOT NULL,
  must_change_password BOOLEAN        NOT NULL,
  totp_key_id          CHAR(16)       NOT NULL DEFAULT '',
  totp_wrapped         VARBINARY(128) NULL,
  totp_cipher          VARBINARY(255) NULL,
  totp_last_step       BIGINT         NOT NULL DEFAULT 0,
  failed_count         INT            NOT NULL DEFAULT 0,
  locked_until         DATETIME(6)    NULL,
  disabled             BOOLEAN        NOT NULL DEFAULT FALSE,
  created_by           VARCHAR(128)   NOT NULL,
  created_at           DATETIME(6)    NOT NULL,
  updated_at           DATETIME(6)    NOT NULL,
  last_login_at        DATETIME(6)    NULL,
  PRIMARY KEY (`user`),
  KEY idx_totp_key_id (totp_key_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- Only the SHA-256 of the cookie value is stored.
CREATE TABLE web_sessions (
  id_hash    CHAR(64)      NOT NULL,
  `user`     VARCHAR(128)  NOT NULL,
  stage      VARCHAR(8)    NOT NULL,
  csrf       CHAR(43)      NOT NULL,
  created_at DATETIME(6)   NOT NULL,
  last_seen  DATETIME(6)   NOT NULL,
  expires_at DATETIME(6)   NOT NULL,
  ip         VARCHAR(64)   NOT NULL DEFAULT '',
  user_agent VARCHAR(255)  NOT NULL DEFAULT '',
  PRIMARY KEY (id_hash),
  KEY idx_user (`user`),
  KEY idx_expires (expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- ListAudit filters by actor and action besides ts and target.
ALTER TABLE audit_log ADD KEY idx_actor_id (actor, id), ADD KEY idx_action_id (action, id);
