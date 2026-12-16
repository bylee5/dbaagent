-- file backup per file (docs/conf-backup-redesign.md 5.5): a server's policy may turn single
-- files off or give them their own notify level and retention (JSON array of rules by path).

ALTER TABLE conf_policies
  ADD COLUMN file_rules MEDIUMTEXT NULL;
