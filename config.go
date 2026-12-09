package argus

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

// Version is this package's version, sent as telemetry.distro.version.
const Version = "0.1.0"

const defaultEndpoint = "https://app.onebyphantom.com/otlp"

// exportTimeout bounds every send, and the whole flush when the app stops.
const exportTimeout = 2 * time.Second

var keyPattern = regexp.MustCompile(`^obs_key_[A-Za-z0-9_-]{20,128}$`)

// Options are Start's settings. Each zero field is read from the environment (ARGUS_*), then has its default.
type Options struct {
	APIKey         string  // ARGUS_API_KEY (required)
	Endpoint       string  // ARGUS_ENDPOINT; default https://app.onebyphantom.com/otlp
	ServiceName    string  // ARGUS_SERVICE_NAME or OTEL_SERVICE_NAME; default the main package's name
	ServiceVersion string  // ARGUS_SERVICE_VERSION; default your CI's commit SHA, else the module version or VCS revision
	Environment    string  // ARGUS_ENVIRONMENT; default DEPLOYMENT_ENVIRONMENT, APP_ENV, ENVIRONMENT, ENV, else production
	SampleRate     float64 // ARGUS_SAMPLE_RATE; default 1. Negative: 0 (no traces; metrics and errors are still sent)
	LogLevel       string  // ARGUS_LOG_LEVEL: debug, info (default), warn, error
	// MetricsInterval is ARGUS_METRICS_INTERVAL_MS; default 30 s, at least 5 s.
	MetricsInterval time.Duration
	// CaptureLogs, CaptureErrors, CrashMonitor, Disabled and Debug: nil reads ARGUS_CAPTURE_LOGS (default true),
	// ARGUS_CAPTURE_ERRORS (true), ARGUS_CRASH_MONITOR (true: false reports crashes at the next start instead), ARGUS_DISABLED (false) and ARGUS_DEBUG (false).
	CaptureLogs, CaptureErrors, CrashMonitor, Disabled, Debug *bool
	// ResourceAttributes are added to everything sent (OTEL_RESOURCE_ATTRIBUTES works too).
	ResourceAttributes map[string]string
}

type config struct {
	apiKey, endpoint, serviceName, serviceVersion, environment string
	sampleRate                                                 float64
	logLevel                                                   int // slog level
	metricsInterval                                            time.Duration
	captureLogs, captureErrors, crashMonitor, disabled, debug  bool
	resourceAttrs                                              map[string]string
}

func env(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

func boolOf(p *bool, name string, def bool) bool {
	if p != nil {
		return *p
	}
	switch strings.ToLower(env(name)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

func or(s, def string) string {
	if s != "" {
		return s
	}
	return def
}

// shaVars are the commit SHA variables of CI systems and hosts, in order.
var shaVars = []string{"GITHUB_SHA", "GIT_COMMIT", "CI_COMMIT_SHA", "BUILDKITE_COMMIT", "CIRCLE_SHA1", "BITBUCKET_COMMIT",
	"SOURCE_VERSION", "RENDER_GIT_COMMIT", "HEROKU_SLUG_COMMIT", "VERCEL_GIT_COMMIT_SHA", "RAILWAY_GIT_COMMIT_SHA",
	"K_REVISION", "COMMIT_SHA", "GIT_SHA"}

var hex40 = regexp.MustCompile(`^[0-9a-f]{40}$`)

func loadConfig(o Options) config {
	c := config{
		apiKey:         or(o.APIKey, env("ARGUS_API_KEY")),
		endpoint:       strings.TrimRight(or(o.Endpoint, or(env("ARGUS_ENDPOINT"), defaultEndpoint)), "/"),
		serviceName:    or(o.ServiceName, env("ARGUS_SERVICE_NAME", "OTEL_SERVICE_NAME")),
		serviceVersion: or(o.ServiceVersion, env("ARGUS_SERVICE_VERSION")),
		environment:    strings.ToLower(or(o.Environment, or(env("ARGUS_ENVIRONMENT", "DEPLOYMENT_ENVIRONMENT", "APP_ENV", "ENVIRONMENT", "ENV"), "production"))),
		sampleRate:     1,
		captureLogs:    boolOf(o.CaptureLogs, "ARGUS_CAPTURE_LOGS", true),
		captureErrors:  boolOf(o.CaptureErrors, "ARGUS_CAPTURE_ERRORS", true),
		crashMonitor:   boolOf(o.CrashMonitor, "ARGUS_CRASH_MONITOR", true),
		disabled:       boolOf(o.Disabled, "ARGUS_DISABLED", false),
		debug:          boolOf(o.Debug, "ARGUS_DEBUG", false),
		resourceAttrs:  o.ResourceAttributes,
	}
	if o.SampleRate != 0 {
		c.sampleRate = o.SampleRate
	} else if v, err := strconv.ParseFloat(env("ARGUS_SAMPLE_RATE"), 64); err == nil {
		c.sampleRate = v
	}
	c.sampleRate = min(max(c.sampleRate, 0), 1)
	c.logLevel = levelOf(or(o.LogLevel, env("ARGUS_LOG_LEVEL")))
	c.metricsInterval = o.MetricsInterval
	if c.metricsInterval == 0 {
		if ms, err := strconv.Atoi(env("ARGUS_METRICS_INTERVAL_MS")); err == nil {
			c.metricsInterval = time.Duration(ms) * time.Millisecond
		} else {
			c.metricsInterval = 30 * time.Second
		}
	}
	c.metricsInterval = max(c.metricsInterval, 5*time.Second)
	if c.serviceVersion == "" {
		c.serviceVersion = env(shaVars...)
	}
	if c.serviceVersion == "" {
		c.serviceVersion = buildVersion()
	}
	if hex40.MatchString(c.serviceVersion) {
		c.serviceVersion = c.serviceVersion[:12]
	}
	if c.serviceName == "" {
		c.serviceName = defaultServiceName()
	}
	return c
}

func levelOf(s string) int {
	switch strings.ToLower(s) {
	case "debug", "trace":
		return -4
	case "warn", "warning":
		return 4
	case "error":
		return 8
	}
	return 0
}

// problem says why Argus can't start, or "".
func (c config) problem() string {
	switch {
	case c.apiKey == "":
		return "ARGUS_API_KEY is not set (create a key in Argus: Applications → Add an application)"
	case !keyPattern.MatchString(c.apiKey):
		return "ARGUS_API_KEY is not an Argus API key (it starts with obs_key_)"
	case !strings.HasPrefix(c.endpoint, "https://") && !strings.HasPrefix(c.endpoint, "http://"):
		return fmt.Sprintf("ARGUS_ENDPOINT %q is not an http(s) URL", c.endpoint)
	}
	return ""
}

// defaultServiceName: the main package's import path's last element (example.com/shop → shop; …/cmd/api → api),
// else the executable's name.
func defaultServiceName() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Path != "" && bi.Path != "command-line-arguments" {
		return path.Base(bi.Path)
	}
	if exe, err := os.Executable(); err == nil {
		return strings.TrimSuffix(filepath.Base(exe), ".exe")
	}
	return "go-app"
}

// buildVersion: the main module's version (go install x@v1.2.3), else the VCS revision go build stamped.
func buildVersion() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" && !strings.Contains(v, "+dirty") {
		return v
	}
	for _, s := range bi.Settings {
		if s.Key == "vcs.revision" && len(s.Value) >= 12 {
			return s.Value[:12]
		}
	}
	return ""
}
