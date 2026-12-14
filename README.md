# argus (Go)

Application monitoring for Go services, sent to your Argus workspace. Add the module, two lines to your code, and
give your service an API key.

## Setup

1. In Argus, open **Applications → Add an application** and create an API key (`obs_key_…`). It is shown once.
2. Add the module (Go 1.26 or newer):

   ```sh
   go get apm.onebyphantom.com/go/argus
   ```

3. Start Argus first in `main`, and wrap your router:

   ```go
   import "apm.onebyphantom.com/go/argus"

   func main() {
       defer argus.Start()()                                   // sends what is left when main returns
       mux := http.NewServeMux()
       mux.HandleFunc("GET /orders/{id}", getOrder)
       http.ListenAndServe(":8080", argus.Handler(mux))
   }
   ```

4. Run it with the key: `ARGUS_API_KEY=obs_key_... ./shop`.

Within a minute of its first request, your service appears in **Applications**.

Go has no way to load code into a program from outside it, so unlike Argus's other SDKs this one needs those two
lines. Everything else is automatic: the log package and slog, `http.DefaultClient`, crashes.

**gin:** `go get apm.onebyphantom.com/go/argus/argusgin`, then `r.Use(argusgin.Middleware())` after `gin.Default()`.
**Databases:** open them with `argus.OpenDB("pgx", dsn)` in place of `sql.Open` (any `database/sql` driver).
**Your own slog handler:** wrap it, `slog.SetDefault(slog.New(argus.SlogHandler(slog.NewJSONHandler(os.Stdout, nil))))`;
Argus warns once if it isn't wrapped.

**Already using OpenTelemetry Go?** Argus sets the global tracer, meter and logger providers in `Start`: don't call
both. Either use Argus (your OpenTelemetry API calls are sent to Argus), or keep your setup and point its OTLP
exporters at Argus (endpoint `https://app.onebyphantom.com/otlp`, header `Authorization=Bearer <key>`).

## What you get

