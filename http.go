package argus

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// healthPaths are counted, not traced.
var healthPaths = map[string]bool{"/health": true, "/healthz": true, "/readyz": true, "/livez": true, "/ping": true,
	"/health/live": true, "/health/ready": true, "/-/healthy": true, "/-/ready": true}

// Handler records each request h serves: a trace (continuing an incoming traceparent), the request metrics by
// route, and its error when it ends with a 5xx. Wrap your router with it: http.ListenAndServe(":8080",
// argus.Handler(mux)). Routes come from http.ServeMux's patterns ("GET /orders/{id}"); with another router, call
// SetRoute in the handler (the gin integration, argusgin, does). A panic is reported, then goes on to net/http as
// before. Without Start, h is returned as it is.
func Handler(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, w2, r2 := BeginRequest(w, r)
		if req == nil {
			h.ServeHTTP(w, r)
			return
		}
		defer func() {
			if v := recover(); v != nil {
				if v != http.ErrAbortHandler {
					req.Panic(v)
				}
				req.End(routeOf(r2), nil)
				panic(v)
			}
		}()
		h.ServeHTTP(w2, r2)
		req.End(routeOf(r2), nil)
	})
}

// SetRoute names the request of ctx by its route template ("/orders/{id}"), for routers whose route Argus can't
// read. Unknown routes are counted without one: paths are never used, so the series stay bounded.
func SetRoute(ctx context.Context, route string) {
	if r := reqOf(ctx); r != nil {
		r.route.Store(&route)
	}
}

func routeOf(r *http.Request) string {
	if rs := reqOf(r.Context()); rs != nil {
		if p := rs.route.Load(); p != nil {
			return *p
		}
	}
	p := r.Pattern // "GET example.com/orders/{id}" → "/orders/{id}"
	if i := strings.IndexByte(p, ' '); i >= 0 {
		p = p[i+1:]
	}
	if i := strings.IndexByte(p, '/'); i > 0 {
		p = p[i:]
	}
	return p
}

// Request is one request in progress, for router integrations (argusgin); apps use Handler.
type Request struct {
	s      *state
	start  time.Time
	span   trace.Span
	ctx    context.Context
	method string
	rw     *recorder
	state  *reqState
	traced bool
}

var methods = map[string]bool{"GET": true, "HEAD": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true,
	"OPTIONS": true, "CONNECT": true, "TRACE": true}

// BeginRequest starts recording r; End finishes it. It returns nil (and w and r unchanged) when Argus isn't
// running.
func BeginRequest(w http.ResponseWriter, r *http.Request) (*Request, http.ResponseWriter, *http.Request) {
	s := cur()
	if s == nil {
		return nil, w, r
	}
	q := &Request{s: s, start: time.Now(), method: r.Method, state: &reqState{}}
	if !methods[q.method] {
		q.method = "_OTHER"
	}
	ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	ctx = context.WithValue(ctx, reqKey{}, q.state)
	if !healthPaths[r.URL.Path] {
		q.traced = true
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		ctx, q.span = s.tracer.Start(ctx, q.method, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(
			attribute.String("http.request.method", q.method),
			attribute.String("url.path", r.URL.Path),
			attribute.String("url.scheme", scheme),
			attribute.String("network.protocol.version", strings.TrimPrefix(r.Proto, "HTTP/")),
			attribute.String("user_agent.original", r.UserAgent()),
			attribute.String("client.address", clientAddr(r)),
		))
	}
	q.ctx = ctx
	q.rw = &recorder{ResponseWriter: w}
	return q, q.rw, r.WithContext(ctx)
}

func clientAddr(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// Context is the request's context, with its span.
func (q *Request) Context() context.Context { return q.ctx }

// Status is the status code written so far (200 if none).
func (q *Request) Status() int {
	if q.rw.status == 0 {
		return http.StatusOK
	}
	return q.rw.status
}

// SetStatus sets the response status, for routers that write through their own writer (gin).
func (q *Request) SetStatus(code int) { q.rw.status = code }

// Panic reports a panic that ended the request (it answers 500).
func (q *Request) Panic(v any) {
	reportPanic(q.ctx, v, otellog.SeverityError)
	if q.rw.status == 0 {
		q.rw.status = http.StatusInternalServerError
	}
}

// End finishes the request: route is its template ("" if unknown); err, if not nil, is the error that ended it.
// A 5xx with no error reported during the request is reported with, in this order: the message the request logged at
// ERROR; the plain-text message of an http.Error (Content-Type text/plain); else just "HTTP 500". A JSON, HTML or any
// other response body is never stored: it holds the customer's data (names, emails, addresses).
func (q *Request) End(route string, err error) {
	status := q.Status()
	if status >= 500 && !q.state.reported.Load() {
		if err != nil {
			CaptureError(q.ctx, err)
		} else {
			msg := ""
			if l := q.state.logged.Load(); l != nil && *l != "" {
				msg = *l
			} else if isPlainText(q.rw.Header().Get("Content-Type")) {
				msg = truncate(strings.TrimSpace(firstLine(q.rw.body.String())), 300)
			}
			if msg == "" {
				msg = http.StatusText(status)
			}
			report(q.ctx, otellog.SeverityError, "HTTP "+strconv.Itoa(status), msg, msg, "", nil)
		}
	}
	attrs := []attribute.KeyValue{attribute.String("http.request.method", q.method), attribute.Int("http.response.status_code", status)}
	if route != "" {
		attrs = append(attrs, attribute.String("http.route", route))
	}
	if q.traced {
		name := q.method
		if route != "" {
			name += " " + route
		}
		q.span.SetName(name)
		q.span.SetAttributes(attrs[1:]...)
		if status >= 500 {
			q.span.SetStatus(codes.Error, "")
			q.span.SetAttributes(attribute.String("error.type", strconv.Itoa(status)))
		}
		q.span.End()
	}
	q.s.reqDur.Record(context.Background(), time.Since(q.start).Seconds(), metric.WithAttributes(attrs...))
}

// isPlainText: the response says it is text/plain (what http.Error sets), so its body is a message written for people,
// not data. An empty Content-Type is not trusted: Go would sniff it, and what it holds is unknown.
func isPlainText(contentType string) bool {
	mt, _, _ := strings.Cut(contentType, ";")
	return strings.EqualFold(strings.TrimSpace(mt), "text/plain")
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// recorder notes the status, and the first bytes of a 5xx response (its error text). It passes Flush, Hijack and
// the rest through http.ResponseController (Unwrap).
type recorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (w *recorder) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *recorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.status >= 500 && w.body.Len() < 512 {
		w.body.Write(b[:min(len(b), 512-w.body.Len())])
	}
	return w.ResponseWriter.Write(b)
}

func (w *recorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *recorder) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *recorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if w.status == 0 {
		w.status = http.StatusSwitchingProtocols
	}
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *recorder) ReadFrom(r io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok && w.status < 500 {
		return rf.ReadFrom(r)
	}
	return io.Copy(struct{ io.Writer }{w}, r)
}

func exceptionAttrs(typ, msg string) []attribute.KeyValue {
	return []attribute.KeyValue{attribute.String("exception.type", typ), attribute.String("exception.message", msg)}
}
