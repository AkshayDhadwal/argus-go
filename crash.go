package argus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strings"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
)

// Crashes. A panic nobody recovers, or a fatal error (concurrent map writes, out of memory), ends a Go program at
// once: no deferred call, no hook. The runtime can write the crash report to a file of our choosing
// (debug.SetCrashOutput), and Argus reads it in one of two ways:
//   - a monitor: the app's own executable started again with ARGUS_INTERNAL_CRASH_MONITOR set, which stops in this
//     package's init, before the app's main, and reads the crash report through a pipe; it sends it as soon as the
//     app has crashed (the pattern of runtime/debug's documentation);
//   - a file, when the app is PID 1 (a container's main process: when it dies, the kernel kills every process of
//     the container at once, the monitor included): the report is sent when the app starts again, with the crash's
//     time.
// The monitor also keeps the report in that file until it is sent, so a report it couldn't send is sent at the
// next start.

const monitorEnv = "ARGUS_INTERNAL_CRASH_MONITOR"

func init() {
	if os.Getenv(monitorEnv) == "1" {
		runMonitor()
		os.Exit(0)
	}
}

type monitorConfig struct {
	Key, Endpoint, Dir string
	Resource           map[string]string
}

func crashDir(cfg config) string {
	h := sha256.Sum256([]byte(cfg.endpoint + "|" + cfg.serviceName + "|" + cfg.environment + "|" + fmt.Sprint(os.Getuid())))
	return filepath.Join(os.TempDir(), "argus-go-"+hex.EncodeToString(h[:6]))
}

func startCrashReports(s *state) {
	dir := crashDir(s.cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		debugf("crash reports off: %v", err)
		return
	}
	sendSavedCrashes(s, dir)
	if os.Getpid() != 1 && s.cfg.crashMonitor && startMonitorProcess(s, dir) {
		return
	}
	f, err := os.CreateTemp(dir, fmt.Sprintf("crash-%d-*.txt", os.Getpid()))
	if err != nil {
		debugf("crash reports off: %v", err)
		return
	}
	if err := debug.SetCrashOutput(f, debug.CrashOptions{}); err != nil {
		debugf("crash reports off: %v", err)
	}
	crashFile = f.Name()
	f.Close()
}

// crashFile is the file the runtime writes a crash to (PID 1, or no monitor). It stays when the app stops: Stop
// runs during a panic too (defer argus.Start()()), before the runtime writes the crash. Empty files of ended
// processes are removed at the next start.
var crashFile string

func startMonitorProcess(s *state, dir string) bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	res := map[string]string{}
	for _, kv := range s.res.Attributes() {
		res[string(kv.Key)] = kv.Value.Emit()
	}
	mc, _ := json.Marshal(monitorConfig{Key: s.cfg.apiKey, Endpoint: s.cfg.endpoint, Dir: dir, Resource: res})
	r, w, err := os.Pipe()
	if err != nil {
		return false
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), monitorEnv+"=1", "ARGUS_INTERNAL_MONITOR_CONFIG="+string(mc))
	cmd.Stdin = r
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = monitorAttrs()
	if err := cmd.Start(); err != nil {
		debugf("crash monitor not started: %v", err)
		r.Close()
		w.Close()
		return false
	}
	r.Close()
	err = debug.SetCrashOutput(w, debug.CrashOptions{}) // duplicates w: closing ours is fine
	w.Close()
	if err != nil {
		_ = cmd.Process.Kill()
		return false
	}
	go func() { _ = cmd.Wait() }()
	return true
}

func runMonitor() {
	signal.Ignore(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP) // it ends when the app does: its pipe closes
	report, _ := io.ReadAll(io.LimitReader(os.Stdin, 4<<20))
	if len(strings.TrimSpace(string(report))) == 0 {
		return
	}
	var mc monitorConfig
	if json.Unmarshal([]byte(os.Getenv("ARGUS_INTERNAL_MONITOR_CONFIG")), &mc) != nil {
		return
	}
	// Kept until sent: a report the monitor couldn't send is sent at the app's next start.
	f, err := os.CreateTemp(mc.Dir, "crash-m-*.txt")
	if err == nil {
		_, _ = f.Write(report)
		f.Close()
	}
	if sendCrash(mc, string(report), time.Now()) == nil && f != nil {
		os.Remove(f.Name())
	}
}