| | |
|---|---|
| **Endpoints** | Requests per minute, 5xx rate, p50/p95 latency per route: `http.ServeMux` patterns (`GET /orders/{id}`), gin routes (`/items/:sku`), or `argus.SetRoute(ctx, "/orders/{id}")` for other routers. Paths are never used as routes, so the series stay bounded. |
| **Errors** | Every request that ended with a 5xx: with the error you logged (`slog.ErrorContext(ctx, "…", "err", err)`) or reported (`argus.CaptureError`), the error gin's `c.Error` recorded, a panic (reported, then handled by net/http or gin as before), else the plain-text message of an `http.Error` (a JSON or HTML response body is never stored, only `HTTP 500`). A message you log at ERROR without an error value (`slog.ErrorContext(ctx, "payment gateway timed out")`) is the cause when nothing else is reported. A 4xx is not an error. Logged errors at ERROR anywhere. Crashes: a panic nobody recovers, in any goroutine, and fatal runtime errors (concurrent map writes, out of memory). `log.Fatal`. Grouped by type and message, with the stack and a link to the request, and reported once even when it is also logged. |
| **Traces** | Each request (an incoming `traceparent` is continued), with its database queries and outgoing HTTP calls, which pass the trace on. Pass the request's context (`r.Context()`) to `QueryContext` and `NewRequestWithContext`. Health checks (`/healthz`, `/readyz`, `/livez`, `/health`, `/ping`) are counted, not traced. Your own spans: the OpenTelemetry API (`otel.Tracer("…").Start(ctx, "…")`). |
| **Dependencies** | Calls per database and service, their failure rate and p95. |
| **Runtime** | CPU, memory (RSS), Go runtime memory, goroutines, GC goal and the CPU spent in garbage collection, per instance. |
| **Logs** | The log package's and slog's records at INFO and above (`ARGUS_LOG_LEVEL`), linked to the request when logged with its context (`slog.InfoContext(ctx, …)`). Your output is unchanged. |
| **Deploys** | Each new version (your CI's commit SHA, else the version `go build` stamped: module version or VCS revision) is recorded as a deploy; when errors or latency rise right after, incidents name it as the likely cause. |
| **Alerts** | The built-in rule *Application errors and latency* watches every application: more than 5% failed requests, or p95 over 2 s. |

## Stopping and crashing

- **Graceful shutdown:** call `argus.Start()`'s function after your server's `Shutdown` returns (with `defer` as the
  first line of `main`, it does if `main` waits for `Shutdown`). It sends what is left: 2 s at most.
- **`os.Exit`** skips deferred calls: call `argus.Stop(ctx)` first. **`log.Fatal`** is handled: Argus reports the
  message and sends everything before the program exits.
- **Crashes** end a Go program at once, without running anything. Argus asks the runtime to write the crash report
  for it (`debug.SetCrashOutput`) to a small monitor: your executable, started again by `Start` with a variable that
  makes it stop in Argus's `init` before your `main` runs (about 13 MB of memory). It sends the crash as soon as your
  program dies. Your program's output and exit code (2) are unchanged.
- **In a container where your program is PID 1**, the kernel kills every process of the container when it dies, the
  monitor included: there the runtime writes the crash to a file in the temp directory, and Argus sends it when the
  program starts again (Kubernetes and Docker restart it), with the time of the crash.
  `ARGUS_CRASH_MONITOR=false` does the same everywhere, without the monitor process.

## Configuration

Everything is optional except the key. `argus.Start(argus.Options{…})` wins over the environment.

| Environment | `Options` field | Default |
|---|---|---|
| `ARGUS_API_KEY` | `APIKey` | — (required) |
| `ARGUS_SERVICE_NAME` (or `OTEL_SERVICE_NAME`) | `ServiceName` | the main package's path, last element (`example.com/shop` → `shop`; `…/cmd/api` → `api`) |
| `ARGUS_SERVICE_VERSION` | `ServiceVersion` | a commit SHA from your CI or host (`GITHUB_SHA`, `GIT_COMMIT`, `CI_COMMIT_SHA`, `SOURCE_VERSION`, `RENDER_GIT_COMMIT`, `HEROKU_SLUG_COMMIT`, `K_REVISION`, …), else the module version or VCS revision `go build` stamped |
| `ARGUS_ENVIRONMENT` | `Environment` | `DEPLOYMENT_ENVIRONMENT`, `APP_ENV`, `ENVIRONMENT` or `ENV`, else `production` |
| `ARGUS_SAMPLE_RATE` | `SampleRate` | `1` (trace every request; metrics count every request, errors are always reported) |
| `ARGUS_CAPTURE_LOGS` | `CaptureLogs` | `true` |
| `ARGUS_LOG_LEVEL` | `LogLevel` | `info` |
| `ARGUS_CAPTURE_ERRORS` | `CaptureErrors` | `true` |
| `ARGUS_CRASH_MONITOR` | `CrashMonitor` | `true` (`false`: crashes are sent at the next start) |
| `ARGUS_METRICS_INTERVAL_MS` | `MetricsInterval` | `30000` (minimum 5000) |
| `ARGUS_ENDPOINT` | `Endpoint` | `https://app.onebyphantom.com/otlp`; set it for a self-hosted Argus |
| `ARGUS_DISABLED=true` | `Disabled` | off |
| `ARGUS_DEBUG=true` | `Debug` | off |

`ResourceAttributes` adds attributes to everything sent; `OTEL_RESOURCE_ATTRIBUTES` works too.

## API

```go
stop := argus.Start()                               // never panics; argus.GetStatus() says whether it runs, and why not
defer stop()
argus.Handler(mux)                                  // records requests
argus.SetRoute(ctx, "/orders/{id}")                 // the route, for routers Argus can't read
db, err := argus.OpenDB("pgx", dsn)                 // database/sql with queries recorded
client := &http.Client{Transport: argus.Transport(nil)}   // outgoing calls (http.DefaultClient already is)
argus.CaptureError(ctx, err, "order.id", 42)        // a handled error
defer argus.Recover(ctx)                            // at the top of a goroutine: its panic reported with its request
slog.New(argus.SlogHandler(yourHandler))            // your slog handler, sent too
argus.Flush(ctx); argus.Stop(ctx)
```

## Safety

- **It never breaks your service.** A missing or malformed key, an unreachable Argus or a refused key writes one
  `[argus]` line to stderr, and your service runs as before; `Start` never panics. `http.DefaultTransport` is not
  replaced (code asserts it is an `*http.Transport`); only `http.DefaultClient` gets Argus's transport.
- **A slow or down Argus doesn't slow your service.** Data is sent in the background, 2 s at most per attempt;
  `Stop` waits 2 s at most, also when Argus doesn't answer (tested).
- **Errors are kept when it is overloaded.** Errors have a queue of their own (4,096) apart from spans and logs
  (2,048 each); tested with 300 different errors and 5,000 log lines in one request: all 300 arrived.
- **Its memory stays flat.** Tested over 240,000 requests: 29 → 33 MB. Request metrics are kept per route template,
  method and status; queries outside a request (migrations at startup) are not traced.
- **Credentials are not collected.** Request and response bodies, headers, cookies and query strings are not
  recorded, nor the command line; SQL is recorded without its literal values; Argus masks passwords, tokens and keys
  in URLs, SQL, log lines and error messages before storing them.
- **Its cost.** About 13 µs per request (a trivial handler: 21 → 34 µs at 8 concurrent clients, 4 CPUs); about 11 MB
  more memory, and the crash monitor's 13 MB; 9.5 MB more binary (OpenTelemetry Go and protobuf; no gRPC); startup
  unchanged.
- **Your key only writes.** It can send data to its workspace and nothing else; revoke it in Argus at any time.

## How it works

The module is a configured [OpenTelemetry Go](https://opentelemetry.io/docs/languages/go/) SDK (1.48, pinned):
tracer, meter and logger providers with Argus's resource, sampler and exporters (OTLP/HTTP, protobuf, gzip; spans
through a small exporter of its own, because the upstream one imports gRPC), and instrumentation of its own for
`net/http`, `database/sql`, the log package and slog, with the stable semantic conventions (`http.route`,
`db.system.name`, `db.query.text`, `exception.*`).

## Develop

```sh
go test ./...             # unit tests
tests/run-tests.sh -q     # builds a net/http app on PostgreSQL, a gin app and a console job, runs them against a fake Argus
```

The tests need Go 1.26+, PostgreSQL (`SHOP_DATABASE_URL`), and Python 3 with `pytest` and `opentelemetry-proto`. What
earlier SDKs got wrong, the contract each one must meet, and how this one was checked:
[testing/sdk-node-findings.md](../../../testing/sdk-node-findings.md).
