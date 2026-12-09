// Package argus sends a Go app's requests, errors, traces, logs and runtime metrics to Argus.
//
//	func main() {
//		defer argus.Start()()        // first line of main; reads ARGUS_API_KEY
//		mux := http.NewServeMux()
//		...
//		http.ListenAndServe(":8080", argus.Handler(mux))
//	}
//
// Start never fails the app: with no key, a bad key or Argus unreachable it writes one "[argus]" line to stderr and
// the app runs as before. It is built on the OpenTelemetry Go SDK: anything recorded with the OpenTelemetry API is
// sent too.
package argus

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/global"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const scope = "apm.onebyphantom.com/go/argus"

// Status says whether Argus is running, and if not, why.
type Status struct {
	Started bool
	Reason  string
}

type state struct {
	cfg     config
	tp      *sdktrace.TracerProvider
	mp      *sdkmetric.MeterProvider
	lp      *sdklog.LoggerProvider // the app's logs
	ep      *sdklog.LoggerProvider // errors: a queue of their own
	tracer  trace.Tracer
	logs    otellog.Logger
	errs    otellog.Logger
	reqDur  metric.Float64Histogram
	cliDur  metric.Float64Histogram
	res     *resource.Resource
	stopped atomic.Bool
}

var (
	mu      sync.Mutex
	current atomic.Pointer[state]
	status  = Status{Reason: "argus.Start was not called"}
)

func cur() *state {
	s := current.Load()
	if s == nil || s.stopped.Load() {
		return nil
	}
	return s
}

// Start starts Argus with the environment's settings (ARGUS_*) and opts, and returns the function that sends what
// is left and stops it: call it when the app ends (defer argus.Start()() as main's first line). Calling Start again
// returns the same stop function. It never panics and never returns an error: Status says what happened.
func Start(opts ...Options) (stop func()) {
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	mu.Lock()
	defer mu.Unlock()
	if s := current.Load(); s != nil {
		return stopFunc
	}
	cfg := loadConfig(o)
	debugOn = cfg.debug
	if cfg.disabled {
		status = Status{Reason: "ARGUS_DISABLED is set"}
		return func() {}
	}
	if p := cfg.problem(); p != "" {
		status = Status{Reason: p}
		warn("config", "monitoring is off: "+p)
		return func() {}
	}
	s, err := build(cfg)
	if err != nil {
		status = Status{Reason: err.Error()}
		warn("start", "monitoring is off: "+err.Error())
		return func() {}
	}
	current.Store(s)
	status = Status{Started: true}
	otel.SetTracerProvider(s.tp)
	otel.SetMeterProvider(s.mp)
	global.SetLoggerProvider(s.lp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) { debugf("OpenTelemetry: %v", err) }))
	if !cfg.debug {
		otel.SetLogger(logr.Discard())
	}
	runtimeMetrics(s)
	instrumentDefaults(s)
	startCrashReports(s)
	debugf("started: %s %s (%s), endpoint %s", cfg.serviceName, cfg.serviceVersion, cfg.environment, cfg.endpoint)
	return stopFunc
}

// GetStatus says whether Argus is running, and if not, why.
func GetStatus() Status {
	mu.Lock()
	defer mu.Unlock()
	return status
}

func stopFunc() { Stop(context.Background()) }

// Stop sends what is left (2 s at most, or ctx's deadline if sooner) and stops Argus. Call it after your server's
// Shutdown, so the requests it waited for are sent too.
func Stop(ctx context.Context) {
	s := current.Load()
	if s == nil || !s.stopped.CompareAndSwap(false, true) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, exportTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, f := range []func(context.Context) error{s.tp.Shutdown, s.mp.Shutdown, s.lp.Shutdown, s.ep.Shutdown} {
		wg.Add(1)
		go func() { defer wg.Done(); _ = f(ctx) }()
	}
	wg.Wait()
	mu.Lock()
	status = Status{Reason: "stopped"}
	mu.Unlock()
}

