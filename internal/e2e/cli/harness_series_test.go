package cli

// The sample series the load harness (load_test.go, soak09a_test.go; build tag loadtest) writes
// to its JSONL output, and the thinning that bounds them. This file has no build tag, so the
// thinning is covered by the ordinary suite.

import (
	"cmp"
	"slices"
)

// harnessSample is one resource reading of one process. PID and ProcStartS identify the process
// segment: a restarted service has a new pid and a later start, so a restart is visible in the series.
type harnessSample struct {
	T          float64 `json:"t"`
	Proc       string  `json:"proc"`
	PID        int     `json:"pid"`
	ProcStartS float64 `json:"proc_start_s"` // process start, seconds since the sampler started
	RSSMiB     float64 `json:"rss_mib"`
	CgroupMiB  float64 `json:"cgroup_mib"`
	CPUSec     float64 `json:"cpu_sec"`
	Threads    int     `json:"threads"`
	FDs        int     `json:"fds"`
}

// harnessHeapPoint is the live heap after one GC of one process, on the harness clock (seconds
// since the sampler started, like harnessSample.T). Seg numbers the process segments of one
// service in start order, so the concatenation over restarts keeps its boundaries.
type harnessHeapPoint struct {
	T       float64 `json:"t"`
	Seg     int     `json:"seg"`
	LiveMiB float64 `json:"live_mib"`
}

// thinEvenly keeps at most n elements of s, spread evenly over its whole length, always including
// the first and the last. It returns s itself when it is short enough.
func thinEvenly[E any](s []E, n int) []E {
	if len(s) <= n {
		return s
	}
	if n <= 1 {
		return s[:max(n, 0)]
	}
	out := make([]E, 0, n)
	last := len(s) - 1
	for i := range n {
		out = append(out, s[i*last/(n-1)])
	}
	return out
}

// segmentKey identifies one process segment: a service's process from its start to its stop. A
// restarted service is a new segment of the same process name.
type segmentKey struct {
	proc  string
	pid   int
	start float64
}

// thinPerSegment thins every process segment on its own, so each keeps up to n samples, first and
// last included, whatever the interleaving, and returns them in time order. Two failures of the
// plain thinning are avoided. Thinning the mixed list keeps every step-th entry of it, which with
// an even step and two processes sampled in turn keeps only one of them. Thinning a process's
// series as a whole lets a long segment's step skip a short intermediate one (a restart that lived
// for a few ticks), and drops the last sample before every restart and the first after it.
func thinPerSegment(samples []harnessSample, n int) []harnessSample {
	var order []segmentKey
	by := map[segmentKey][]harnessSample{}
	for _, s := range samples {
		k := segmentKey{s.Proc, s.PID, s.ProcStartS}
		if _, ok := by[k]; !ok {
			order = append(order, k)
		}
		by[k] = append(by[k], s)
	}
	var out []harnessSample
	for _, k := range order {
		out = append(out, thinEvenly(by[k], n)...)
	}
	// Each segment's samples are in time order already; a stable sort merges them and leaves ties
	// in the order the segments were first seen.
	slices.SortStableFunc(out, func(a, b harnessSample) int { return cmp.Compare(a.T, b.T) })
	return out
}

// thinHeapPerSegment thins the heap series of one service per process segment, so that a short
// segment (a restarted process) is not thinned away by a long one.
func thinHeapPerSegment(pts []harnessHeapPoint, n int) []harnessHeapPoint {
	var order []int
	by := map[int][]harnessHeapPoint{}
	for _, p := range pts {
		if _, ok := by[p.Seg]; !ok {
			order = append(order, p.Seg)
		}
		by[p.Seg] = append(by[p.Seg], p)
	}
	var out []harnessHeapPoint
	for _, seg := range order {
		out = append(out, thinEvenly(by[seg], n)...)
	}
	slices.SortStableFunc(out, func(a, b harnessHeapPoint) int { return cmp.Compare(a.T, b.T) })
	return out
}
