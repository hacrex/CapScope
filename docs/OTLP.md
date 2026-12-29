# OTLP over HTTP

CapScope can accept logs, traces and metrics on a dedicated HTTP listener in serve mode. Leave `OTEL_LISTEN` empty to keep it off. This receiver serves OTLP/HTTP only. It has no gRPC endpoint.

## Enable the receiver

Generate a separate random token and store it in the secret manager used by the collector and CapScope. For a native process on the same machine, set these variables before starting CapScope.

```sh
export OTEL_INGEST_TOKEN="$(openssl rand -hex 32)"
export OTEL_LISTEN="127.0.0.1:4318"
export OTEL_PATH="/v1"
```

For Docker, bind the receiver to `:4318` inside CapScope and use a private network shared with the collector. To reach it locally from the host, publish only `127.0.0.1:4318:4318`. Terminate TLS at a trusted reverse proxy when crossing machines. Keep tokens out of URLs, logs, source control and public examples.

**Upgrade** · Existing installations with `OTEL_LISTEN` set must configure `OTEL_INGEST_TOKEN` before restarting or unset `OTEL_LISTEN`. CapScope refuses to start an enabled listener with a missing or invalid token. Use 32–256 random bearer-token characters. Dashboard sessions, reverse-proxy identity headers and `ALLOW_NO_AUTH` do not authorize ingestion. The token can submit telemetry for any service. Share it only with trusted exporters. It grants no dashboard access.

## Send a test log

From the same host with the token available, run the following command. An HTTP 200 response and an empty JSON object mean the batch was committed.

```sh
curl --fail-with-body -i http://127.0.0.1:4318/v1/logs \
  -H "Authorization: Bearer $OTEL_INGEST_TOKEN" \
  -H 'Content-Type: application/json' \
  --data-binary '{"resourceLogs":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"demo"}}]},"scopeLogs":[{"logRecords":[{"severityNumber":9,"body":{"stringValue":"hello from OTLP"}}]}]}]}'
```

Search for `hello from OTLP` in the dashboard or query `GET /api/logs?app=demo` with a dashboard session. The service name determines the application. A missing name becomes `unknown_service`. A matching local Docker container is optional.

## Export contract

| Signal | Default POST path | Where to read it with a dashboard session |
| --- | --- | --- |
| Logs | `/v1/logs` | `/api/logs?app=demo` and live tail. The optional `otlp` object holds attributes and trace correlation IDs. |
| Spans | `/v1/traces` | `/api/traces?service=demo` and `/api/traces/{trace_id}`. Viewers see assigned services only. |
| Metrics | `/v1/metrics` | `/api/otlp/metrics?app=demo&name=queue&limit=100`. The response contains a `points` array. |

- Set `Content-Type` to `application/x-protobuf` or `application/json`. Gzip is optional. JSON uses lower camel case, numeric enums and hexadecimal trace and span IDs. See the [OTLP HTTP specification](https://opentelemetry.io/docs/specs/otlp/#otlphttp).
- Changing `OTEL_PATH` replaces `/v1` for all three routes. Use slash-separated letters, digits, underscores and hyphens.
- The receiver accepts up to 2 MiB before and after decompression, 10,000 records per request, an 8 MiB budget for repeated metadata and four concurrent exports. Split oversized batches.
- A successful export returns 200 in the request encoding. Invalid payloads return 400, invalid credentials 401, oversized exports 413 and unsupported formats 415. Retry 429 or 503 after the requested delay. Each request commits atomically. Retries after a lost acknowledgement can duplicate data.
- Span storage keeps IDs, service, host, timestamps, kind, name, status and attributes. Events, links and status descriptions are outside this projection. Metrics preserve each gauge, sum, histogram, exponential histogram or summary point in ProtoJSON, including integer strings. The `ts` field uses nanoseconds. Docker resource charts remain independent.
- Log and span attributes are stringified. Resource, scope and record attributes merge in that order. Redaction is best effort, including common credential keys and recognizable text patterns. Filter sensitive or opaque binary values at the exporter.
- Spans follow log retention and OTLP points follow metrics retention. Both participate in per-app and database size pruning. The migration adds tables and updates `logs_view`. Take a consistent backup before upgrade. To roll back, disable the listener, stop the service and restore the pre-upgrade binary and matching backup.
