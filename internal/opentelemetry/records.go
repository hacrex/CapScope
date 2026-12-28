package opentelemetry

import (
	"bytes"
	"context"
	"encoding/hex"
	"math"
	"regexp"
	"strconv"
	"time"

	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	otlplogs "go.opentelemetry.io/proto/otlp/logs/v1"
	otlptrace "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"capscope/internal/logproc"
	"capscope/internal/store"
)

// Bound fan-out when many records inherit a large resource or scope.
type budget struct {
	count int
	size  int
}

func (b *budget) add(size int) error {
	b.count++
	b.size += size
	if b.count > 10000 || b.size > 8<<20 {
		return errTooLarge
	}
	return nil
}

var secretField = regexp.MustCompile(`(?i)(pass(word|wd)?|secret|token|api[_.-]?key|access[_.-]?key|authorization|cookie|private[_.-]?key|credential)`)

func scrubAttrs(kvs []*commonv1.KeyValue) {
	for _, kv := range kvs {
		kv.Key = logproc.Redact(kv.Key)
		if secretField.MatchString(kv.Key) {
			kv.Value = &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: "[REDACTED]"}}
			continue
		}
		scrubValue(kv.Value)
	}
}

func scrubValue(v *commonv1.AnyValue) {
	if v == nil {
		return
	}
	switch x := v.Value.(type) {
	case *commonv1.AnyValue_StringValue:
		x.StringValue = logproc.Redact(x.StringValue)
	case *commonv1.AnyValue_ArrayValue:
		for _, item := range x.ArrayValue.Values {
			scrubValue(item)
		}
	case *commonv1.AnyValue_KvlistValue:
		scrubAttrs(x.KvlistValue.Values)
	}
}

func attrValue(v *commonv1.AnyValue) string {
	if v == nil {
		return ""
	}
	switch x := v.Value.(type) {
	case *commonv1.AnyValue_StringValue:
		return x.StringValue
	case *commonv1.AnyValue_BoolValue:
		return strconv.FormatBool(x.BoolValue)
	case *commonv1.AnyValue_IntValue:
		return strconv.FormatInt(x.IntValue, 10)
	case *commonv1.AnyValue_DoubleValue:
		return strconv.FormatFloat(x.DoubleValue, 'g', -1, 64)
	default:
		data, _ := protojson.Marshal(v)
		return string(data)
	}
}

func attributes(kvs []*commonv1.KeyValue) map[string]string {
	scrubAttrs(kvs)
	attrs := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		attrs[kv.Key] = attrValue(kv.Value)
	}
	return attrs
}

type source struct {
	app, host, container, id string
	attrs                    map[string]string
	size                     int
}

func newSource(res map[string]string, scope *commonv1.InstrumentationScope) source {
	s := source{app: res["service.name"], host: res["host.id"], container: res["container.name"], id: res["container.id"]}
	if s.app == "" {
		s.app = "unknown_service"
	}
	s.attrs = mergeAttrs(res, attributes(scope.GetAttributes()))
	if scope.GetName() != "" {
		s.attrs["otel.scope.name"] = logproc.Redact(scope.GetName())
	}
	if scope.GetVersion() != "" {
		s.attrs["otel.scope.version"] = logproc.Redact(scope.GetVersion())
	}
	s.size = len(s.app) + len(s.host) + len(s.container) + len(s.id)
	for k, v := range s.attrs {
		s.size += len(k) + len(v) + 32
	}
	return s
}

func validID(id []byte, n int) bool {
	return len(id) == n && len(bytes.Trim(id, "\x00")) != 0
}

func timestamp(ns uint64) int64 {
	if ns == 0 {
		return time.Now().UnixNano()
	}
	return int64(ns)
}

