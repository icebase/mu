# mu-access-receiver

`mu-access-receiver` is a standalone service (`cmd/mu-access-receiver`) built on
[Butterfly Core](https://butterfly.orx.me/core). It

1. receives V2Fly and Trojan access-log batches forwarded by the Loki Gateway,
2. stores one event per accepted hostname access in ClickHouse, and
3. serves statistics over ConnectRPC.

Node-side `mu` keeps reporting total traffic through the Stats API; this service
does not depend on the old MU #11/#12 access-report RPC. It runs independently
of `cmd/mu` and `cmd/ss-server`.

```text
node stdout -> collector -> loki-gateway --(webhook, Idempotency-Key)--> mu-access-receiver --> ClickHouse
                                                                                    ^
                              trusted backends / admin services --(ConnectRPC)------+
```

## Contract

The versioned contract is `access/v1/access.proto` (package `access.v1`). Go
messages, the Connect client and the Connect handler are generated into
`proto/access/v1`.

| Service | Auth | RPCs |
| --- | --- | --- |
| `V2FlyAccessIngestService` | ingest token | `IngestLokiPush` |
| `V2FlyAccessQueryService` | query token | `GetSummary`, `GetTimeSeries`, `ListTopDomains`, `ListTopAccounts`, `ListTopNodes` |

Routes (all served on `server.http.addr`):

| Route | Purpose |
| --- | --- |
| `/access.v1.V2FlyAccessIngestService/IngestLokiPush` | Connect ingest |
| `/access.v1.V2FlyAccessQueryService/<RPC>` | Connect statistics |
| `POST /internal/v1/loki/v2fly` | Loki JSON webhook (KON-178 transport), same logic as `IngestLokiPush` |

The previously drafted hand-written `/internal/v1/access/...` REST query routes
are **not** part of this service.

### Regenerating code

```sh
make proto-access            # buf generate --template buf.gen.access.yaml --path access
buf lint --path access
```

The template pins `protocolbuffers/go:v1.34.1` and `connectrpc/go:v1.18.1`, the
versions used for the existing `proto/v1` code, so regeneration is reproducible
and touches nothing outside `proto/access`.

## Ingest

### Authentication and delivery id

`Authorization: Bearer <ingest token>` and `Idempotency-Key: <delivery id>` are
required on both entry points. The delivery id is 1–128 printable ASCII
characters without spaces. The ingest token cannot call the query service, and
the query token cannot ingest.

### Loki JSON webhook (`POST /internal/v1/loki/v2fly`)

`Content-Type: application/json`, body in Loki push format (a third structured
metadata element per value is accepted and ignored):

```json
{"streams":[{"stream":{"service":"v2ray","node_id":"hk-1"},
             "values":[["1796198400000000001","2026/12/02 16:00:10 from tcp:1.2.3.4:5555 accepted tcp:www.google.com:443 [in -> direct] email: u1@loxcloud.com#vless"]]}]}
```

The adapter converts the JSON into the same batch model the Connect handler
uses (labels sorted by key, entry order preserved, nanosecond timestamps), so
both entry points share authentication, validation, limits, idempotency state
and persistence.

| Outcome | Connect code | Webhook status |
| --- | --- | --- |
| Stored (or already stored) | OK | `204` |
| Bad envelope, unknown node, missing/invalid `Idempotency-Key`, bad `Content-Type` | `InvalidArgument` | `400` |
| Missing/invalid bearer token | `Unauthenticated` | `401` |
| Same id, different payload | `AlreadyExists` | `409` |
| Body, stream-count or entry-count limit exceeded | `ResourceExhausted` | `413` |
| Transient storage failure | `Unavailable` | `503` (the gateway retries with the same id) |

A delivery is acknowledged only after every event row and the commit record are
stored. Error responses never contain database errors, raw log lines or tokens.

### Trojan access logs

Streams whose `compose_service` label is `trojan` or `trajon` (both spellings
exist in production; matching is case-insensitive) are parsed as Trojan logs.
Every other stream, including streams without the label, keeps using the V2Fly
parser, so existing V2Fly ingest is unchanged. The production Loki labels of
the Trojan containers are `type="mu"`, `source="stdout"`, `nodes="<node>"` and
`compose_service`; `access.node.label` must name the label that carries the node
(for example `nodes`) and `access.node.map` must list its values. A batch can mix
V2Fly and Trojan streams.

Only the line written when an authenticated connection closes is an access
record. Two formats are accepted:

```text
[INFO]  2026/12/11 15:51:27 user <sha224> from <client_ip:port> tunneling to <host:port> closed sent: 44.07 KiB recv: 107.81 KiB
time=2026-12-11T15:47:04.393Z level=INFO msg="user connection closed" user=<sha224> remote=<client_ip:port> target=<host:port> sent="127 B" recv="86 B"
```

* The legacy text time has no zone and is interpreted in `access.log_timezone`;
  the `slog` time is RFC 3339. Both are stored as UTC.
* `target` goes through the same hostname rules as V2Fly: IP targets are skipped
  as `ip_destination`, invalid names as `invalid_domain`; `domain` and
  `root_domain` (eTLD+1) are stored.
* `user` must be a 56-character hexadecimal SHA224 digest (case-insensitive,
  stored lower-case), otherwise the line is skipped as `invalid_user`. No lookup
  against a business database is needed: `account = backend_email =
  "trojan:<sha224>"`. The `trojan:` prefix keeps Trojan accounts disjoint from
  V2Fly e-mail accounts, and `trojan:<sha224>` passes through the
  account filter normalization unchanged.
* All other Trojan lines (`tcp connection accepted`, `tls connection accepted`,
  `tls handshake failed`, `connection with invalid trojan header`,
  `redirecting connection`, `redirection done`, legacy lines without `closed`)
  are skipped as `ignored`; text that is not a Trojan log at all is `malformed`.

**Same metric as V2Fly.** Trojan stores the number of distinct access requests
only. `sent`/`recv` byte counts are parsed away and never stored; exact traffic
accounting stays with the MU gRPC Stats API. Trojan and V2Fly events share
tables, idempotency and queries, so one `AccessFilter` can combine both kinds of
accounts, e.g. `accounts: ["<uuid>@loxcloud.com", "trojan:<sha224>"]`.

### Node mapping

`access.node.label` (default `node_id`) names the trusted stream label.
`access.node.map` is **required**: the service refuses to start without at least
one entry. Only listed label values are accepted and are translated to the mapped
node id (the mapped ids must look like identifiers,
`[A-Za-z0-9][A-Za-z0-9._:-]{0,63}`). Unknown values and streams without the
label are rejected with `InvalidArgument` / `400` by both entry points, so a
misconfigured or hostile sender cannot create nodes. One batch may contain
streams of several nodes.

> **Open item (needs a redacted real push).** The loki-gateway (KON-178) and the
> examples here use the placeholder labels `service=v2ray` and `node_id=<id>`.
> Confirm the real label that identifies a MU node, and its values, before
> enabling. `testdata/loki_push.json` is the shared fixture (multi-node, `#vless`,
> IP/no-account/rejected/malformed lines); it is used verbatim by the receiver
> tests and by the Gateway end-to-end run below. Drop the real sample next to it
> to verify.

### What is stored

Only V2Fly lines with status `accepted` and a **hostname** target, and Trojan
`user connection closed` records with a hostname target, are stored.
Parsed fields:

| Column | Meaning |
| --- | --- |
| `node_id` | from the stream label / map |
| `backend_email` | raw account identifier from the log, e.g. `U1@x.com#vless` |
| `account` | `backend_email` without the `#...` suffix, lower-cased; merges VMess/VLESS access of one proxy account |
| `domain` | full host, lower-cased, trailing dot removed |
| `root_domain` | eTLD+1 (`golang.org/x/net/publicsuffix`); a public suffix or single label is its own root |
| `event_time` | V2Fly accept time, interpreted in `access.log_timezone`, stored as UTC (µs precision) |
| `loki_time` | Loki entry timestamp (ns), kept for auditing |
| `delivery_id`, `event_seq` | stable identity of the event: delivery id and flat entry index |

Plain access logs carry no byte counts, so v1 reports request counts only.

Skipped lines are counted by reason in `IngestLokiPushResponse.skipped_events`
and in the `mu_access_events_skipped_total{reason}` metric: `ip_destination`,
`no_account`, `rejected`, `malformed`, `invalid_domain` (including all-numeric
top-level labels such as `1.2.3.999`), `oversize_line`; Trojan adds `invalid_user` and
`ignored`.

The `account` convention for callers: the backend that knows a user or order UUID
converts it to the e-mail the node uses (for example `<uuid>@loxcloud.com`) and
queries by `accounts` (merged across protocol suffixes) or by `backend_email`
(exact, for one protocol). The service itself has no dependency on LoxCloud
MySQL.

### Idempotency and crash recovery

ClickHouse is not transactional, so a delivery goes through three steps, each its
own insert:

1. a `pending` record `(delivery_id, payload_hash)` in `v2fly_access_deliveries`;
2. the events as one insert block into `v2fly_access_events`;
3. a `committed` record, after which the delivery is acknowledged.

`payload_hash` is a SHA-256 of the canonical batch: stream order, labels sorted by
key (so label order in the transport does not matter), entry order, timestamps,
lines, and duplicate entries. A repeated delivery with the same hash is
acknowledged again without writing (`duplicate: true`); the same id with another
hash is `AlreadyExists`/`409`, including while the first attempt is only
`pending`.

**Atomic claim across receivers.** The first record written for an id decides
which payload owns it. "First" is ClickHouse's insertion order, not a clock: the
deliveries table is created with `enable_block_number_column = 1`, and
`_block_number` (assigned atomically per insert and kept through merges) orders
the records of an id. A receiver writes its `pending` record, then reads all
records of the id ordered by `_block_number`; the payload of the first record
owns the id and every other payload gets `AlreadyExists`/`409`, so two receivers
that get *different* payloads for the same id at the same moment cannot both
store events (the loser never reaches step 2). `OpenClickHouse` verifies the
setting at startup (also with `auto_create_schema: false`) and refuses to start
otherwise; apply the shipped DDL rather than a hand-written one.

| Failure | Result of the retry (same id) |
| --- | --- |
| Crash or error before/at the pending record | starts over |
| Events not stored | resumes at step 2 |
| Events stored, response lost / crash before commit | resumes at step 2, **writing the rows a second time** |
| Commit stored, response lost | acknowledged as duplicate, nothing written |
| Receiver restart | all state is in ClickHouse; same as above |

Because step 2 can leave physical duplicate rows (and a late retry after the
delivery record expired would add rows too), **every query counts
`uniqExact(delivery_id, event_seq)` instead of `count()`**. Duplicate rows are
therefore invisible to all five RPCs, and `event_seq` is the flat entry index so
it stays stable regardless of parse rules. Cost: queries hash two columns per
matching row; the 31-day window cap bounds this.

Concurrent redelivery of one id inside a receiver is serialized per id; across
receivers identical payloads are safe because of the distinct counting and
different payloads are arbitrated by the claim above
(`TestClickHouseConcurrentConflictingFirstDeliveries` runs two independent
receivers against real ClickHouse for 60 rounds).

**Retention.** `delivery_retention_days` (default 7) should exceed the
loki-gateway retry window. The gateway retries a batch with exponential backoff
(capped at 5 minutes by default) and keeps it until acknowledged, so only a
receiver outage longer than the retention can outlive a record. If that happens,
the retry is treated as a new delivery: it rewrites its rows, which queries still
count once while the events exist (`event_retention_days`, default 90), but a
changed payload under a reused id is no longer detected. Raise the value if the
gateway queue may hold batches for longer.

**Replicated ClickHouse.** The id lookup must see the previous attempt's records:
read with `select_sequential_consistency=1` or keep reads and writes on one
replica. The shipped DDL targets a single node (plain `MergeTree`); the claim
relies on `_block_number` being one monotonic sequence per table, which a
multi-replica or sharded layout would have to reproduce (for example by routing
one id to one shard).

## Statistics queries

The query token may read across nodes. All counts are **de-duplicated request
counts keyed by the V2Fly accept time**; recent windows are affected by the
collection → Loki → gateway → ingest delay, so the last few minutes may still be
incomplete.

Common filter (`AccessFilter`):

| Field | Rule |
| --- | --- |
| `from`, `to` | required timestamps, window `[from, to)`, `from < to`, at most 31 days |
| `node_ids` | optional, ≤ 50 exact node ids (OR); each must be a valid identifier (blank or malformed values are `InvalidArgument`) |
| `accounts` | optional, ≤ 100 (V2Fly e-mails and `trojan:<sha224>` together), normalized like the stored `account` (OR) |
| `backend_email` | optional exact raw identifier |
| `domain` | optional exact host, normalized like the stored value |
| `root_domain` | optional; the input is normalized and reduced to its eTLD+1 like the stored value, so `www.google.com` and `google.com` both select `google.com` (`cdn.example.co.uk` selects `example.co.uk`) |

Different conditions combine with AND. Too many values or an invalid element
returns `InvalidArgument`.

| RPC | Extra parameters | Response |
| --- | --- | --- |
| `GetSummary` | — | `request_count`, `unique_domains`, `unique_root_domains`, `unique_accounts`, `active_nodes` |
| `GetTimeSeries` | `bucket` (`BUCKET_HOUR` default, `BUCKET_DAY`), `timezone` (IANA, default `UTC`) | `bucket`, `timezone`, `items[]{bucket_start, request_count}` |
| `ListTopDomains` | `group_by` (`DOMAIN_GROUP_BY_ROOT_DOMAIN` default, `DOMAIN_GROUP_BY_HOST`), `limit` (default 20, 1–100) | `group_by`, `items[]{domain, request_count}` |
| `ListTopAccounts` | `limit` | `items[]{account, request_count}` |
| `ListTopNodes` | `limit` | `items[]{node_id, request_count}` |

Details: time series buckets start on local whole hours / local midnight of the
requested zone (for example `Asia/Kolkata` hours start at `:30` UTC), ascend,
include empty buckets with count zero, and the first/last bucket only count rows
inside `[from, to)`. ClickHouse returns minute-level distinct counts and the
service folds them onto the same Go-computed bucket boundaries it uses for
zero-filling, so aggregation and filling cannot disagree. This also holds across
DST transitions, including half-hour shifts (`Australia/Lord_Howe`, 2026-10-04:
the bucket at the shift is 30 minutes long and later hours stay on the local
hour); a day bucket follows the local date. Rankings sort by `request_count` descending, then by key
(`domain` / `account` / `node_id`) ascending. With no data, counts are zero,
rankings are empty and the series is all zero buckets.

Errors: `InvalidArgument` (bad filter, time zone, limit, enum), `Unauthenticated`,
`DeadlineExceeded` (query timeout), `Unavailable` (storage). ClickHouse queries
are parameterized (including `LIMIT`), run under `access.clickhouse.query_timeout`
(also sent as `max_execution_time`), and neither responses nor logs include
database error details or raw log lines: a failed query logs only the RPC name
and a fixed category (`timeout`, `canceled`, `storage_error`), and an ingest
storage failure logs only the operation and that category.

## Configuration

See `config/access-receiver.example.yaml`. Butterfly reads one YAML document
(`BUTTERFLY_CONFIG_TYPE=file`, `BUTTERFLY_CONFIG_FILE_PATH=...`, or Consul);
service settings are under `access`.

| Key | Default | Meaning |
| --- | --- | --- |
| `server.http.addr` (core) | `:8080` | listen address for webhook + Connect |
| `server.admin.addr` (core) | `:2223` | `/metrics`, `/healthz`, `/readyz` (readiness includes a ClickHouse ping) |
| `access.ingest_token_env`, `access.query_token_env` | required | names of env vars holding two different tokens (≥ 16 bytes) |
| `access.max_body_bytes` | 4 MiB | request body cap (webhook and Connect) |
| `access.max_streams` / `max_entries` / `max_line_bytes` | 100 / 5000 / 8192 | batch limits (over the first two → 413) |
| `access.log_timezone` | `UTC` | zone of V2Fly's zone-less timestamps |
| `access.node.label` / `access.node.map` | `node_id` / **required** | node mapping |
| `access.clickhouse.addr`, `database`, `username`, `password_env`, `secure` | — | connection |
| `access.clickhouse.dial_timeout` / `write_timeout` / `query_timeout` / `max_open_conns` | 5s / 15s / 20s / 10 | timeouts and pool |
| `access.clickhouse.auto_create_schema` | `false` | apply the DDL at startup |
| `access.clickhouse.event_retention_days` / `delivery_retention_days` | 90 / 7 | TTLs written by `auto_create_schema` |

Tokens come only from the environment and are never printed; Butterfly masks
credential-looking log attributes. Metrics (`mu_access_ingest_total{result}`,
`mu_access_events_ingested_total`, `mu_access_events_skipped_total{reason}`,
`mu_access_query_total{rpc,result}`, `mu_access_query_duration_seconds{rpc}`)
use fixed label vocabularies only: no account, domain, node or token labels.

## DDL

`sql/clickhouse/v2fly_access.sql` (also embedded in the binary). Retention is a
template placeholder:

```sh
sed -e 's/${EVENT_RETENTION_DAYS}/90/' -e 's/${DELIVERY_RETENTION_DAYS}/7/' \
  sql/clickhouse/v2fly_access.sql | clickhouse-client --database mu_access --multiquery
```

or set `access.clickhouse.auto_create_schema: true`. Events are partitioned by
month, ordered by `(toDate(event_time), node_id, account, event_time)` and expire
by TTL. The deliveries table needs `SETTINGS enable_block_number_column = 1`
(ClickHouse ≥ 25.x; it is part of the shipped DDL) for the idempotency claim.
Retention is limited to 10950 days.

## Deployment

```sh
make build-access-receiver          # bin/mu-access-receiver
docker build -f Dockerfile.access-receiver -t mu-access-receiver .

export BUTTERFLY_CONFIG_TYPE=file BUTTERFLY_CONFIG_FILE_PATH=/etc/mu/access-receiver.yaml
export BUTTERFLY_TRACING_DISABLE=true      # or set BUTTERFLY_TRACING_ENDPOINT
export MU_ACCESS_INGEST_TOKEN=... MU_ACCESS_QUERY_TOKEN=... MU_ACCESS_CLICKHOUSE_PASSWORD=...
./bin/mu-access-receiver
```

On SIGTERM/SIGINT Butterfly marks the service not-ready, drains in-flight HTTP
requests, then runs the teardown that closes the ClickHouse connection. Point the
loki-gateway at `https://<host>/internal/v1/loki/v2fly` with
`webhook.bearer_token_env` set to the ingest token.

## Examples

* `examples/access-receiver/main.go` — generated Go client (`GetSummary`,
  `GetTimeSeries`, `ListTopDomains`).
* `examples/access-receiver/connect-json.sh` — plain HTTP: Connect JSON ingest
  and queries, and the webhook call. These exact requests are exercised by
  `TestConnectJSONExamples`.

Connect JSON queries use camelCase field names (`nodeIds`, `backendEmail`),
RFC 3339 timestamps, enum names, and strings for 64-bit counters:

```sh
curl -sS -X POST "$URL/access.v1.V2FlyAccessQueryService/GetSummary" \
  -H "Content-Type: application/json" -H "Authorization: Bearer $MU_ACCESS_QUERY_TOKEN" \
  -d '{"filter":{"from":"2026-12-02T00:00:00Z","to":"2026-12-03T00:00:00Z","accounts":["u1@loxcloud.com"]}}'
# {"requestCount":"...","uniqueDomains":"...","uniqueRootDomains":"...","uniqueAccounts":"...","activeNodes":"..."}
```

## Tests

```sh
make test-access                                   # unit + transport tests (no ClickHouse needed)
MU_ACCESS_TEST_CLICKHOUSE_ADDR=127.0.0.1:9000 make test-access   # + real ClickHouse and process lifecycle tests
```

The ClickHouse-backed tests create and drop a throwaway database per test.
They cover: fixture → replay with the same id through the webhook and Connect →
all five RPCs through the generated client (including `UTC` / `Asia/Shanghai` /
`Asia/Kolkata` bucketing, both `group_by` values, tie ordering, boundaries,
multi-value and combined filters, SQL-looking values, empty data, timeouts),
crash/lost-response/restart recovery, two racing receivers with the same and
with different payloads, the half-hour DST series with real events, `root_domain`
subdomain filters, a schema without `enable_block_number_column` being rejected,
ClickHouse unavailable, and a built binary started with a file config and stopped
with SIGTERM. Without ClickHouse, the unit and transport tests additionally cover
the strict webhook envelope, identical timestamp limits on both entry points,
unknown nodes on both entry points, bucket boundaries for many zones, and a
marker string proving storage errors are not logged.

### Gateway → receiver end-to-end record

Run on 2026-12-03 with the real binaries: loki-gateway
[PR #2](https://github.com/orvice/loki-gateway/pull/2) (`03ca8ac`, webhook enabled,
`match: {service: v2ray}`, `node_label: node_id`) in front of a stub Loki and a
built `mu-access-receiver` backed by ClickHouse 25.8 with
`access.node.map {hk-1, us-1}` and `log_timezone: UTC`. The shared
`testdata/loki_push.json` was pushed to the gateway's `/loki/api/v1/push` twice
(plain JSON, then gzip JSON):

```text
push json: 204   push gzip json: 204          (gateway fan-out, own Idempotency-Key per push)
deliveries: 2 ids, each pending -> committed with event_count 6
GetSummary:    requestCount 12, uniqueDomains 4, uniqueRootDomains 4, uniqueAccounts 3, activeNodes 2
ListTopNodes:  hk-1 = 8, us-1 = 4
```

Each of the two pushes stored the fixture's 6 accepted events (12 in total, two
deliveries), so the gateway transport, authentication, the Loki JSON envelope and
the receiver agree on the fixture. This does **not** replace confirming the label
and values with a redacted production push (open item 1). The gateway pins an
older Butterfly that binds gRPC to a fixed port `:9090`, which was moved for the
local run only.

## Open items for integration

1. A redacted real Loki push to confirm the real node label and encoding (see
   above); the loki-gateway may need the label name from `access.node.label`.
2. Apply the DDL on the target ClickHouse and send one repeated delivery before
   relying on the counts.
3. Provision the two tokens and the gateway webhook URL/token.
4. Consider a roll-up (materialized view) if the 31-day `uniqExact` scans become
   too slow at production volume.
