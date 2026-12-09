package argus

import (
	"context"
	"os"
	"runtime"
	rtmetrics "runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/metric"
)

var started = time.Now()

// runtimeMetrics: the process (memory, CPU, uptime) and the Go runtime (memory, goroutines, GC goal, GC CPU time).
func runtimeMetrics(s *state) {
	m := s.mp.Meter(scope, metric.WithInstrumentationVersion(Version))
	rss, _ := m.Int64ObservableGauge("process.memory.usage", metric.WithUnit("By"), metric.WithDescription("Resident memory of the process."))
	cpu, _ := m.Float64ObservableGauge("process.cpu.utilization", metric.WithUnit("1"), metric.WithDescription("CPU used since the last collection, divided by the CPUs available."))
	up, _ := m.Float64ObservableGauge("process.uptime", metric.WithUnit("s"))
	mem, _ := m.Int64ObservableGauge("go.memory.used", metric.WithUnit("By"), metric.WithDescription("Memory used by the Go runtime."))
	gor, _ := m.Int64ObservableGauge("go.goroutine.count", metric.WithUnit("{goroutine}"))
	goal, _ := m.Int64ObservableGauge("go.memory.gc.goal", metric.WithUnit("By"), metric.WithDescription("Heap size target for the end of the GC cycle."))
	gcCPU, _ := m.Float64ObservableCounter("go.gc.cpu_time", metric.WithUnit("s"), metric.WithDescription("CPU time spent in garbage collection."))

	samples := []rtmetrics.Sample{{Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"},
		{Name: "/gc/heap/goal:bytes"}, {Name: "/cpu/classes/gc/total:cpu-seconds"}}
	var (
		mu       sync.Mutex
		lastCPU  = cpuSeconds()
		lastTime = time.Now()
	)
	_, _ = m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		mu.Lock()
		defer mu.Unlock()
		rtmetrics.Read(samples)
		val := func(i int) float64 {
			switch samples[i].Value.Kind() {
			case rtmetrics.KindUint64:
				return float64(samples[i].Value.Uint64())
			case rtmetrics.KindFloat64:
				return samples[i].Value.Float64()
			}
			return 0
		}
		o.ObserveInt64(mem, int64(val(0)-val(1)))
		o.ObserveInt64(goal, int64(val(2)))
		o.ObserveFloat64(gcCPU, val(3))
		o.ObserveInt64(gor, int64(runtime.NumGoroutine()))
		if v := residentBytes(); v > 0 {
			o.ObserveInt64(rss, v)
		}
		now, c := time.Now(), cpuSeconds()
		if dt := now.Sub(lastTime).Seconds(); dt > 0 && c >= lastCPU {
			o.ObserveFloat64(cpu, (c-lastCPU)/dt/float64(runtime.GOMAXPROCS(0)))
		}
		lastCPU, lastTime = c, now
		o.ObserveFloat64(up, time.Since(started).Seconds())
		return nil
	}, rss, cpu, up, mem, gor, goal, gcCPU)

	// Once the app has set up its logging: tell it if its slog handler isn't sent.
	time.AfterFunc(5*time.Second, checkLogs)
}

// residentBytes: VmRSS on Linux; elsewhere the memory the Go runtime got from the OS.
func residentBytes() int64 {
	if b, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if rest, ok := strings.CutPrefix(line, "VmRSS:"); ok {
				kb, _ := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "kB")), 10, 64)
				return kb * 1024
			}
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.Sys)
}
