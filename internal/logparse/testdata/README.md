# logparse testdata

Real samples (lab, 2026-12-23):
- mysql97/: MySQL 9.7.4 error, slow, general and server_audit logs (dbaagent-lab-db1).
  general and audit were turned on for a few seconds to make them, then turned off.
- mysql2610/: MySQL 26.10.0 error and slow logs (dbaagent-lab-db2).
- mongo83/, mongo90/: mongod JSON logs (selected lines) from MongoDB 8.3.17 and 9.0.8.
- journal/: `journalctl -o json` output.
- binlog/: small binary logs. mysql97-bin.000004 holds DDL, DML, CREATE/ALTER/DROP USER,
  GRANT, CREATE TRIGGER and TRUNCATE for a throwaway user and schema (already dropped).
  mysql2610-bin.000007 is the same kind from MySQL 26.10.0. mysql97-gtid.000001 (MySQL 9.7,
  GTID on, throwaway container) adds a 12000-row insert, a mysql.user row write, routines and
  XA; mysql97-compressed.000002 has binlog_transaction_compression on.
- oplog/mongo80.jsonl: local.oplog.rs of a throwaway MongoDB 8.0 replica set as canonical
  extended JSON: CRUD, applyOps transactions, createUser/grantRolesToUser/dropUser and drops.
  The SCRAM hashes in it are of a throwaway user on a container that no longer exists.

Synthesized samples (synth-*): written by hand from the vendors' documented formats,
because the lab has no RDS, Aurora, PostgreSQL or SQL Server. Replace them with real
samples when they become available.
