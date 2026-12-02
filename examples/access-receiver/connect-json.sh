#!/bin/sh
# Calls the receiver with plain HTTP + Connect JSON (no generated client).
# Usage: MU_ACCESS_URL=http://localhost:8080 MU_ACCESS_INGEST_TOKEN=... \
#        MU_ACCESS_QUERY_TOKEN=... sh examples/access-receiver/connect-json.sh
set -eu
URL=${MU_ACCESS_URL:-http://localhost:8080}

# Ingest one delivery over Connect JSON (the delivery id is the Idempotency-Key
# header; timestamps are RFC 3339). Repeating the call is acknowledged with
# {"duplicate":true,...} and counted once.
curl -sS -X POST "$URL/access.v1.V2FlyAccessIngestService/IngestLokiPush" \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $MU_ACCESS_INGEST_TOKEN" \
  -H "Idempotency-Key: example-delivery-1" \
  -d '{"streams":[{"labels":{"service":"v2ray","node_id":"hk-1"},"entries":[{"time":"2026-12-02T08:00:00.000000001Z","line":"2026/12/02 16:00:10 from tcp:1.2.3.4:5555 accepted tcp:www.google.com:443 [in -> direct] email: u1@loxcloud.com#vless"}]}]}'
echo

# The same delivery through the Loki JSON webhook used by loki-gateway.
curl -sS -o /dev/null -w "webhook: %{http_code}\n" -X POST "$URL/internal/v1/loki/v2fly" \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $MU_ACCESS_INGEST_TOKEN" \
  -H "Idempotency-Key: example-delivery-1" \
  -d '{"streams":[{"stream":{"service":"v2ray","node_id":"hk-1"},"values":[["1796198400000000001","2026/12/02 16:00:10 from tcp:1.2.3.4:5555 accepted tcp:www.google.com:443 [in -> direct] email: u1@loxcloud.com#vless"]]}]}'

# Statistics (64-bit counters are JSON strings).
curl -sS -X POST "$URL/access.v1.V2FlyAccessQueryService/GetSummary" \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $MU_ACCESS_QUERY_TOKEN" \
  -d '{"filter":{"from":"2026-12-02T00:00:00Z","to":"2026-12-03T00:00:00Z","accounts":["u1@loxcloud.com"]}}'
echo

curl -sS -X POST "$URL/access.v1.V2FlyAccessQueryService/GetTimeSeries" \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $MU_ACCESS_QUERY_TOKEN" \
  -d '{"filter":{"from":"2026-12-02T00:00:00Z","to":"2026-12-03T00:00:00Z"},"bucket":"BUCKET_HOUR","timezone":"Asia/Shanghai"}'
echo
