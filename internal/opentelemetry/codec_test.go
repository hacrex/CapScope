package opentelemetry

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

func compressed(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	if _, err := z.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func request(path, typ, encoding string, data []byte) *http.Request {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, path, bytes.NewReader(data))
	req.Header.Set("Content-Type", typ)
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	return req
}

func TestOTLPJSON(t *testing.T) {
	raw := []byte(`{"resourceSpans":[{"scopeSpans":[{"spans":[{
	    "traceId" : "000102030405060708090A0B0C0D0E0F",
	    "parentSpanId":"0000000000000001","spanId":"0000000000000002",
	    "kind":2,"startTimeUnixNano":1700000000123456789,
	    "attributes":[{"key":"payload","value":{"bytesValue":"AQI="}}],
	    "extension":{"spanId":"ignored"}
	}]}]}]}`)
	var msg collectortrace.ExportTraceServiceRequest
	typ, err := decode(request("/", jsonType+"; charset=utf-8", "gzip", compressed(t, raw)), &msg)
	if err != nil || typ != jsonType {
		t.Fatalf("type=%s error=%v", typ, err)
	}
	sp := msg.ResourceSpans[0].ScopeSpans[0].Spans[0]
	if hex.EncodeToString(sp.TraceId) != "000102030405060708090a0b0c0d0e0f" ||
		hex.EncodeToString(sp.ParentSpanId) != "0000000000000001" ||
		hex.EncodeToString(sp.SpanId) != "0000000000000002" ||
		sp.StartTimeUnixNano != 1700000000123456789 ||
		!bytes.Equal(sp.Attributes[0].Value.GetBytesValue(), []byte{1, 2}) {
		t.Fatal(sp)
	}
	data, err := proto.Marshal(&msg)
	if err != nil {
		t.Fatal(err)
	}
	var got collectortrace.ExportTraceServiceRequest
	if _, err := decode(request("/", binaryType, "", data), &got); err != nil || !proto.Equal(&msg, &got) {
		t.Fatalf("protobuf round trip: %v, %v", err, &got)
	}
}

func TestDecodeRejectsMalformedRequests(t *testing.T) {
	for _, raw := range []string{"", "null", "[]", "{}{}", `{"resource_logs":[]}`, `{"resourceMetrics":[]}`,
		`{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"traceId":"aa"}]}]}]}`,
		`{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"spanId":"bad-hex"}]}]}]}`,
		`{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"severityNumber":"SEVERITY_NUMBER_INFO"}]}]}]}`,
		`{"resourceLogs":[],"resourceLogs":[]}`} {
		if _, err := decode(request("/", jsonType, "", []byte(raw)), &collectorlogs.ExportLogsServiceRequest{}); err == nil {
			t.Errorf("accepted invalid JSON %q", raw)
		}
	}
	for _, tc := range []struct {
		typ, encoding string
		data          []byte
		want          error
	}{
		{"text/plain", "", nil, errUnsupported},
		{jsonType, "br", nil, errUnsupported},
		{jsonType, "gzip", []byte("invalid"), errInvalid},
		{jsonType, "gzip", compressed(t, make([]byte, maxBody+1)), errTooLarge},
		{binaryType, "", make([]byte, maxBody+1), errTooLarge},
	} {
		req := request("/", tc.typ, tc.encoding, tc.data)
		req.ContentLength = -1 // exercise the streaming limit
		if _, err := decode(req, &collectorlogs.ExportLogsServiceRequest{}); !errors.Is(err, tc.want) {
			t.Errorf("got %v, want %v", err, tc.want)
		}
	}
}

func TestStatusEncoding(t *testing.T) {
	w := httptest.NewRecorder()
	reject(w, jsonType, http.StatusBadRequest, codes.InvalidArgument, "bad request")
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "bad request") {
		t.Fatal(w.Body.String())
	}
}