// Flush sends what has been recorded so far (ctx bounds it).
func Flush(ctx context.Context) {
	s := cur()
	if s == nil {
		return
	}
	_ = s.tp.ForceFlush(ctx)
	_ = s.mp.ForceFlush(ctx)
	_ = s.lp.ForceFlush(ctx)
	_ = s.ep.ForceFlush(ctx)
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func build(cfg config) (*state, error) {
	ctx := context.Background()
	res, err := buildResource(cfg)
	if err != nil {
		return nil, err
	}
	// The User-Agent says which SDK and version a key is used from (Argus shows it next to the key), like the other SDKs.
	headers := map[string]string{"Authorization": "Bearer " + cfg.apiKey, "User-Agent": "argus-go/" + Version}
	// The exporters' own client: never the app's (possibly instrumented) http.DefaultTransport.
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, MaxIdleConns: 4, IdleConnTimeout: 30 * time.Second, ForceAttemptHTTP2: true}}
	retry := otlpmetrichttp.RetryConfig{Enabled: true, InitialInterval: time.Second, MaxInterval: 5 * time.Second, MaxElapsedTime: 10 * time.Second}
	te := &spanExporter{url: cfg.endpoint + "/v1/traces", auth: "Bearer " + cfg.apiKey, client: client}
	me, err := otlpmetrichttp.New(ctx, otlpmetrichttp.WithEndpointURL(cfg.endpoint+"/v1/metrics"), otlpmetrichttp.WithHeaders(headers),
		otlpmetrichttp.WithCompression(otlpmetrichttp.GzipCompression), otlpmetrichttp.WithTimeout(exportTimeout),
		otlpmetrichttp.WithHTTPClient(client), otlpmetrichttp.WithRetry(retry))
	if err != nil {
		return nil, err
	}
	logExp := func() (sdklog.Exporter, error) {
		e, err := otlploghttp.New(ctx, otlploghttp.WithEndpointURL(cfg.endpoint+"/v1/logs"), otlploghttp.WithHeaders(headers),
			otlploghttp.WithCompression(otlploghttp.GzipCompression), otlploghttp.WithTimeout(exportTimeout),
			otlploghttp.WithHTTPClient(client), otlploghttp.WithRetry(otlploghttp.RetryConfig(retry)))
		return watchedLogs{e}, err
	}
	le, err := logExp()
	if err != nil {
		return nil, err
	}
	ee, err := logExp()
	if err != nil {
		return nil, err
	}

	s := &state{cfg: cfg, res: res}
	s.tp = sdktrace.NewTracerProvider(sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(cfg.sampleRate))),
		sdktrace.WithBatcher(watchedSpans{te}, sdktrace.WithBatchTimeout(time.Second), sdktrace.WithMaxQueueSize(2048),
			sdktrace.WithExportTimeout(exportTimeout)))
	s.mp = sdkmetric.NewMeterProvider(sdkmetric.WithResource(res),
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(watchedMetrics{me}, sdkmetric.WithInterval(cfg.metricsInterval),
			sdkmetric.WithTimeout(exportTimeout))))
	s.lp = sdklog.NewLoggerProvider(sdklog.WithResource(res),
		sdklog.WithProcessor(sdklog.NewBatchProcessor(le, sdklog.WithExportInterval(time.Second), sdklog.WithMaxQueueSize(2048),
			sdklog.WithExportTimeout(exportTimeout))))
	s.ep = sdklog.NewLoggerProvider(sdklog.WithResource(res),
		sdklog.WithProcessor(sdklog.NewBatchProcessor(ee, sdklog.WithExportInterval(time.Second), sdklog.WithMaxQueueSize(4096),
			sdklog.WithExportTimeout(exportTimeout))))
	s.tracer = s.tp.Tracer(scope, trace.WithInstrumentationVersion(Version))
	s.logs = s.lp.Logger(scope, otellog.WithInstrumentationVersion(Version))
	s.errs = s.ep.Logger(scope, otellog.WithInstrumentationVersion(Version))
	m := s.mp.Meter(scope, metric.WithInstrumentationVersion(Version))
	buckets := metric.WithExplicitBucketBoundaries(0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10)
	s.reqDur, _ = m.Float64Histogram("http.server.request.duration", metric.WithUnit("s"), buckets,
		metric.WithDescription("Duration of HTTP server requests."))
	s.cliDur, _ = m.Float64Histogram("http.client.request.duration", metric.WithUnit("s"), buckets,
		metric.WithDescription("Duration of HTTP client requests."))
	return s, nil
}

func buildResource(cfg config) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{
		attribute.String("service.name", cfg.serviceName),
		attribute.String("service.instance.id", newID()),
		attribute.String("deployment.environment.name", cfg.environment),
		attribute.String("telemetry.distro.name", "argus-go"),
		attribute.String("telemetry.distro.version", Version),
	}
	if cfg.serviceVersion != "" {
		attrs = append(attrs, attribute.String("service.version", cfg.serviceVersion))
	}
	for k, v := range cfg.resourceAttrs {
		attrs = append(attrs, attribute.String(k, v))
	}
	// Not WithProcess: it sends the command line, which can hold passwords.
	res, err := resource.New(context.Background(), resource.WithTelemetrySDK(), resource.WithHost(), resource.WithOS(),
		resource.WithProcessPID(), resource.WithProcessRuntimeName(), resource.WithProcessRuntimeVersion(),
		resource.WithFromEnv(), resource.WithAttributes(attrs...))
	if err != nil && res != nil { // a partial resource (a detector failed, schema URLs differ): still usable
		debugf("resource: %v", err)
		err = nil
	}
	return res, err
}

// Warnings: one "[argus]" line on stderr per kind (never through the log package: Argus captures it).

var (
	warned  sync.Map
	debugOn bool
)

func warn(kind, msg string) {
	if _, dup := warned.LoadOrStore(kind, true); !dup {
		fmt.Fprintln(os.Stderr, "[argus] "+msg)
	}
}

func debugf(format string, a ...any) {
	if debugOn {
		fmt.Fprintf(os.Stderr, "[argus] "+format+"\n", a...)
	}
}

var refused = regexp.MustCompile(`\b(401|403)\b`)

func watch(err error) {
	if err == nil {
		return
	}
	if m := refused.FindString(err.Error()); m != "" {
		warn("key", "Argus refused the API key (HTTP "+m+"): check ARGUS_API_KEY; nothing is sent until it is fixed")
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		warn("send", "could not send to Argus (timed out); retrying")
		return
	}
	warn("send", "could not send to Argus ("+err.Error()+"); retrying")
}

type watchedSpans struct{ sdktrace.SpanExporter }

func (w watchedSpans) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	err := w.SpanExporter.ExportSpans(ctx, spans)
	watch(err)
	return err
}

type watchedMetrics struct{ sdkmetric.Exporter }

func (w watchedMetrics) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	err := w.Exporter.Export(ctx, rm)
	watch(err)
	return err
}

type watchedLogs struct{ sdklog.Exporter }

func (w watchedLogs) Export(ctx context.Context, records []sdklog.Record) error {
	err := w.Exporter.Export(ctx, records)
	watch(err)
	return err
}