func (r *Receiver) logs(ctx context.Context, req *collectorlogs.ExportLogsServiceRequest) error {
	var batch budget
	var rows []store.LogRow
	for _, group := range req.ResourceLogs {
		res := attributes(group.Resource.GetAttributes())
		for _, scope := range group.ScopeLogs {
			if len(scope.LogRecords) == 0 {
				continue
			}
			src := newSource(res, scope.Scope)
			for _, record := range scope.LogRecords {
				if err := batch.add(src.size); err != nil {
					return err
				}
				ns := record.TimeUnixNano
				if ns == 0 {
					ns = record.ObservedTimeUnixNano
				}
				if ns > math.MaxInt64 || (len(record.TraceId) > 0 && !validID(record.TraceId, 16)) ||
					(len(record.SpanId) > 0 && !validID(record.SpanId, 8)) {
					return errInvalid
				}
				ts := timestamp(ns)
				scrubValue(record.Body)
				level := severityNumberToLevel(record.SeverityNumber)
				if record.SeverityNumber == 0 {
					level = logproc.Level(record.SeverityText)
				}
				rows = append(rows, store.LogRow{
					TS: ts, TSMs: ts / 1_000_000, App: src.app, HostID: src.host,
					Container: src.container, ContainerID: src.id, Stream: "o",
					Level: level, Line: attrValue(record.Body),
					OTLP: &store.LogContext{
						TraceID: hex.EncodeToString(record.TraceId), SpanID: hex.EncodeToString(record.SpanId),
						Attributes: mergeAttrs(src.attrs, attributes(record.Attributes)),
					},
				})
			}
		}
	}
	if err := r.st.InsertLogsContext(ctx, rows); err != nil {
		return err
	}
	if len(rows) > 0 && r.publish != nil {
		r.publish(rows)
	}
	return nil
}

func (r *Receiver) traces(ctx context.Context, req *collectortrace.ExportTraceServiceRequest) error {
	var batch budget
	var spans []store.Span
	for _, group := range req.ResourceSpans {
		res := attributes(group.Resource.GetAttributes())
		for _, scope := range group.ScopeSpans {
			if len(scope.Spans) == 0 {
				continue
			}
			src := newSource(res, scope.Scope)
			for _, sp := range scope.Spans {
				if err := batch.add(src.size); err != nil {
					return err
				}
				if !validID(sp.TraceId, 16) || !validID(sp.SpanId, 8) ||
					(len(sp.ParentSpanId) > 0 && !validID(sp.ParentSpanId, 8)) ||
					sp.StartTimeUnixNano > math.MaxInt64 || sp.EndTimeUnixNano > math.MaxInt64 ||
					(sp.EndTimeUnixNano > 0 && sp.EndTimeUnixNano < sp.StartTimeUnixNano) {
					return errInvalid
				}
				spans = append(spans, store.Span{
					Service: src.app, HostID: src.host, Name: logproc.Redact(sp.Name),
					TraceID: hex.EncodeToString(sp.TraceId), SpanID: hex.EncodeToString(sp.SpanId),
					ParentSpanID: hex.EncodeToString(sp.ParentSpanId),
					Kind:         spanKind(sp.Kind), Status: spanStatus(sp),
					StartTs: timestamp(sp.StartTimeUnixNano), EndTs: int64(sp.EndTimeUnixNano),
					Attributes: mergeAttrs(src.attrs, attributes(sp.Attributes)),
				})
			}
		}
	}
	return r.st.InsertSpans(ctx, spans)
}

func spanKind(k otlptrace.Span_SpanKind) string {
	switch k {
	case otlptrace.Span_SPAN_KIND_SERVER:
		return "server"
	case otlptrace.Span_SPAN_KIND_CLIENT:
		return "client"
	case otlptrace.Span_SPAN_KIND_PRODUCER:
		return "producer"
	case otlptrace.Span_SPAN_KIND_CONSUMER:
		return "consumer"
	case otlptrace.Span_SPAN_KIND_INTERNAL:
		return "internal"
	}
	return ""
}

func spanStatus(sp *otlptrace.Span) string {
	if sp.Status == nil || sp.Status.Code == otlptrace.Status_STATUS_CODE_UNSET {
		return "unset"
	}
	if sp.Status.Code == otlptrace.Status_STATUS_CODE_OK {
		return "ok"
	}
	return "error"
}

func severityNumberToLevel(sn otlplogs.SeverityNumber) string {
	switch {
	case sn >= otlplogs.SeverityNumber_SEVERITY_NUMBER_ERROR:
		return "error"
	case sn >= otlplogs.SeverityNumber_SEVERITY_NUMBER_WARN:
		return "warn"
	case sn >= otlplogs.SeverityNumber_SEVERITY_NUMBER_INFO:
		return "info"
	case sn >= otlplogs.SeverityNumber_SEVERITY_NUMBER_DEBUG:
		return "debug"
	default:
		return ""
	}
}

func mergeAttrs(maps ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}
