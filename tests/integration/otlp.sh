# Sourced by docker.sh. Exercise the real, separately bound OTLP listener.
otlp_address=$(compose port capscope 4318)
[[ $otlp_address == 127.0.0.1:* ]]
otlp="http://$otlp_address/test/v1"

# Write credentials and UI sessions must remain separate in both directions.
[[ $(curl -sS --max-time 5 -o /dev/null -w '%{http_code}' \
    -H "Authorization: Bearer $token" -H 'Content-Type: application/json' \
    --data-binary '{}' "$otlp/logs") == 401 ]]
[[ $(curl -sS --max-time 5 -o /dev/null -w '%{http_code}' \
    -H "Authorization: Bearer $OTEL_INGEST_TOKEN" "$base/api/logs") == 401 ]]
api /api/settings | jq -e '
    (tostring | contains(env.OTEL_INGEST_TOKEN) | not) and
    (tostring | contains(env.CAPSCOPE_AUTH_PASS) | not)
' >/dev/null

export_signal() {
    local code
    code=$(gzip -c | curl --max-time 10 -sS -o "$work/response.json" -w '%{http_code}' \
        -H "Authorization: Bearer $OTEL_INGEST_TOKEN" \
        -H 'Content-Type: application/json' -H 'Content-Encoding: gzip' \
        --data-binary @- "$otlp/$1")
    [[ $code == 200 ]]
    jq -e '. == {}' "$work/response.json" >/dev/null
}
export_signal logs <<'JSON'
{"resourceLogs":[{
  "resource":{"attributes":[{"key":"service.name","value":{"stringValue":"cart"}}]},
  "scopeLogs":[{"logRecords":[{
    "body":{"stringValue":"cart password=fixture-canary"},
    "traceId":"000102030405060708090a0b0c0d0e0f","spanId":"0001020304050607"
  }]}]
}]}
JSON
export_signal traces <<'JSON'
{"resourceSpans":[{
  "resource":{"attributes":[{"key":"service.name","value":{"stringValue":"cart"}}]},
  "scopeSpans":[{"spans":[{
    "traceId":"000102030405060708090a0b0c0d0e0f","spanId":"0001020304050607","name":"checkout"
  }]}]
}]}
JSON
export_signal metrics <<'JSON'
{"resourceMetrics":[{
  "resource":{"attributes":[{"key":"service.name","value":{"stringValue":"cart"}}]},
  "scopeMetrics":[{"metrics":[{"name":"queue","gauge":{"dataPoints":[{"asInt":"37"}]}}]}]
}]}
JSON
check_otlp_history() {
    api '/api/logs?app=cart' | jq -e '
        (.logs | length) == 1 and .logs[0].line == "cart password=[REDACTED]" and
        .logs[0].otlp.trace_id == "000102030405060708090a0b0c0d0e0f"
    ' >/dev/null
    api '/api/traces/000102030405060708090a0b0c0d0e0f' | jq -e '
        (.spans | length) == 1 and .spans[0].name == "checkout" and .spans[0].span_id == "0001020304050607"
    ' >/dev/null
    api '/api/otlp/metrics?app=cart&name=queue' |
        jq -e '(.points | length) == 1 and .points[0].point.asInt == "37"' >/dev/null
}
check_otlp_history
echo "Verified isolated OTLP credentials and gzip ingestion through the production image"
