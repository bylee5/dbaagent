# logparse testdata

Real samples (lab, 2026-12-23):
- mysql97/: MySQL 9.7.4 error, slow, general and server_audit logs (dbaagent-lab-db1).
  general and audit were turned on for a few seconds to make them, then turned off.
- mysql2610/: MySQL 26.10.0 error and slow logs (dbaagent-lab-db2).
- mongo83/, mongo90/: mongod JSON logs (selected lines) from MongoDB 8.3.17 and 9.0.8.
- journal/: `journalctl -o json` output.
- binlog/: small binary logs. mysql97-bin.000004 holds DDL, DML, CREATE/ALTER/DROP USER,
  GRANT, CREATE TRIGGER and TRUNCATE for a throwaway user and schema (already dropped).

Synthesized samples (synth-*): written by hand from the vendors' documented formats,
because the lab has no RDS, Aurora, PostgreSQL or SQL Server. Replace them with real
samples when they become available.
