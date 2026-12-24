-- diagnostic captures move to ClickHouse (docs/diag.md 7.1, Q10, step D6). The records and bundles
-- of v1.1 are not carried over: download what is needed (dbactl diag download) before upgrading.
-- diag_policies stays.

DROP TABLE IF EXISTS diag_blobs;
DROP TABLE IF EXISTS diag_captures;
