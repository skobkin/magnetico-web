package cli

import (
	"fmt"
	"slices"
	"testing"
)

// interleave builds the sampler's output: every tick appends one sample per process, in turn.
// counts[i] is the number of ticks of process i; a process with fewer ticks than the longest one
// (a restart that began later) starts late.
func interleave(procs []string, counts []int) []harnessSample {
	var out []harnessSample
	longest := 0
	for _, c := range counts {
		longest = max(longest, c)
	}
	for tick := 0; tick < longest; tick++ {
		for i, p := range procs {
			if tick < longest-counts[i] {
				continue // not started yet
			}
			out = append(out, harnessSample{T: float64(tick) * 10, Proc: p, PID: 100 + i, RSSMiB: float64(tick)})
		}
	}
	return out
}

func TestThinPerSegmentKeepsEveryProcessInTimeOrder(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		procs  []string
		counts []int
		n      int
	}{
		{"one process", []string{"web"}, []int{5000}, 2000},
		{"two processes, even step (the RC0 soak shape)", []string{"web", "ingest"}, []int{28000, 28000}, 3000},
		{"two processes, even step, small", []string{"web", "ingest"}, []int{4000, 4000}, 2000},
		{"two processes, odd step", []string{"web", "ingest"}, []int{3000, 3000}, 1000},
		{"three processes, step 3", []string{"web", "ingest", "crawler"}, []int{9000, 9000, 9000}, 3000},
		{"uneven counts", []string{"web", "ingest"}, []int{12000, 5000}, 1000},
		{"a process that starts late", []string{"web", "ingest"}, []int{9000, 700}, 500},
		{"fewer samples than n", []string{"web", "ingest"}, []int{40, 40}, 2000},
		{"exactly n per process", []string{"web", "ingest"}, []int{500, 500}, 500},
		{"n of two", []string{"web", "ingest"}, []int{100, 100}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := interleave(tc.procs, tc.counts)
			out := thinPerSegment(in, tc.n)

			byProc := map[string][]harnessSample{}
			for _, s := range out {
				byProc[s.Proc] = append(byProc[s.Proc], s)
			}
			inBy := map[string][]harnessSample{}
			for _, s := range in {
				inBy[s.Proc] = append(inBy[s.Proc], s)
			}
			for _, p := range tc.procs {
				got, all := byProc[p], inBy[p]
				if len(got) == 0 {
					t.Fatalf("process %q is missing from the thinned series (%d of %d samples kept in total)", p, len(out), len(in))
				}
				if len(got) > tc.n {
					t.Errorf("process %q: %d samples kept, want at most %d", p, len(got), tc.n)
				}
				if len(all) <= tc.n && len(got) != len(all) {
					t.Errorf("process %q: %d samples kept, want all %d (not above n)", p, len(got), len(all))
				}
				if len(all) > tc.n && tc.n >= 2 && len(got) != tc.n {
					t.Errorf("process %q: %d samples kept, want %d", p, len(got), tc.n)
				}
				if got[0] != all[0] || got[len(got)-1] != all[len(all)-1] {
					t.Errorf("process %q: the first and last samples were not kept", p)
				}
				for i := 1; i < len(got); i++ {
					if got[i].T <= got[i-1].T {
						t.Fatalf("process %q: samples %d and %d out of time order (%v, %v)", p, i-1, i, got[i-1].T, got[i].T)
					}
				}
			}
			for i := 1; i < len(out); i++ {
				if out[i].T < out[i-1].T {
					t.Fatalf("the merged series is not in time order at %d: %v after %v", i, out[i].T, out[i-1].T)
				}
			}
		})
	}
}

// The failure the issue describes, stated directly: with an even step the mixed list kept one process.
func TestThinPerSegmentWouldHaveLostAProcessWithAnEvenStep(t *testing.T) {
	t.Parallel()
	in := interleave([]string{"web", "ingest"}, []int{28000, 28000}) // 56,000 samples, n 3000: step 18
	step := len(in) / 3000
	if step%2 != 0 {
		t.Fatalf("the fixture's step is %d, want an even one", step)
	}
	seen := map[string]bool{}
	for i := 0; i < len(in); i += step { // the old thinning
		seen[in[i].Proc] = true
	}
	if len(seen) != 1 {
		t.Fatalf("the old thinning kept %v; the test no longer reproduces the defect", seen)
	}
	got := map[string]int{}
	for _, s := range thinPerSegment(in, 3000) {
		got[s.Proc]++
	}
	if got["web"] != 3000 || got["ingest"] != 3000 {
		t.Fatalf("per-process thinning kept %v, want 3000 of each", got)
	}
}

func TestThinHeapPerSegmentKeepsEverySegmentWithItsTime(t *testing.T) {
	t.Parallel()
	var in []harnessHeapPoint
	segLens := []int{9000, 1, 2, 40, 2500} // a long process, restarts that lived for one, two and forty reports, a medium one
	clock := 0.0
	for seg, n := range segLens {
		for i := 0; i < n; i++ {
			clock += 5
			in = append(in, harnessHeapPoint{T: clock, Seg: seg, LiveMiB: float64(i)})
		}
	}
	out := thinHeapPerSegment(in, 600)
	count := map[int]int{}
	for i, p := range out {
		count[p.Seg]++
		if i > 0 && p.T <= out[i-1].T {
			t.Fatalf("point %d is out of time order: %v after %v", i, p.T, out[i-1].T)
		}
	}
	for seg, n := range segLens {
		want := min(n, 600)
		if count[seg] != want {
			t.Errorf("segment %d: %d points kept, want %d", seg, count[seg], want)
		}
	}
	if out[0] != in[0] || out[len(out)-1] != in[len(in)-1] {
		t.Error("the first and last points were not kept")
	}
}

