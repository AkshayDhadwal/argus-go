package argus

import (
	"context"
	"fmt"
	"io"
	"log"
	"log/slog"
	"regexp"
	"runtime"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
)

// SlogHandler sends the records of h to Argus as well, linked to the request of the context they are logged with
// (slog.InfoContext(ctx, …)); a record at ERROR with an error attribute is reported as that error. Records at
// ARGUS_LOG_LEVEL (info) and above are sent; h still writes everything it did before. Use it where you set your
// own handler: slog.SetDefault(slog.New(argus.SlogHandler(slog.NewJSONHandler(os.Stdout, nil)))). The log
// package and slog's default handler are captured without it.
func SlogHandler(h slog.Handler) slog.Handler {
	if h == nil {
		h = slog.Default().Handler()
	}
	if sh, ok := h.(*slogHandler); ok {
		return sh
	}
	return &slogHandler{next: h}
}

type slogHandler struct {
	next   slog.Handler
	attrs  []slog.Attr // from WithAttrs, keys with their group prefix
	prefix string      // from WithGroup
}

func (h *slogHandler) Enabled(ctx context.Context, l slog.Level) bool {
	if h.next.Enabled(ctx, l) {
		return true
	}
	s := cur()
	return s != nil && (s.cfg.captureLogs && int(l) >= s.cfg.logLevel || s.cfg.captureErrors && l >= slog.LevelError)
}

func (h *slogHandler) Handle(ctx context.Context, r slog.Record) error {
	var err error
	if h.next.Enabled(ctx, r.Level) {
		err = h.next.Handle(ctx, r)
	}
	s := cur()
	if s == nil {
		return err
	}
	if r.PC == 0 && fatalCaller() { // log.Fatal through slog's default: os.Exit follows
		report(ctx, otellog.SeverityFatal, "log.Fatal", r.Message, r.Message, stack(), nil)
		Stop(context.Background())
		return err
	}
	var kvs []attribute.KeyValue
	var logged error
	add := func(a slog.Attr) bool {
		a.Value = a.Value.Resolve()
		if e, ok := a.Value.Any().(error); ok && logged == nil {
			logged = e
			return true
		}
		kvs = appendAttr(kvs, h.prefix, a)
		return true
	}
	for _, a := range h.attrs {
		kvs = appendAttr(kvs, "", a)
	}
	r.Attrs(add)
	if logged != nil && r.Level >= slog.LevelError {
		if s.cfg.captureErrors {
			report(ctx, otellog.SeverityError, typeName(logged), logged.Error(), r.Message, stack(), kvs)
		}
		return err
	}
	if logged != nil {
		kvs = append(kvs, attribute.String("error", logged.Error()))
	}
	if r.Level >= slog.LevelError && logged == nil && s.cfg.captureErrors {
		if st := reqOf(ctx); st != nil {
			m := truncate(strings.TrimSpace(r.Message), 300)
			st.logged.CompareAndSwap(nil, &m) // the first one: that is the cause
		}
	}
	if s.cfg.captureLogs && int(r.Level) >= s.cfg.logLevel {
		emit(s, ctx, r.Time, r.Level, r.Message, kvs)
	}
	return err
}

func appendAttr(kvs []attribute.KeyValue, prefix string, a slog.Attr) []attribute.KeyValue {
	if a.Key == "" && a.Value.Kind() != slog.KindGroup {
		return kvs
	}
	key := prefix + a.Key
	switch a.Value.Kind() {
	case slog.KindGroup:
		p := prefix
		if a.Key != "" {
			p = key + "."
		}
		for _, g := range a.Value.Group() {
			kvs = appendAttr(kvs, p, g)
		}
		return kvs
	case slog.KindString:
		return append(kvs, attribute.String(key, a.Value.String()))
	case slog.KindInt64:
		return append(kvs, attribute.Int64(key, a.Value.Int64()))
	case slog.KindFloat64:
		return append(kvs, attribute.Float64(key, a.Value.Float64()))
	case slog.KindBool:
		return append(kvs, attribute.Bool(key, a.Value.Bool()))
	}
	return append(kvs, attribute.String(key, a.Value.String()))
}

func (h *slogHandler) WithAttrs(as []slog.Attr) slog.Handler {
	c := *h
	c.next = h.next.WithAttrs(as)
	c.attrs = append([]slog.Attr(nil), h.attrs...)
	for _, a := range as {
		a.Key = h.prefix + a.Key
		c.attrs = append(c.attrs, a)
	}
	return &c
}

func (h *slogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := *h
	c.next = h.next.WithGroup(name)
	c.prefix = h.prefix + name + "."
	return &c
}

func severity(l slog.Level) (otellog.Severity, string) {
	switch {
	case l >= slog.LevelError:
		return otellog.SeverityError, "ERROR"
	case l >= slog.LevelWarn:
		return otellog.SeverityWarn, "WARN"
	case l >= slog.LevelInfo:
		return otellog.SeverityInfo, "INFO"
	}
	return otellog.SeverityDebug, "DEBUG"
}

func emit(s *state, ctx context.Context, t time.Time, l slog.Level, msg string, kvs []attribute.KeyValue) {
	var rec otellog.Record
	if t.IsZero() {
		t = time.Now()
	}
	rec.SetTimestamp(t)
	sev, text := severity(l)
	rec.SetSeverity(sev)
	rec.SetSeverityText(text)
	rec.SetBody(attribute.StringValue(msg))
	rec.AddAttributes(kvs...)
	s.logs.Emit(ctx, rec)
}

