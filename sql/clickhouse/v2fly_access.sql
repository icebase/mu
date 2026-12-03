-- ClickHouse schema for mu-access-receiver (V2Fly domain access events).
--
-- Apply once per database (or set access.clickhouse.auto_create_schema: true):
--   sed -e 's/${EVENT_RETENTION_DAYS}/90/' -e 's/${DELIVERY_RETENTION_DAYS}/7/' \
--     sql/clickhouse/v2fly_access.sql | clickhouse-client --database <db> --multiquery
--
-- ${EVENT_RETENTION_DAYS}    how long access events are kept (default 90).
-- ${DELIVERY_RETENTION_DAYS} how long idempotency records are kept (default 7).
--                            It MUST be longer than the Loki Gateway's longest
--                            retry window for a delivery.
--
-- Idempotency model (the table engines are non-replicated MergeTree):
--   1. A delivery id first gets a 'pending' record carrying the payload hash.
--      The record that was inserted FIRST owns the id. "First" is the table's
--      insertion order (_block_number, persisted by enable_block_number_column):
--      ClickHouse assigns the block number atomically when the part becomes
--      visible, so of two racing receivers the later one always sees the earlier
--      record on its re-read and answers 409 before it writes any event.
--   2. The events are inserted as one block (only by the owner).
--   3. A 'committed' record is written; only then is the delivery acknowledged.
-- A crash or lost response between steps leaves a pending record; the retry
-- with the same id and payload resumes at step 2, so rows of one delivery can
-- be physically present more than once. Every query therefore counts
-- uniqExact(delivery_id, event_seq) instead of count(), which is also what
-- keeps a late retry (after the delivery record expired) from double counting
-- while the events still exist.
--
-- On a replicated/clustered setup, read with select_sequential_consistency=1
-- (or route reads and writes to the same replica) so the id lookup sees the
-- record written by the previous attempt.

CREATE TABLE IF NOT EXISTS v2fly_access_events
(
    -- V2Fly accept time (UTC), interpreted from the log in access.log_timezone.
    event_time    DateTime64(6, 'UTC'),
    -- Loki entry timestamp, kept for auditing.
    loki_time     DateTime64(9, 'UTC'),
    received_at   DateTime64(3, 'UTC') DEFAULT now64(3),
    node_id       LowCardinality(String),
    -- Raw account identifier, including protocol suffixes such as '#vless'.
    backend_email String,
    -- backend_email without the '#...' suffix, lower-cased.
    account       String,
    -- Normalized full hostname and its eTLD+1.
    domain        String,
    root_domain   LowCardinality(String),
    -- (delivery_id, event_seq) identifies an event across retries.
    delivery_id   String,
    event_seq     UInt32
)
ENGINE = MergeTree
PARTITION BY toYYYYMM(event_time)
ORDER BY (toDate(event_time), node_id, account, event_time)
TTL toDateTime(event_time) + INTERVAL ${EVENT_RETENTION_DAYS} DAY DELETE;

CREATE TABLE IF NOT EXISTS v2fly_access_deliveries
(
    delivery_id  String,
    -- sha256 of the canonical batch (labels sorted; entry order preserved).
    payload_hash String,
    -- 'pending' before the events are written, 'committed' after.
    status       LowCardinality(String),
    -- Events stored (committed records only).
    event_count  UInt32,
    recorded_at  DateTime64(3, 'UTC') DEFAULT now64(3)
)
ENGINE = MergeTree
ORDER BY (delivery_id, recorded_at)
TTL toDateTime(recorded_at) + INTERVAL ${DELIVERY_RETENTION_DAYS} DAY DELETE
SETTINGS enable_block_number_column = 1;
