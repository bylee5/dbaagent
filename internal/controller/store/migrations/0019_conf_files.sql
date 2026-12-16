-- conf backup, step 2 (docs/conf-backup-redesign.md 3, 5.1): every installed package's conf files.
-- A policy may turn packages off, add files under /etc/ and keys to mask (JSON arrays); a copy
-- names its package (the engine for the engines' files, "_extra" for extra paths).

ALTER TABLE conf_policies
  ADD COLUMN off_packages TEXT NULL,
  ADD COLUMN extra_paths  TEXT NULL,
  ADD COLUMN extra_keys   TEXT NULL;

ALTER TABLE conf_copies
  ADD COLUMN package VARCHAR(64) NOT NULL DEFAULT '' AFTER engine,
  ADD KEY conf_copies_path (hostname, path(255));

UPDATE conf_copies SET package = engine WHERE package = '';
