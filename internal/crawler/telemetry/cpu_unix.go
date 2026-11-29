//go:build unix

package telemetry

import "syscall"

// cpuMs is the process's user plus system CPU time in milliseconds.
func cpuMs() uint64 {
	var ru syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &ru) != nil {
		return 0
	}
	ms := func(tv syscall.Timeval) uint64 {
		return uint64(max(int64(tv.Sec), 0))*1000 + uint64(max(int64(tv.Usec), 0))/1000
	}
	return ms(ru.Utime) + ms(ru.Stime)
}
