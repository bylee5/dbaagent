-- agent certificate renewal (DESIGN 3.1): a renewed certificate is pending until the agent uses it.

ALTER TABLE agents
  ADD COLUMN cert_not_after    DATETIME(6)  NULL AFTER cert_serial,
  ADD COLUMN pending_serial    VARCHAR(64)  NOT NULL DEFAULT '' AFTER cert_not_after,
  ADD COLUMN pending_not_after DATETIME(6)  NULL AFTER pending_serial;
