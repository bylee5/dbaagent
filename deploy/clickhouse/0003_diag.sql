-- Schema version 3 (docs/diag.md 6, step D6): diagnostic captures move from the metadata
-- database to ClickHouse. Five tables per env database; every row carries capture_id, env, host,
-- engine and expire_at (the policy's keep_days from the start of the capture, 7 days for a
-- failed one), which the TTL deletes by. The controller inserts as relay and deletes a capture's
-- rows from every table when a person deletes it or the 100GiB total is passed.
--
-- apply.sh runs this file once per env database, when schema_version is below 3.

-- one capture: the list
CREATE TABLE IF NOT EXISTS dba_logs___ENV__.diag_captures
(
    capture_id     String,
    env            LowCardinality(String),
    host           LowCardinality(String),
    engine         LowCardinality(String),
    agent_id       String,
    trigger_name   LowCardinality(String),
    trigger_values Map(String, Float64),
    job_id         String,
    status         LowCardinality(String),
    message        String,
    size           UInt64,
    sha256         String,
    files          Array(String),
    file_sizes     Array(UInt64),
    dropped        Array(String),
    errors         Array(String),
    stopped        LowCardinality(String),
    note           String,
    started_at     DateTime64(3, 'UTC'),
    finished_at    DateTime64(3, 'UTC'),
    recorded_at    DateTime64(3, 'UTC'),
    expire_at      DateTime('UTC')
)
ENGINE = ReplacingMergeTree(recorded_at)
PARTITION BY toYYYYMM(started_at)
ORDER BY (env, host, started_at, capture_id)
TTL expire_at DELETE;

-- the bundle as sent (tar.gz): download and the raw files
CREATE TABLE IF NOT EXISTS dba_logs___ENV__.diag_bundles
(
    capture_id  String,
    env         LowCardinality(String),
    host        LowCardinality(String),
    engine      LowCardinality(String),
    started_at  DateTime64(3, 'UTC'),
    size        UInt64,
    sha256      String,
    data        String CODEC(NONE),
    recorded_at DateTime64(3, 'UTC'),
    expire_at   DateTime('UTC')
)
ENGINE = ReplacingMergeTree(recorded_at)
PARTITION BY toYYYYMM(started_at)
ORDER BY (env, host, capture_id)
TTL expire_at DELETE;

-- sessions and operations every second: processlist, innodb_trx, lock_wait, currentop
CREATE TABLE IF NOT EXISTS dba_logs___ENV__.diag_sessions
(
    capture_id   String,
    env          LowCardinality(String),
    host         LowCardinality(String),
    engine       LowCardinality(String),
    ts           DateTime64(3, 'UTC'),
    kind         LowCardinality(String),
    sid          String,
    user         String,
    client       String,
    db           String,
    command      LowCardinality(String),
    state        String,
    time_sec     Float64,
    waiting      UInt8,
    blocking_sid String,
    plan         String,
    query        String CODEC(ZSTD(3)),
    fingerprint  String CODEC(ZSTD(3)),
    digest       String,
    norm_ver     UInt8,
    attrs        Map(String, String) CODEC(ZSTD(3)),
    expire_at    DateTime('UTC')
)
ENGINE = ReplacingMergeTree
PARTITION BY toYYYYMM(ts)
ORDER BY (env, host, capture_id, ts, kind, sid)
TTL expire_at DELETE;

-- MySQL global status and MongoDB serverStatus every second, as collected (no rates)
CREATE TABLE IF NOT EXISTS dba_logs___ENV__.diag_status
(
    capture_id String,
    env        LowCardinality(String),
    host       LowCardinality(String),
    engine     LowCardinality(String),
    ts         DateTime64(3, 'UTC'),
    name       LowCardinality(String),
    value      Float64,
    expire_at  DateTime('UTC')
)
ENGINE = ReplacingMergeTree
PARTITION BY toYYYYMM(ts)
ORDER BY (env, host, capture_id, name, ts)
TTL expire_at DELETE;

-- OS values every second from /proc, as collected (counters stay counters)
CREATE TABLE IF NOT EXISTS dba_logs___ENV__.diag_os
(
    capture_id String,
    env        LowCardinality(String),
    host       LowCardinality(String),
    engine     LowCardinality(String),
    ts         DateTime64(3, 'UTC'),
    metric     LowCardinality(String),
    value      Float64,
    expire_at  DateTime('UTC')
)
ENGINE = ReplacingMergeTree
PARTITION BY toYYYYMM(ts)
ORDER BY (env, host, capture_id, metric, ts)
TTL expire_at DELETE;

INSERT INTO dba_logs___ENV__.schema_version (version) VALUES (3);