func TestThinEvenlyBounds(t *testing.T) {
	t.Parallel()
	for _, n := range []int{0, 1, 2, 3, 7} {
		for _, l := range []int{0, 1, 2, 3, 8, 100} {
			t.Run(fmt.Sprintf("n%d_len%d", n, l), func(t *testing.T) {
				t.Parallel()
				in := make([]int, l)
				for i := range in {
					in[i] = i
				}
				out := thinEvenly(in, n)
				if len(out) > max(n, 0) && l > n {
					t.Fatalf("kept %d of %d with n=%d", len(out), l, n)
				}
				if l <= n && len(out) != l {
					t.Fatalf("a short slice was changed: %v", out)
				}
				for i := 1; i < len(out); i++ {
					if out[i] <= out[i-1] {
						t.Fatalf("not strictly increasing: %v", out)
					}
				}
			})
		}
	}
}

// interleaveRestarts builds the sampler's output for `ticks` ticks with restarts: restarts[proc]
// lists the ticks at which that service was restarted (a new pid and start time from that tick on).
func interleaveRestarts(procs []string, ticks int, restarts map[string][]int) []harnessSample {
	var out []harnessSample
	pid := map[string]int{}
	start := map[string]float64{}
	for i, p := range procs {
		pid[p] = 1000*(i+1) + 1
	}
	for tick := 0; tick < ticks; tick++ {
		for _, p := range procs {
			if slices.Contains(restarts[p], tick) {
				pid[p]++
				start[p] = float64(tick) * 10
			}
			out = append(out, harnessSample{T: float64(tick) * 10, Proc: p, PID: pid[p], ProcStartS: start[p], RSSMiB: float64(tick)})
		}
	}
	return out
}

// Issue #61 review: the first and the last sample of every process segment survive, including the
// segments of intermediate restarts that lived for one or two ticks, which a thinning of the whole
// process series steps over.
func TestThinPerSegmentKeepsTheFirstAndLastSampleOfEverySegment(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		ticks    int
		restarts map[string][]int
		n        int
	}{
		{"short-lived restarts between long runs", 20000, map[string][]int{"web": {9000, 9001, 9003}, "ingest": {15000, 15002}}, 500},
		{"a restart in the last tick", 6000, map[string][]int{"web": {5999}, "ingest": {5999}}, 300},
		{"a restart in the second tick", 6000, map[string][]int{"web": {1}}, 300},
		{"many restarts, each shorter than n", 4000, map[string][]int{"web": {100, 200, 300, 400, 500, 3000}, "ingest": {250, 251}}, 1000},
		{"restarts of both services at once", 9000, map[string][]int{"web": {4000, 4001}, "ingest": {4000, 4001}}, 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := interleaveRestarts([]string{"web", "ingest"}, tc.ticks, tc.restarts)
			out := thinPerSegment(in, tc.n)

			type key = segmentKey
			inBy, outBy := map[key][]harnessSample{}, map[key][]harnessSample{}
			for _, s := range in {
				k := key{s.Proc, s.PID, s.ProcStartS}
				inBy[k] = append(inBy[k], s)
			}
			for _, s := range out {
				k := key{s.Proc, s.PID, s.ProcStartS}
				outBy[k] = append(outBy[k], s)
			}
			segments := 0
			for k, all := range inBy {
				segments++
				got := outBy[k]
				if len(got) == 0 {
					t.Fatalf("segment %+v (%d samples) is missing", k, len(all))
				}
				if got[0] != all[0] {
					t.Errorf("segment %+v: the first sample (t=%v) was not kept, got t=%v", k, all[0].T, got[0].T)
				}
				if got[len(got)-1] != all[len(all)-1] {
					t.Errorf("segment %+v: the last sample (t=%v) was not kept, got t=%v", k, all[len(all)-1].T, got[len(got)-1].T)
				}
				if len(got) > tc.n || (len(all) <= tc.n && len(got) != len(all)) {
					t.Errorf("segment %+v: %d of %d samples kept with n=%d", k, len(got), len(all), tc.n)
				}
			}
			if want := 2 + len(tc.restarts["web"]) + len(tc.restarts["ingest"]); segments != want {
				t.Fatalf("the fixture has %d segments, want %d", segments, want)
			}
			for i := 1; i < len(out); i++ {
				if out[i].T < out[i-1].T {
					t.Fatalf("not in time order at %d", i)
				}
			}
		})
	}
}

// The same fixture through the old whole-process thinning loses the short segments: the test above
// is not vacuous.
func TestWholeProcessThinningLosesShortSegments(t *testing.T) {
	t.Parallel()
	in := interleaveRestarts([]string{"web"}, 20000, map[string][]int{"web": {9000, 9001, 9003}})
	kept := map[segmentKey]bool{}
	for _, s := range thinEvenly(in, 500) {
		kept[segmentKey{s.Proc, s.PID, s.ProcStartS}] = true
	}
	if len(kept) == 4 {
		t.Fatalf("whole-series thinning kept all four segments; the fixture no longer shows the defect")
	}
}
