package telemetry

import (
	"os"
	"runtime/metrics"
	"strconv"
	"strings"
)

// Runtime is one reading of the process's resource usage (spec §4.7).
type Runtime struct {
	CPUMs, GCCycles                          uint64
	GoMemoryBytes, HeapLiveBytes, Goroutines int64
	RSSBytes, OpenFDs                        int64
	RSSOK, OpenFDsOK                         bool
}

var runtimeSamples = []string{
	"/gc/cycles/total:gc-cycles",
	"/memory/classes/total:bytes",
	"/gc/heap/live:bytes",
	"/sched/goroutines:goroutines",
}

// ReadRuntime reads runtime/metrics, getrusage and /proc once. It never calls
// runtime.ReadMemStats (which stops the world).
func ReadRuntime() Runtime {
	s := make([]metrics.Sample, len(runtimeSamples))
	for i, n := range runtimeSamples {
		s[i].Name = n
	}
	metrics.Read(s)
	u := func(i int) uint64 {
		if s[i].Value.Kind() == metrics.KindUint64 {
			return s[i].Value.Uint64()
		}
		return 0
	}
	rt := Runtime{
		GCCycles:      u(0),
		GoMemoryBytes: int64(min(u(1), 1<<62)),
		HeapLiveBytes: int64(min(u(2), 1<<62)),
		Goroutines:    int64(min(u(3), 1<<62)),
		CPUMs:         cpuMs(),
	}
	rt.RSSBytes, rt.RSSOK = rssBytes()
	rt.OpenFDs, rt.OpenFDsOK = openFDs()
	return rt
}

// rssBytes reads the resident set size from /proc/self/statm (Linux).
func rssBytes() (int64, bool) {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, false
	}
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return 0, false
	}
	pages, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil || pages < 0 {
		return 0, false
	}
	return pages * int64(os.Getpagesize()), true
}

// openFDs counts the entries of /proc/self/fd (Linux).
func openFDs() (int64, bool) {
	d, err := os.Open("/proc/self/fd")
	if err != nil {
		return 0, false
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if err != nil {
		return 0, false
	}
	return int64(len(names)), true
}
