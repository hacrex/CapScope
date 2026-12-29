// Package opentelemetry implements the opt-in OTLP/HTTP listener.
package opentelemetry

import (
	"context"
	"crypto/subtle"
	"errors"
	"mime"
	"net/http"
	"strings"

	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"capscope/internal/store"
)

type Receiver struct {
	st      *store.Store
	publish func([]store.LogRow)
	slots   chan struct{}
}

func New(st *store.Store, publish func([]store.LogRow)) *Receiver {
	return &Receiver{st: st, publish: publish, slots: make(chan struct{}, 4)}
}

// Handler accepts only the dedicated write token. Dashboard sessions, trusted
// proxy headers and ALLOW_NO_AUTH never grant telemetry write access.
func (r *Receiver) Handler(prefix, token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+prefix+"/logs", export(r,
		func() *collectorlogs.ExportLogsServiceRequest { return new(collectorlogs.ExportLogsServiceRequest) },
		&collectorlogs.ExportLogsServiceResponse{}, r.logs))
	mux.HandleFunc("POST "+prefix+"/metrics", export(r,
		func() *collectormetrics.ExportMetricsServiceRequest { return new(collectormetrics.ExportMetricsServiceRequest) },
		&collectormetrics.ExportMetricsServiceResponse{}, r.metrics))
	mux.HandleFunc("POST "+prefix+"/traces", export(r,
		func() *collectortrace.ExportTraceServiceRequest { return new(collectortrace.ExportTraceServiceRequest) },
		&collectortrace.ExportTraceServiceResponse{}, r.traces))
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		scheme, value, ok := strings.Cut(req.Header.Get("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" ||
			subtle.ConstantTimeCompare([]byte(token), []byte(value)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			reject(w, responseType(req), http.StatusUnauthorized, codes.Unauthenticated, "ingest token required")
			return
		}
		mux.ServeHTTP(w, req)
	})
}

func responseType(req *http.Request) string {
	if typ, _, err := mime.ParseMediaType(req.Header.Get("Content-Type")); err == nil && typ == binaryType {
		return binaryType
	}
	return jsonType
}

func export[T proto.Message](r *Receiver, newRequest func() T, response proto.Message, save func(context.Context, T) error) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		select {
		case r.slots <- struct{}{}:
			defer func() { <-r.slots }()
		default:
			w.Header().Set("Retry-After", "1")
			reject(w, responseType(req), http.StatusTooManyRequests, codes.ResourceExhausted, "receiver busy")
			return
		}
		msg := newRequest()
		typ, err := decode(req, msg)
		switch {
		case errors.Is(err, errUnsupported):
			reject(w, typ, http.StatusUnsupportedMediaType, codes.InvalidArgument, errUnsupported.Error())
			return
		case errors.Is(err, errTooLarge):
			reject(w, typ, http.StatusRequestEntityTooLarge, codes.ResourceExhausted, errTooLarge.Error())
			return
		case err != nil:
			reject(w, typ, http.StatusBadRequest, codes.InvalidArgument, errInvalid.Error())
			return
		}
		// Never return exporter input or database details in a status message.
		switch err := save(req.Context(), msg); {
		case errors.Is(err, errTooLarge):
			reject(w, typ, http.StatusRequestEntityTooLarge, codes.ResourceExhausted, "export batch too large")
		case errors.Is(err, errInvalid):
			reject(w, typ, http.StatusBadRequest, codes.InvalidArgument, errInvalid.Error())
		case err != nil:
			w.Header().Set("Retry-After", "1")
			reject(w, typ, http.StatusServiceUnavailable, codes.Unavailable, "telemetry storage unavailable")
		default:
			respond(w, typ, http.StatusOK, response)
		}
	}
}
