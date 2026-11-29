package mainline

import "sync/atomic"

// counters are process-wide DHT counters read by crawler telemetry
// (docs/specs/crawler-telemetry-v1.md §4.1). They are incremented next to the
// upstream stats calls, which stay as they are.
var counters struct {
	received, sent, readErrors, writeErrors, bootstraps, rtClearings atomic.Uint64
}

// CounterSnapshot is a reading of the DHT counters, cumulative since the
// start of the process.
type CounterSnapshot struct {
	MessagesReceived uint64 // KRPC messages decoded from the UDP socket
	MessagesSent     uint64 // KRPC messages written to the UDP socket
	UDPReadErrors    uint64
	UDPWriteErrors   uint64
	Bootstraps       uint64
	RTClearings      uint64
}

// Counters returns the current DHT counters.
func Counters() CounterSnapshot {
	return CounterSnapshot{
		MessagesReceived: counters.received.Load(), MessagesSent: counters.sent.Load(),
		UDPReadErrors: counters.readErrors.Load(), UDPWriteErrors: counters.writeErrors.Load(),
		Bootstraps: counters.bootstraps.Load(), RTClearings: counters.rtClearings.Load(),
	}
}

// RoutingTableNodes is the number of nodes in this service's routing table,
// read under the table's lock.
func (is *IndexingService) RoutingTableNodes() int { return is.nodes.size() }

func (rt *routingTable) size() int {
	rt.RLock()
	defer rt.RUnlock()
	return len(rt.nodes)
}
