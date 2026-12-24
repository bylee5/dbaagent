-- Schema version 2 (docs/log-collection.md 6.2, 6.4, step C1): every row carries its
-- fingerprint (pt-fingerprint abstracted text), digest (pt-query-digest query ID: MD5 of the
-- fingerprint, 32 upper-case hex) and norm_ver (rule version, 0 = written before C1).
--
-- slow_queries and query_events had "fingerprint UInt64" (xxhash64 of the text) and slow_queries
-- "fp_text" (the text): the names said the opposite of Percona's. The old columns keep their
-- values under fp_xxhash (old rows only); fp_text becomes fingerprint. Old rows are not
-- recomputed (LA45): their digest is '' and norm_ver 0.
--
-- apply.sh runs this file once per env database, when schema_version is below 2.
-- Rows an agent built before C1 are refused after this (input_format_skip_unknown_fields=0):
-- update the schema and the agents together.

ALTER TABLE dba_logs___ENV__.slow_queries RENAME COLUMN fingerprint TO fp_xxhash;
ALTER TABLE dba_logs___ENV__.slow_queries RENAME COLUMN fp_text TO fingerprint;
ALTER TABLE dba_logs___ENV__.slow_queries
    ADD COLUMN digest String AFTER fingerprint,
    ADD COLUMN norm_ver UInt8 DEFAULT 0 AFTER digest;

ALTER TABLE dba_logs___ENV__.query_events RENAME COLUMN fingerprint TO fp_xxhash;
ALTER TABLE dba_logs___ENV__.query_events
    ADD COLUMN fingerprint String CODEC(ZSTD(3)) AFTER fp_xxhash,
    ADD COLUMN digest String AFTER fingerprint,
    ADD COLUMN norm_ver UInt8 DEFAULT 0 AFTER digest;

ALTER TABLE dba_logs___ENV__.logs
    ADD COLUMN fingerprint String CODEC(ZSTD(3)) AFTER message,
    ADD COLUMN digest String AFTER fingerprint,
    ADD COLUMN norm_ver UInt8 DEFAULT 0 AFTER digest;

ALTER TABLE dba_logs___ENV__.change_events
    ADD COLUMN fingerprint String CODEC(ZSTD(3)) AFTER statement,
    ADD COLUMN digest String AFTER fingerprint,
    ADD COLUMN norm_ver UInt8 DEFAULT 0 AFTER digest;

INSERT INTO dba_logs___ENV__.schema_version (version) VALUES (2);
