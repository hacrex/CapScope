package opentelemetry

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"capscope/internal/store"
)

const (
	testToken = "test-only-token-for-otlp-export-tests"
	traceID   = "000102030405060708090a0b0c0d0e0f"
	spanID    = "0001020304050607"
	identity  = `"resource":{"attributes":[
		{"key":"service.name","value":{"stringValue":"cart"}},
		{"key":"host.id","value":{"stringValue":"edge"}},
		{"key":"client.secret","value":{"stringValue":"hide-me"}}]}`
	logJSON = `{"resourceLogs":[{` + identity + `,"scopeLogs":[{
		"scope":{"name":"worker"},"logRecords":[{
			"observedTimeUnixNano":"1700000000123456789","severityText":"ERROR",
			"body":{"stringValue":"checkout password=hide-me"},
			"attributes":[{"key":"attempt","value":{"intValue":"3"}}],
			"traceId":"` + traceID + `","spanId":"` + spanID + `"
		}]}]}]}`
	traceJSON = `{"resourceSpans":[{` + identity + `,"scopeSpans":[{"spans":[{
		"name":"checkout","traceId":"` + traceID + `","spanId":"` + spanID + `",
		"parentSpanId":"0000000000000001","kind":2,"status":{"code":2},
		"startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000000020000000"
	}]}]}]}`
	metricJSON = `{"resourceMetrics":[{` + identity + `,"scopeMetrics":[{"metrics":[
		{"name":"queue","unit":"items","gauge":{"dataPoints":[
			{"timeUnixNano":"100","asInt":"9007199254740993","attributes":[{"key":"api.key","value":{"stringValue":"hide-me"}}]},
			{"timeUnixNano":"200","asDouble":3.25}]}},
		{"name":"count","sum":{"isMonotonic":true,"aggregationTemporality":2,"dataPoints":[{"asInt":"7"}]}},
		{"name":"latency","histogram":{"dataPoints":[{"count":"2","sum":6,"bucketCounts":["1","1"],"explicitBounds":[3]}]}},
		{"name":"duration","exponentialHistogram":{"dataPoints":[{"count":"1","zeroCount":"1"}]}},
		{"name":"summary","summary":{"dataPoints":[{"count":"4","sum":4}]}}
	]}]}]}`
)

