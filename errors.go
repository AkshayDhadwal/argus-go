package argus

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/trace"
)

// reqKey marks a request's context: whether one of its errors was reported (the 5xx itself is then not reported
// again), and the route set with SetRoute.
type reqKey struct{}

type reqState struct {
	reported atomic.Bool
	route    atomic.Pointer[string]
	// logged is the first message logged at ERROR in this request without an error value (slog.ErrorContext(ctx, "payment
	// gateway timed out")). A 5xx that nothing else explains is reported with it as its cause.
	logged atomic.Pointer[string]
}

func reqOf(ctx context.Context) *reqState {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(reqKey{}).(*reqState)
	return r
}

// CaptureError reports err as an error in Argus, with the request or span of ctx, and attributes of your own
// (key, value pairs: "order.id", 42). Each error is reported once per trace, also when it is logged too.
func CaptureError(ctx context.Context, err error, keyvals ...any) {
	if err == nil {
		return
	}
	report(ctx, otellog.SeverityError, typeName(err), err.Error(), err.Error(), stack(), toAttrs(keyvals))
}

// Recover reports a panic as a crash, sends it, and panics again: defer argus.Recover() at the top of a goroutine.
// A panic that ends the program is reported anyway (the crash monitor); Recover reports it with the goroutine's
// request or span when you pass its context: defer argus.Recover(ctx).
func Recover(ctx ...context.Context) {
	if v := recover(); v != nil {
		c := context.Background()
		if len(ctx) > 0 && ctx[0] != nil {
			c = ctx[0]
		}
		reportPanic(c, v, otellog.SeverityFatal)
		flushErrors()
		panic(v)
	}
}

func reportPanic(ctx context.Context, v any, sev otellog.Severity) {
	typ, msg := "panic", fmt.Sprint(v)
	if err, ok := v.(error); ok {
		typ = typeName(err)
	}
	report(ctx, sev, typ, msg, msg, string(debug.Stack()), nil)
}

// typeName: the error's type without the pointer (*fs.PathError → fs.PathError), looking through fmt.Errorf's
// and errors.Join's wrappers; a plain errors.New or fmt.Errorf error is "error".
func typeName(err error) string {
	for {
		name := strings.TrimPrefix(reflect.TypeOf(err).String(), "*")
		switch name {
		case "fmt.wrapError", "fmt.wrapErrors", "errors.joinError":
			if next := errors.Unwrap(err); next != nil {
				err = next
				continue
			}
			if m, ok := err.(interface{ Unwrap() []error }); ok && len(m.Unwrap()) > 0 {
				err = m.Unwrap()[0]
				continue
			}
			return "error"
		case "errors.errorString":
			return "error"
		}
		return name
	}
}

// stack: this goroutine's stack, without Argus's own frames.
func stack() string {
	lines := strings.Split(string(debug.Stack()), "\n")
	out := lines[:1] // "goroutine N [running]:"
	for i := 1; i+1 < len(lines); i += 2 {
		if strings.HasPrefix(lines[i], "runtime/debug.") || strings.HasPrefix(lines[i], scope+".") {
			continue
		}
		out = append(out, lines[i], lines[i+1])
	}
	return strings.Join(out, "\n")
}

func toAttrs(kv []any) []attribute.KeyValue {
	var out []attribute.KeyValue
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, logValue(fmt.Sprint(kv[i]), kv[i+1]))
	}
	return out
}

func logValue(k string, v any) attribute.KeyValue {
	switch x := v.(type) {
	case string:
		return attribute.String(k, x)
	case int:
		return attribute.Int(k, x)
	case int64:
		return attribute.Int64(k, x)
	case float64:
		return attribute.Float64(k, x)
	case bool:
		return attribute.Bool(k, x)
	}
	return attribute.String(k, fmt.Sprint(v))
}

// Reported errors, so that one logged and returned through a 5xx, or recorded twice, is one error in Argus.
var dedupe = struct {
	sync.Mutex
	seen map[string]time.Time
}{seen: map[string]time.Time{}}

func firstReport(key string) bool {
	dedupe.Lock()
	defer dedupe.Unlock()
	now := time.Now()
	if len(dedupe.seen) >= 10000 {
		for k, t := range dedupe.seen {
			if now.Sub(t) > time.Minute {
				delete(dedupe.seen, k)
			}
		}
		if len(dedupe.seen) >= 10000 {
			dedupe.seen = map[string]time.Time{}
		}
	}
	if _, dup := dedupe.seen[key]; dup {
		return false
	}
	dedupe.seen[key] = now
	return true
}

func report(ctx context.Context, sev otellog.Severity, typ, msg, body, stacktrace string, extra []attribute.KeyValue) {
	s := cur()
	if s == nil || !s.cfg.captureErrors {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	sc := trace.SpanContextFromContext(ctx)
	if sc.IsValid() {
		if !firstReport(sc.TraceID().String() + "|" + typ + "|" + truncate(msg, 200)) {
			return
		}
		if span := trace.SpanFromContext(ctx); span.IsRecording() {
			span.AddEvent("exception", trace.WithAttributes(exceptionAttrs(typ, msg)...))
		}
	}
	if r := reqOf(ctx); r != nil {
		r.reported.Store(true)
	}
	var rec otellog.Record
	rec.SetTimestamp(time.Now())
	rec.SetSeverity(sev)
	rec.SetSeverityText(map[bool]string{true: "FATAL", false: "ERROR"}[sev >= otellog.SeverityFatal])
	rec.SetBody(attribute.StringValue(body))
	rec.AddAttributes(attribute.String("exception.type", typ), attribute.String("exception.message", msg),
		attribute.String("exception.stacktrace", stacktrace))
	rec.AddAttributes(extra...)
	s.errs.Emit(ctx, rec)
}

func flushErrors() {
	if s := cur(); s != nil {
		ctx, cancel := context.WithTimeout(context.Background(), exportTimeout)
		defer cancel()
		_ = s.ep.ForceFlush(ctx)
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
