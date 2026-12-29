package opentelemetry

import (
	"context"
	"math"

	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	otlpmetrics "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"capscope/internal/logproc"
	"capscope/internal/store"
)

type point interface {
	proto.Message
	GetTimeUnixNano() uint64
	GetAttributes() []*commonv1.KeyValue
}

type metricBatch struct {
	budget
	points []store.OTLPMetric
}

func addPoints[T point](batch *metricBatch, src source, series store.OTLPMetric, points []T) error {
	for _, p := range points {
		if err := batch.add(src.size + len(series.Name) + len(series.Unit)); err != nil {
			return err
		}
		if p.GetTimeUnixNano() > math.MaxInt64 {
			return errInvalid
		}
		if n, ok := any(p).(*otlpmetrics.NumberDataPoint); ok && n.Value == nil && n.Flags&1 == 0 {
			return errInvalid
		}
		scrubAttrs(p.GetAttributes())
		if e, ok := any(p).(interface{ GetExemplars() []*otlpmetrics.Exemplar }); ok {
			for _, ex := range e.GetExemplars() {
				scrubAttrs(ex.FilteredAttributes)
			}
		}
		data, err := protojson.Marshal(p)
		if err != nil {
			return errInvalid
		}
		series.TS = timestamp(p.GetTimeUnixNano())
		series.Point = data
		batch.points = append(batch.points, series)
	}
	return nil
}

func (b *metricBatch) addMetric(src source, m *otlpmetrics.Metric) error {
	if m.Name == "" {
		return errInvalid
	}
	series := store.OTLPMetric{
		App: src.app, HostID: src.host, Attributes: src.attrs,
		Name: logproc.Redact(m.Name), Unit: logproc.Redact(m.Unit),
	}
	switch d := m.Data.(type) {
	case *otlpmetrics.Metric_Gauge:
		series.Kind = "gauge"
		return addPoints(b, src, series, d.Gauge.DataPoints)
	case *otlpmetrics.Metric_Sum:
		series.Kind = "sum"
		series.Temporality = int32(d.Sum.AggregationTemporality)
		series.Monotonic = d.Sum.IsMonotonic
		return addPoints(b, src, series, d.Sum.DataPoints)
	case *otlpmetrics.Metric_Histogram:
		series.Kind = "histogram"
		series.Temporality = int32(d.Histogram.AggregationTemporality)
		return addPoints(b, src, series, d.Histogram.DataPoints)
	case *otlpmetrics.Metric_ExponentialHistogram:
		series.Kind = "exponential_histogram"
		series.Temporality = int32(d.ExponentialHistogram.AggregationTemporality)
		return addPoints(b, src, series, d.ExponentialHistogram.DataPoints)
	case *otlpmetrics.Metric_Summary:
		series.Kind = "summary"
		return addPoints(b, src, series, d.Summary.DataPoints)
	default:
		return errInvalid
	}
}

func (r *Receiver) metrics(ctx context.Context, req *collectormetrics.ExportMetricsServiceRequest) error {
	var batch metricBatch
	for _, group := range req.ResourceMetrics {
		res := attributes(group.Resource.GetAttributes())
		for _, scope := range group.ScopeMetrics {
			if len(scope.Metrics) == 0 {
				continue
			}
			src := newSource(res, scope.Scope)
			for _, metric := range scope.Metrics {
				if err := batch.addMetric(src, metric); err != nil {
					return err
				}
			}
		}
	}
	return r.st.InsertOTLPMetrics(ctx, batch.points)
}