// logTee: the log package's output, written where it went before and sent to Argus line by line. slog's default
// handler writes through it too ("INFO msg k=v"); neither has a context, so these lines aren't linked to requests.
type logTee struct{ out io.Writer }

var logPrefix = regexp.MustCompile(`^(\d{4}/\d{2}/\d{2} )?(\d{2}:\d{2}:\d{2}(\.\d+)? )?`)

func (t *logTee) Write(p []byte) (int, error) {
	n, err := t.out.Write(p)
	if s := cur(); s != nil && s.cfg.captureLogs {
		line := strings.TrimRight(string(p), "\n")
		line = strings.TrimPrefix(line, log.Prefix()) // before the date, or after it with log.Lmsgprefix
		line = strings.TrimPrefix(logPrefix.ReplaceAllString(line, ""), log.Prefix())
		level := slog.LevelInfo
		for _, l := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
			if rest, ok := strings.CutPrefix(line, l.String()+" "); ok {
				level, line = l, rest
				break
			}
		}
		if fatalCaller() {
			// log.Fatal: os.Exit follows this write, skipping every defer. Report it and send everything now.
			report(context.Background(), otellog.SeverityFatal, "log.Fatal", line, line, stack(), nil)
			Stop(context.Background())
			return n, err
		}
		if int(level) >= s.cfg.logLevel && line != "" {
			emit(s, context.Background(), time.Now(), level, line, nil)
		}
	}
	return n, err
}

// logsCaptured says whether the app's logs reach Argus: the log package's output is still the tee, or slog's
// default handler is wrapped. An app that sets its own slog handler without SlogHandler is told once.
func checkLogs() {
	s := cur()
	if s == nil || !s.cfg.captureLogs {
		return
	}
	if _, ok := slog.Default().Handler().(*slogHandler); ok {
		return
	}
	if _, ok := log.Writer().(*logTee); ok {
		return
	}
	warn("slog", "your slog handler's records are not sent to Argus: wrap it, slog.New(argus.SlogHandler(yourHandler))")
}

// fatalCaller: this write comes from log.Fatal, Fatalf or Fatalln (the package's or a Logger's).
func fatalCaller() bool {
	var pcs [24]uintptr
	n := runtime.Callers(3, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if strings.HasPrefix(f.Function, "log.Fatal") || strings.HasPrefix(f.Function, "log.(*Logger).Fatal") {
			return true
		}
		if !more {
			return false
		}
	}
}

// plainHandler writes what slog's built-in default handler writes ("INFO msg k=v", after the log package's date),
// and log.Print lines as they were: it takes the built-in's place when Argus wraps slog's default, so the app's
// output doesn't change. Records from the log package have no PC (log flags without Lshortfile).
type plainHandler struct {
	lg    *log.Logger
	level slog.Level
	ops   []func(slog.Handler) slog.Handler // WithAttrs and WithGroup, in order
}

func (h *plainHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level }

var dropBuiltins = &slog.HandlerOptions{Level: slog.LevelDebug - 8, ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 && (a.Key == slog.TimeKey || a.Key == slog.LevelKey || a.Key == slog.MessageKey) {
		return slog.Attr{}
	}
	return a
}}

func (h *plainHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.PC == 0 && r.NumAttrs() == 0 && len(h.ops) == 0 {
		return h.lg.Output(0, r.Message) // log.Print
	}
	var buf strings.Builder
	var th slog.Handler = slog.NewTextHandler(&buf, dropBuiltins)
	for _, op := range h.ops {
		th = op(th)
	}
	_ = th.Handle(ctx, r)
	line := r.Level.String() + " " + r.Message
	if rest := strings.TrimSpace(buf.String()); rest != "" {
		line += " " + rest
	}
	return h.lg.Output(0, line)
}

func (h *plainHandler) WithAttrs(as []slog.Attr) slog.Handler {
	c := *h
	c.ops = append(append([]func(slog.Handler) slog.Handler(nil), h.ops...), func(x slog.Handler) slog.Handler { return x.WithAttrs(as) })
	return &c
}

func (h *plainHandler) WithGroup(name string) slog.Handler {
	c := *h
	c.ops = append(append([]func(slog.Handler) slog.Handler(nil), h.ops...), func(x slog.Handler) slog.Handler { return x.WithGroup(name) })
	return &c
}

// captureDefaultLogging: slog's built-in default handler is replaced by Argus's around a plainHandler (same output,
// and records keep their context and error values); otherwise (the app's own handler is already set, or log
// prints file names) the log package's output is teed.
func captureDefaultLogging() {
	builtin := fmt.Sprintf("%T", slog.Default().Handler()) == "*slog.defaultHandler"
	if builtin && log.Flags()&(log.Lshortfile|log.Llongfile) == 0 {
		level := slog.SetLogLoggerLevel(slog.LevelInfo)
		slog.SetLogLoggerLevel(level)
		slog.SetDefault(slog.New(&slogHandler{next: &plainHandler{lg: log.New(log.Writer(), log.Prefix(), log.Flags()), level: level}}))
		return
	}
	if _, ok := log.Writer().(*logTee); !ok {
		log.SetOutput(&logTee{out: log.Writer()})
	}
}
