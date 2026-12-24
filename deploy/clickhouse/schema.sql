-- dba-agent log collection schema, version 1 (docs/log-collection.md 6). Later versions: 0002_*.sql …
--
-- One copy per env database: apply.sh replaces __ENV__ with prod, stg or dev
-- and creates dba_logs___ENV__ (LA19). Every table keeps an env column so the
-- dba_logs_all merge views can tell envs apart.
--
-- Common columns: ts, env, host, managed, engine, source, row_id, ingested_at.
-- ReplacingMergeTree(ingested_at) folds rows sent twice (same row_id, 6.3).

CREATE DATABASE IF NOT EXISTS dba_logs___ENV__;

CREATE TABLE IF NOT EXISTS dba_logs___ENV__.schema_version
(
    version    UInt32,
    applied_at DateTime('UTC') DEFAULT now()
)
ENGINE = ReplacingMergeTree(applied_at)
ORDER BY version;

-- error log, mongod log, OS journal, MSSQL ERRORLOG, Windows events.
CREATE TABLE IF NOT EXISTS dba_logs___ENV__.logs
(
    ts          DateTime64(6, 'UTC'),
    env         LowCardinality(String),
    host        LowCardinality(String),
    managed     Bool,
    engine      LowCardinality(String),
    source      LowCardinality(String),
    row_id      UInt64,
    level       LowCardinality(String),
    component   LowCardinality(String),
    code        String,
    message     String CODEC(ZSTD(3)),
    attrs       Map(String, String) CODEC(ZSTD(3)),
    truncated   Bool DEFAULT false,
    ingested_at DateTime64(3, 'UTC') DEFAULT now64(3)
)
ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY toDate(ts)
ORDER BY (env, host, source, ts, row_id)
TTL toDateTime(ts) + INTERVAL 30 DAY;

-- MySQL / RDS slow log, mongod "Slow query", PostgreSQL duration lines.
CREATE TABLE IF NOT EXISTS dba_logs___ENV__.slow_queries
(
    ts            DateTime64(6, 'UTC'),
    env           LowCardinality(String),
    host          LowCardinality(String),
    managed       Bool,
    engine        LowCardinality(String),
    source        LowCardinality(String),
    row_id        UInt64,
    user          String,
    client        String,
    db            String,
    ns            String,
    op            LowCardinality(String),
    duration_ms   Float64,
    lock_ms       Float64,
    rows_sent     UInt64,
    rows_examined UInt64,
    keys_examined UInt64,
    plan          String,
    fingerprint   UInt64,
    fp_text       String CODEC(ZSTD(3)),
    query         String CODEC(ZSTD(3)),
    truncated     Bool DEFAULT false,
    ingested_at   DateTime64(3, 'UTC') DEFAULT now64(3)
)
ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY toDate(ts)
ORDER BY (env, host, ts, row_id)
TTL toDateTime(ts) + INTERVAL 90 DAY;

-- general log, audit log, normalized login failures (op = FAILED_CONNECT).
CREATE TABLE IF NOT EXISTS dba_logs___ENV__.query_events
(
    ts          DateTime64(6, 'UTC'),
    env         LowCardinality(String),
    host        LowCardinality(String),
    managed     Bool,
    engine      LowCardinality(String),
    source      LowCardinality(String),
    row_id      UInt64,
    kind        LowCardinality(String),
    user        String,
    client      String,
    conn_id     UInt64,
    query_id    UInt64,
    op          LowCardinality(String),
    db          String,
    object      String,
    retcode     Int32,
    fingerprint UInt64,
    query       String CODEC(ZSTD(3)),
    truncated   Bool DEFAULT false,
    ingested_at DateTime64(3, 'UTC') DEFAULT now64(3)
)
ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY toDate(ts)
ORDER BY (env, host, kind, ts, row_id)
TTL toDateTime(ts) + INTERVAL 7 DAY DELETE WHERE kind = 'general',
    toDateTime(ts) + INTERVAL 400 DAY;

-- binlog / oplog summaries, DDL, big transactions and security events.
CREATE TABLE IF NOT EXISTS dba_logs___ENV__.change_events
(
    ts          DateTime64(6, 'UTC'),
    env         LowCardinality(String),
    host        LowCardinality(String),
    managed     Bool,
    engine      LowCardinality(String),
    source      LowCardinality(String),
    row_id      UInt64,
    kind        LowCardinality(String),
    category    LowCardinality(String),
    db          String,
    object      String,
    op          LowCardinality(String),
    events      UInt64,
    rows        UInt64,
    bytes       UInt64,
    pos         String,
    conn_id     UInt64,
    session     String,
    statement   String CODEC(ZSTD(3)),
    truncated   Bool DEFAULT false,
    ingested_at DateTime64(3, 'UTC') DEFAULT now64(3)
)
ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY toDate(ts)
ORDER BY (env, host, ts, row_id)
TTL toDateTime(ts) + INTERVAL 90 DAY;

-- controller events (Job, audit, conf change, alert, diag, controller log).
CREATE TABLE IF NOT EXISTS dba_logs___ENV__.events
(
    ts          DateTime64(6, 'UTC'),
    env         LowCardinality(String),
    host        LowCardinality(String),
    managed     Bool,
    engine      LowCardinality(String),
    source      LowCardinality(String),
    row_id      UInt64,
    kind        LowCardinality(String),
    ref         String,
    actor       String,
    action      String,
    state       LowCardinality(String),
    text        String CODEC(ZSTD(3)),
    attrs       Map(String, String) CODEC(ZSTD(3)),
    ingested_at DateTime64(3, 'UTC') DEFAULT now64(3)
)
ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY toYYYYMM(ts)
ORDER BY (env, host, ts, row_id)
TTL toDateTime(ts) + INTERVAL 400 DAY;

INSERT INTO dba_logs___ENV__.schema_version (version) VALUES (1);
