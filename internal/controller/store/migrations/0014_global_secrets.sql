-- Secrets of the controller itself rather than of one agent, sealed like secrets: the
-- Datadog API key every datadog-agent install uses (docs/package-view.md 2.2).
CREATE TABLE global_secrets (
  id           BIGINT         NOT NULL AUTO_INCREMENT,
  name         VARCHAR(64)    NOT NULL,
  version      INT            NOT NULL,
  key_id       CHAR(16)       NOT NULL,
  wrapped_dek  VARBINARY(128) NOT NULL,
  ciphertext   MEDIUMBLOB     NOT NULL,
  created_by   VARCHAR(64)    NOT NULL,
  created_at   DATETIME(6)    NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_global_secret_version (name, version),
  KEY idx_key_id (key_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
