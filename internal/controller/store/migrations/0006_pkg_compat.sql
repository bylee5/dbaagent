-- backup tool compatibility (DESIGN 6.3, D15). series '*' applies to every server version.

CREATE TABLE pkg_compat (
  server_package   VARCHAR(64)  NOT NULL,
  series           VARCHAR(32)  NOT NULL,
  tool_repo        VARCHAR(64)  NOT NULL,
  tool_package     VARCHAR(64)  NOT NULL,
  min_tool_version VARCHAR(64)  NOT NULL DEFAULT '',
  note             VARCHAR(255) NOT NULL DEFAULT '',
  updated_by       VARCHAR(64)  NOT NULL,
  updated_at       DATETIME(6)  NOT NULL,
  PRIMARY KEY (server_package, series)
) ENGINE=InnoDB;

-- rpmbuilder ships one MySQL Shell (repo mysqlsh, always the latest) for every 8.0+ server;
-- a dump needs a Shell at least as new as the server.
INSERT INTO pkg_compat VALUES ('mysql', '*', 'mysqlsh', 'mysql-shell', '',
  'MySQL Shell >= server version', 'migration', UTC_TIMESTAMP(6));
