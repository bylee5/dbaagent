-- dba_logs_global: controller events with no env (vault, retention, controller log).
-- Same events table as schema.sql (docs/log-collection.md 6.1).

CREATE DATABASE IF NOT EXISTS dba_logs_global;

CREATE TABLE IF NOT EXISTS dba_logs_global.schema_version
(
    version    UInt32,
    applied_at DateTime('UTC') DEFAULT now()
)
ENGINE = ReplacingMergeTree(applied_at)
ORDER BY version;

CREATE TABLE IF NOT EXISTS dba_logs_global.events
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

INSERT INTO dba_logs_global.schema_version (version) VALUES (1);
