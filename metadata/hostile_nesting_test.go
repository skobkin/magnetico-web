package metadata

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/bencode"
)

// Hostile bencode nesting (Task 06 M0).
//
// Peer-supplied metadata of up to MAX_METADATA_SIZE goes through
// bencode.Unmarshal. A Go stack overflow is fatal and cannot be recovered, so
// each case runs in a child process (this test binary re-executed) and the
// parent records the outcome: exit status, wall time and the child's peak
// memory as reported by the OS (on Linux the child's own VmHWM: the maxrss
// wait4 reports also holds the parent's peak, which Linux folds into a vforked
// child when it execs).

// hostileTimeout kills a case that is still running; a case that needs that
// long is itself a finding (CPU exhaustion).
const hostileTimeout = 20 * time.Second

const (
	hostileEnvCase  = "MAGNETICO_TEST_HOSTILE_CASE"
	hostileEnvDepth = "MAGNETICO_TEST_HOSTILE_DEPTH"
)

const infoPrefix = "d6:lengthi1e4:name1:x12:piece lengthi16384e6:pieces20:" +
	"01234567890123456789"

// hostilePayload builds a syntactically plausible info dictionary hiding deep
// nesting in a place the decoder must walk.
func hostilePayload(kind string, depth int) []byte {
	var b bytes.Buffer
	switch kind {
	case "unknown-list":
		// deep list under an unknown info key
		b.WriteString(infoPrefix)
		b.WriteString("3:zzz")
		b.WriteString(strings.Repeat("l", depth))
		b.WriteString(strings.Repeat("e", depth))
		b.WriteString("e")
	case "unknown-dict":
		b.WriteString(infoPrefix)
		b.WriteString("3:zzz")
		b.WriteString(strings.Repeat("d1:a", depth))
		b.WriteString("i0e")
		b.WriteString(strings.Repeat("e", depth))
		b.WriteString("e")
	case "file-tree":
		// deep dictionaries inside "file tree"
		b.WriteString("d9:file tree")
		b.WriteString(strings.Repeat("d1:a", depth))
		b.WriteString("de")
		b.WriteString(strings.Repeat("e", depth))
		b.WriteString("4:name1:x12:piece lengthi16384e6:pieces20:01234567890123456789e")
	case "file-tree-wide", "file-tree-wide-hybrid":
		// a "file tree" directory filled with file entries to about
		// MAX_METADATA_SIZE under depth single-entry directories; each file
		// entry nests two more levels, so depth 252 is the deepest chain
		// that bencode.CheckDepth lets through. The v1 layer (one 1-byte
		// file) is valid, so only a complete decode passes validation.
		//
		// The hybrid variant (#84) adds "meta version" 2: the v1 layer and
		// its piece count still agree, so the blob reaches the hybrid check,
		// which must reject the hundreds of thousands of v2 files against
		// the single v1 file without walking or copying all of them.
		b.WriteString("d9:file tree")
		b.WriteString(strings.Repeat("d1:a", depth))
		b.WriteString("d")
		for i := 0; b.Len() < MAX_METADATA_SIZE-1024; i++ {
			k := strconv.Itoa(i)
			b.WriteString(strconv.Itoa(len(k)) + ":" + k + "d0:d6:lengthi1eee")
		}
		b.WriteString("e")
		b.WriteString(strings.Repeat("e", depth))
		b.WriteString("6:lengthi1e")
		if kind == "file-tree-wide-hybrid" {
			b.WriteString("12:meta versioni2e")
		}
		b.WriteString("4:name1:x12:piece lengthi16384e6:pieces20:01234567890123456789e")
	}
	return b.Bytes()
}

// raceEnabled reports whether this test binary was built with -race.
func raceEnabled() bool {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, s := range bi.Settings {
		if s.Key == "-race" {
			return s.Value == "true"
		}
	}
	return false
}

// TestHostileNestingChild is the child half; it only runs when re-executed by
// TestHostileNesting.
func TestHostileNestingChild(t *testing.T) {
	kind := os.Getenv(hostileEnvCase)
	if kind == "" {
		t.Skip("child of TestHostileNesting")
	}
	depth, _ := strconv.Atoi(os.Getenv(hostileEnvDepth))
	payload := hostilePayload(kind, depth)
	if len(payload) > MAX_METADATA_SIZE {
		fmt.Printf("RESULT skipped payload=%d exceeds limit\n", len(payload))
		return
	}
	_, err := unmarshalMetainfo(payload)
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	fmt.Printf("RESULT payload=%d err=%v deep=%v mismatch=%v sys=%dMiB hwm=%dKiB\n", len(payload), err != nil,
		errors.Is(err, bencode.ErrNestingTooDeep), errors.Is(err, errHybridMismatch), ms.Sys>>20, vmHWMKiB())
}

// vmHWMKiB is this process's own peak resident set (VmHWM in /proc/self/status),
// or 0 where there is none (not Linux).
func vmHWMKiB() int64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "VmHWM:"); ok {
			if f := strings.Fields(v); len(f) == 2 && f[1] == "kB" {
				n, _ := strconv.ParseInt(f[0], 10, 64)
				return n
			}
		}
	}
	return 0
}

// childPeakKiB is the hwm= value of a child's RESULT line, or 0 without one.
func childPeakKiB(result string) int64 {
	for _, f := range strings.Fields(result) {
		if v, ok := strings.CutPrefix(f, "hwm="); ok {
			n, _ := strconv.ParseInt(strings.TrimSuffix(v, "KiB"), 10, 64)
			return n
		}
	}
	return 0
}

