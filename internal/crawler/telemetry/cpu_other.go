//go:build !unix

package telemetry

// cpuMs is not measured on this platform.
func cpuMs() uint64 { return 0 }