// sendCrash sends one crash report with its own exporter: the monitor has no Argus running.
func sendCrash(mc monitorConfig, report string, at time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var attrs []attribute.KeyValue
	for k, v := range mc.Resource {
		attrs = append(attrs, attribute.String(k, v))
	}
	res := resource.NewSchemaless(attrs...)
	exp, err := otlploghttp.New(ctx, otlploghttp.WithEndpointURL(mc.Endpoint+"/v1/logs"),
		otlploghttp.WithHeaders(map[string]string{"Authorization": "Bearer " + mc.Key, "User-Agent": "argus-go/" + Version}),
		otlploghttp.WithCompression(otlploghttp.GzipCompression), otlploghttp.WithTimeout(5*time.Second))
	if err != nil {
		return err
	}
	var sendErr error
	proc := sdklog.NewSimpleProcessor(errExporter{exp, &sendErr})
	lp := sdklog.NewLoggerProvider(sdklog.WithResource(res), sdklog.WithProcessor(proc))
	lp.Logger(scope).Emit(ctx, crashRecord(report, at))
	_ = lp.Shutdown(ctx)
	return sendErr
}

type errExporter struct {
	sdklog.Exporter
	err *error
}

func (e errExporter) Export(ctx context.Context, r []sdklog.Record) error {
	err := e.Exporter.Export(ctx, r)
	if err != nil {
		*e.err = err
	}
	return err
}

var (
	panicLine = regexp.MustCompile(`(?m)^(panic|fatal error): (.*)$`)
	goroutine = regexp.MustCompile(`(?m)^goroutine \d+ `)
)

// crashRecord: "panic: runtime error: index out of range [5] with length 3", then the goroutines' stacks.
func crashRecord(report string, at time.Time) otellog.Record {
	typ, msg := "crash", strings.TrimSpace(firstLine(report))
	m := panicLine.FindStringSubmatch(report)
	if m == nil {
		// debug.SetCrashOutput receives the goroutines' stacks of a runtime fatal error, not its "fatal error: ..." line (that one
		// goes to standard error only; ticket #148): the reason is read from the frame that raised it.
		if reason := fatalReason(report); reason != "" {
			typ, msg = "fatal error", reason
		}
	}
	if m != nil {
		msg = strings.TrimSuffix(strings.TrimSpace(m[2]), " [recovered]")
		switch {
		case m[1] == "fatal error":
			typ = "fatal error"
		case strings.HasPrefix(msg, "runtime error:"):
			typ = "runtime.Error"
		default:
			typ = "panic"
		}
		// panic(err) prints the error's message, then the value's type in brackets for fmt-able values: keep it as is.
	}
	stackText := report
	if loc := goroutine.FindStringIndex(report); loc != nil {
		stackText = report[loc[0]:]
	}
	var rec otellog.Record
	rec.SetTimestamp(at)
	rec.SetSeverity(otellog.SeverityFatal)
	rec.SetSeverityText("FATAL")
	rec.SetBody(attribute.StringValue(msg))
	rec.AddAttributes(attribute.String("exception.type", typ), attribute.String("exception.message", msg),
		attribute.String("exception.stacktrace", truncate(stackText, 64<<10)))
	return rec
}

// sendSavedCrashes sends the reports of earlier runs left in dir (a crash as PID 1, or one the monitor couldn't
// send), oldest first, with the time of the crash, through this run's pipeline.
func sendSavedCrashes(s *state, dir string) {
	files, _ := filepath.Glob(filepath.Join(dir, "crash-*.txt"))
	sort.Strings(files)
	for _, f := range files {
		if f == crashFile {
			continue
		}
		// crash-<pid>-…: written by the runtime of that process; skip it while that process lives (it is ours
		// only if it is from an earlier run with our PID, as for PID 1 in a restarted container).
		var pid int
		if _, err := fmt.Sscanf(filepath.Base(f), "crash-%d-", &pid); err == nil && pid != os.Getpid() && processAlive(pid) {
			continue
		}
		info, err := os.Stat(f)
		if err != nil {
			continue
		}
		if info.Size() == 0 {
			os.Remove(f) // its process ended without crashing
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		if cur() == nil {
			return
		}
		rec := crashRecord(string(b), info.ModTime())
		rec.AddAttributes(attribute.Bool("argus.crash.reported_at_restart", true))
		s.errs.Emit(context.Background(), rec)
		os.Remove(f)
	}
}

var runningFrame = regexp.MustCompile(`(?m)^goroutine \d+ \[running[^\]]*\]:\n([^\n(]+)\(`)

// fatalReason names what a runtime fatal error was, from the top frame of the goroutine that raised it. The runtime's own
// words stay in the process's standard error; these are the ones the frame tells for certain.
func fatalReason(report string) string {
	m := runningFrame.FindStringSubmatch(report)
	if m == nil {
		return ""
	}
	fn := strings.TrimSpace(m[1])
	switch {
	case strings.Contains(fn, "maps.fatal"):
		return "concurrent map access: a map was written by several goroutines at once, or read while it was written (the runtime says " +
			`"concurrent map writes", "concurrent map read and map write" or "concurrent map iteration and map write")`
	case fn == "runtime.throw" || fn == "runtime.fatal" || fn == "runtime.fatalthrow" || strings.HasPrefix(fn, "runtime.throw"):
		return "fatal error raised by the Go runtime (see the stack; its message is in the process's standard error)"
	}
	return ""
}