type hostileOutcome struct {
	crashed  bool
	timedOut bool
	wall     time.Duration
	peakKiB  int64
	out      string
}

func runHostile(t *testing.T, kind string, depth int) hostileOutcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), hostileTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHostileNestingChild$", "-test.v")
	cmd.Env = append(os.Environ(),
		hostileEnvCase+"="+kind, hostileEnvDepth+"="+strconv.Itoa(depth))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	start := time.Now()
	err := cmd.Run()
	o := hostileOutcome{wall: time.Since(start), crashed: err != nil, timedOut: ctx.Err() != nil}
	if cmd.ProcessState != nil {
		o.peakKiB = maxRSSKiB(cmd.ProcessState)
	}
	o.out = out.String()
	return o
}

func TestHostileNesting(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess hostile-input experiment")
	}
	// Without bencode.CheckDepth (M0 measurements, this machine): unknown-list
	// 4,000,000 → "fatal error: stack overflow" (1 GiB RSS, process dies);
	// file-tree 10,000 and 100,000 → still running after the 20 s cap (CPU
	// exhaustion: every subtree is re-decoded); file-tree 1,000 → 0.47 s for
	// a 5 KB input.
	// file-tree-wide on 9fd78700 (with CheckDepth, before #46): about 10 MiB
	// at depth 0 and at depth 252 → both still running after the 20 s cap
	// (the decoder copied its whole capture buffer per string length, and
	// every level of the tree was re-parsed).
	cases := []struct {
		kind     string
		depth    int
		deep     bool  // must be rejected as over-deep
		valid    bool  // must be decoded completely and accepted
		mismatch bool  // must be rejected as a v1/v2 hybrid mismatch
		maxRSS   int64 // peak RSS bound in MiB on Linux; 0: not bounded
	}{
		{kind: "unknown-list", depth: 200},
		{kind: "unknown-list", depth: 257, deep: true},
		{kind: "unknown-list", depth: 100_000, deep: true},
		{kind: "unknown-list", depth: 4_000_000, deep: true},
		{kind: "unknown-dict", depth: 1_000_000, deep: true},
		{kind: "file-tree", depth: 200},
		{kind: "file-tree", depth: 1_000, deep: true},
		{kind: "file-tree", depth: 10_000, deep: true},
		{kind: "file-tree", depth: 100_000, deep: true},
		{kind: "file-tree-wide", depth: 0, valid: true},
		{kind: "file-tree-wide", depth: 252, valid: true},
		// #84: before the iterative hybrid walk, 5.3 s and 1990 MiB peak RSS
		// (every file's full path was copied and kept, then compared); after
		// it 0.37 s and 135 MiB, of which the decode itself is about 105 MiB
		// (file-tree-wide). 512 MiB leaves about 4x headroom for allocator
		// and runner variance and still fails the old walk by about 4x.
		{kind: "file-tree-wide-hybrid", depth: 252, mismatch: true, maxRSS: 512},
	}
	// The race detector slows the 10 MiB decodes several-fold, close to the
	// budget on a loaded runner; the plain suite enforces it, and
	// hostileTimeout still stops CPU exhaustion under -race.
	budgeted := !raceEnabled()
	for _, c := range cases {
		o := runHostile(t, c.kind, c.depth)
		first := ""
		if i := strings.Index(o.out, "RESULT"); i >= 0 {
			first = strings.SplitN(o.out[i:], "\n", 2)[0]
		} else if i := strings.Index(o.out, "fatal error"); i >= 0 {
			first = strings.SplitN(o.out[i:], "\n", 2)[0]
		}
		peakKiB := o.peakKiB
		if hwm := childPeakKiB(first); hwm > 0 {
			peakKiB = hwm
		}
		t.Logf("%-12s depth=%-8d crashed=%-5v timeout=%-5v wall=%-10v peakRSS=%dMiB %s",
			c.kind, c.depth, o.crashed, o.timedOut, o.wall.Round(time.Millisecond), peakKiB>>10, first)

		if o.crashed || o.timedOut {
			t.Errorf("%s depth=%d: process crashed or exceeded %v\n%s", c.kind, c.depth, hostileTimeout, first)
			continue
		}
		if budgeted && o.wall > 5*time.Second {
			t.Errorf("%s depth=%d: took %v", c.kind, c.depth, o.wall)
		}
		if got := strings.Contains(o.out, "deep=true"); got != c.deep {
			t.Errorf("%s depth=%d: rejected-as-too-deep = %v, want %v", c.kind, c.depth, got, c.deep)
		}
		if c.valid && !strings.Contains(o.out, "err=false") {
			t.Errorf("%s depth=%d: rejected, want a complete decode\n%s", c.kind, c.depth, first)
		}
		if got := strings.Contains(o.out, "mismatch=true"); got != c.mismatch {
			t.Errorf("%s depth=%d: rejected-as-hybrid-mismatch = %v, want %v", c.kind, c.depth, got, c.mismatch)
		}
		// The bound is the child's own VmHWM: the maxrss wait4 reports holds the
		// parent's peak too. Maxrss is in KiB on Linux only (bytes on Darwin,
		// absent elsewhere), and the race detector's shadow memory roughly
		// triples it (401 MiB for file-tree-wide-hybrid), so the plain suite
		// enforces the bound.
		if budgeted && c.maxRSS > 0 && runtime.GOOS == "linux" && peakKiB>>10 > c.maxRSS {
			t.Errorf("%s depth=%d: peak RSS %d MiB, want at most %d MiB", c.kind, c.depth, peakKiB>>10, c.maxRSS)
		}
	}
}
