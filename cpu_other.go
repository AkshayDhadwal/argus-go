//go:build !unix

package argus

// cpuSeconds is not measured here (process.cpu.utilization stays 0).
func cpuSeconds() float64 { return 0 }
