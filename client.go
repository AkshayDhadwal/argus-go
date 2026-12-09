package argus

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// Transport records the calls made through rt (nil: http.DefaultTransport) as spans of the caller's request, and
// passes the trace on in traceparent. Start sets it on http.DefaultClient, so http.Get and http.DefaultClient are
// recorded (http.DefaultTransport itself is left as it is: code asserts it is an *http.Transport); give your clients
// one: &http.Client{Transport: argus.Transport(nil)}. Pass the request's context (http.NewRequestWithContext) to link the call.
func Transport(rt http.RoundTripper) http.RoundTripper {
	if rt == nil {
		rt = http.DefaultTransport
	}
	if _, ok := rt.(*transport); ok {
		return rt
	}
	return &transport{next: rt}
}

type transport struct{ next http.RoundTripper }

func (t *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	s := cur()
	if s == nil || !trace.SpanContextFromContext(r.Context()).IsValid() {
		// No request around it: not a dependency call worth a trace of its own (pollers, SDKs at startup).
		return t.next.RoundTrip(r)
	}
	method := r.Method
	if !methods[method] {
		method = "_OTHER"
	}
	host := r.URL.Hostname()
	port := r.URL.Port()
	if port == "" {
		port = map[string]string{"https": "443"}[r.URL.Scheme]
		if port == "" {
			port = "80"
		}
	}
	u := *r.URL
	u.User, u.RawQuery, u.Fragment = nil, "", ""
	start := time.Now()
	ctx, span := s.tracer.Start(r.Context(), method, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(
		attribute.String("http.request.method", method),
		attribute.String("server.address", host),
		attribute.String("server.port", port),
		attribute.String("url.full", u.String()),
	))
	r2 := r.Clone(ctx)
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(r2.Header))
	res, err := t.next.RoundTrip(r2)
	attrs := []attribute.KeyValue{attribute.String("http.request.method", method), attribute.String("server.address", host)}
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		span.SetAttributes(attribute.String("error.type", typeName(err)))
		attrs = append(attrs, attribute.String("error.type", typeName(err)))
	} else {
		span.SetAttributes(attribute.Int("http.response.status_code", res.StatusCode))
		attrs = append(attrs, attribute.Int("http.response.status_code", res.StatusCode))
		if res.StatusCode >= 500 {
			span.SetStatus(codes.Error, "")
			span.SetAttributes(attribute.String("error.type", strconv.Itoa(res.StatusCode)))
		}
	}
	span.End()
	s.cliDur.Record(context.Background(), time.Since(start).Seconds(), metric.WithAttributes(attrs...))
	return res, err
}

// instrumentDefaults: http.DefaultClient, and the log package's output (log.Print and slog's default handler).
func instrumentDefaults(s *state) {
	if http.DefaultClient.Transport == nil {
		http.DefaultClient.Transport = Transport(nil)
	}
	if s.cfg.captureLogs {
		captureDefaultLogging()
	}
}
