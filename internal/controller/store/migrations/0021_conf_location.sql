-- file backup, step 3 (docs/conf-backup-redesign.md 8, 9): where a server's copies go (s3, local
-- or both, a named S3 storage, the local directory and how many automatic copies of each file
-- stay there), and where each copy is kept now. A copy with no S3 copy keeps the copy itself
-- (local_copy, the masked file as JSON) so the controller shows it without asking the agent.

ALTER TABLE conf_policies
  ADD COLUMN location   VARCHAR(8)   NOT NULL DEFAULT 's3',
  ADD COLUMN storage    VARCHAR(64)  NOT NULL DEFAULT '',
  ADD COLUMN local_path VARCHAR(255) NOT NULL DEFAULT '',
  ADD COLUMN local_keep INT          NOT NULL DEFAULT 0;

ALTER TABLE conf_copies
  ADD COLUMN location   VARCHAR(8)   NOT NULL DEFAULT 's3',
  ADD COLUMN storage    VARCHAR(64)  NOT NULL DEFAULT '',
  ADD COLUMN local_path VARCHAR(255) NOT NULL DEFAULT '',
  ADD COLUMN local_copy MEDIUMTEXT   NULL;
