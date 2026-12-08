-- escrowed secrets (DESIGN 3.5.5). Values are sealed by the controller vault: ciphertext is
-- AES-256-GCM under a per-version data key, wrapped_dek is that key under the master key.

CREATE TABLE secrets (
  id           BIGINT        NOT NULL AUTO_INCREMENT,
  agent_id     VARCHAR(40)   NOT NULL,
  name         VARCHAR(64)   NOT NULL,
  version      INT           NOT NULL,
  key_id       CHAR(16)      NOT NULL,
  wrapped_dek  VARBINARY(128) NOT NULL,
  ciphertext   MEDIUMBLOB    NOT NULL,
  created_by   VARCHAR(64)   NOT NULL,
  created_at   DATETIME(6)   NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_secret_version (agent_id, name, version),
  KEY idx_key_id (key_id),
  CONSTRAINT fk_secrets_agent FOREIGN KEY (agent_id) REFERENCES agents (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