func post(h http.Handler, path, typ, encoding string, body []byte) *httptest.ResponseRecorder {
	req := request(path, typ, encoding, body)
	req.Header.Set("Authorization", "Bearer "+testToken)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// Encode independent wire fixtures with standard ProtoJSON bytes notation.
func binaryFixture(t *testing.T, msg proto.Message, raw string) []byte {
	t.Helper()
	raw = strings.NewReplacer(`"`+traceID+`"`, `"AAECAwQFBgcICQoLDA0ODw=="`,
		`"`+spanID+`"`, `"AAECAwQFBgc="`, `"0000000000000001"`, `"AAAAAAAAAAE="`).Replace(raw)
	if err := protojson.Unmarshal([]byte(raw), msg); err != nil {
		t.Fatal(err)
	}
	b, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestExportsSurviveReopen(t *testing.T) {
	for _, typ := range []string{jsonType, binaryType} {
		for _, enc := range []string{"", "gzip"} {
			t.Run(typ+"/"+enc, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "test.db")
				st, err := store.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if st != nil {
						_ = st.Close()
					}
				}()
				var live []store.LogRow
				h := New(st, func(rows []store.LogRow) { live = append(live, rows...) }).Handler("/custom", testToken)
				for _, tc := range []struct {
					signal, raw string
					msg, reply  proto.Message
				}{
					{"logs", logJSON, &collectorlogs.ExportLogsServiceRequest{}, &collectorlogs.ExportLogsServiceResponse{}},
					{"metrics", metricJSON, &collectormetrics.ExportMetricsServiceRequest{}, &collectormetrics.ExportMetricsServiceResponse{}},
					{"traces", traceJSON, &collectortrace.ExportTraceServiceRequest{}, &collectortrace.ExportTraceServiceResponse{}},
				} {
					data := []byte(tc.raw)
					if typ == binaryType {
						data = binaryFixture(t, tc.msg, tc.raw)
					}
					if enc == "gzip" {
						data = compressed(t, data)
					}
					w := post(h, "/custom/"+tc.signal, typ, enc, data)
					if w.Code != http.StatusOK || w.Header().Get("Content-Type") != typ {
						t.Fatalf("%s: %d %s", tc.signal, w.Code, w.Body.String())
					}
					if typ == binaryType {
						err = proto.Unmarshal(w.Body.Bytes(), tc.reply)
					} else {
						err = protojson.Unmarshal(w.Body.Bytes(), tc.reply)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				if err := st.Close(); err != nil {
					t.Fatal(err)
				}
				st, err = store.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				logs, err := st.QueryLogs(t.Context(), store.LogQuery{App: "cart", Q: "checkout"})
				if err != nil || len(logs) != 1 || len(live) != 1 || live[0].ID == 0 || logs[0].ID != live[0].ID {
					t.Fatalf("persisted=%+v published=%+v err=%v", logs, live, err)
				}
				log := logs[0]
				if log.Level != "error" || log.TS != 1700000000123456789 || log.HostID != "edge" ||
					log.OTLP == nil || log.OTLP.TraceID != traceID || log.OTLP.SpanID != spanID ||
					log.OTLP.Attributes["attempt"] != "3" || log.OTLP.Attributes["otel.scope.name"] != "worker" {
					t.Fatalf("unexpected log: %+v", log)
				}
				spans, err := st.QuerySpansByService(t.Context(), "", 10)
				if err != nil || len(spans) != 1 || spans[0].Service != "cart" || spans[0].TraceID != traceID ||
					spans[0].SpanID != spanID || spans[0].ParentSpanID != "0000000000000001" ||
					spans[0].Status != "error" || spans[0].SpanDurationMs() != 20 {
					t.Fatalf("spans=%+v err=%v", spans, err)
				}
				points, err := st.QueryOTLPMetrics(t.Context(), "cart", "", 10)
				if err != nil || len(points) != 6 || points[4].Unit != "items" ||
					!strings.Contains(string(points[4].Point), "3.25") || !strings.Contains(string(points[5].Point), "9007199254740993") {
					t.Fatalf("points=%+v err=%v", points, err)
				}
				data, err := json.Marshal([]any{logs, live, spans, points})
				if err != nil || strings.Contains(string(data), "hide-me") || !strings.Contains(string(data), "bucketCounts") {
					t.Fatalf("redaction or histogram failure: %s, %v", data, err)
				}
				docker, err := st.QuerySQL(t.Context(), "SELECT * FROM metrics", 1)
				if err != nil || len(docker.Rows) != 0 {
					t.Fatalf("OTLP wrote Docker samples: %+v, %v", docker, err)
				}
			})
		}
	}
}

func TestExportFailures(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	r := New(st, func([]store.LogRow) { t.Error("published failed export") })
	h := r.Handler("/v1", testToken)
	req := request("/v1/logs", jsonType, "", []byte(logJSON))
	req.Header.Set("Remote-User", "admin")
	req.Header.Set("Authorization", "Bearer wrong")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatal("unauthorized request accepted")
	}
	for _, tc := range []struct {
		path, typ, body string
		want            int
	}{
		{"/v1/logs", "text/plain", logJSON, 415},
		{"/v1/logs", jsonType, "bad", 400},
		{"/v1/logs", binaryType, "\xff", 400},
		{"/v1/logs", jsonType, strings.Repeat("x", maxBody+1), 413},
		{"/v1/traces", jsonType, strings.ReplaceAll(traceJSON, traceID, strings.Repeat("0", 32)), 400},
		{"/v1/metrics", jsonType, strings.ReplaceAll(metricJSON, `"asDouble":3.25`, `"flags":0`), 400},
		{"/custom/logs", jsonType, logJSON, 404},
	} {
		if got := post(h, tc.path, tc.typ, "", []byte(tc.body)); got.Code != tc.want {
			t.Errorf("%s: HTTP %d, wanted %d", tc.path, got.Code, tc.want)
		}
	}
	for range cap(r.slots) {
		r.slots <- struct{}{}
	}
	if got := post(h, "/v1/logs", jsonType, "", []byte(logJSON)); got.Code != 429 || got.Header().Get("Retry-After") == "" {
		t.Errorf("overload: %d", got.Code)
	}
	<-r.slots
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	for path, raw := range map[string]string{"logs": logJSON, "traces": traceJSON, "metrics": metricJSON} {
		got := post(h, "/v1/"+path, jsonType, "", []byte(raw))
		var failure status.Status
		if got.Code != 503 || protojson.Unmarshal(got.Body.Bytes(), &failure) != nil || failure.Code != int32(codes.Unavailable) ||
			strings.Contains(got.Body.String(), "hide-me") {
			t.Errorf("%s storage failure: HTTP %d %s", path, got.Code, got.Body.String())
		}
	}
}
