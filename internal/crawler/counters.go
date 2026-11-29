package crawler

import "sync/atomic"

// Counters are the delivery-pipeline counters (logged as a periodic summary).
type Counters struct {
	PrecheckRequests atomic.Uint64
	PrecheckExisting atomic.Uint64 // hashes skipped because ingest has them
	PrecheckUnknown  atomic.Uint64 // hashes admitted fail-open
	PrecheckErrors   atomic.Uint64
	PrecheckDropped  atomic.Uint64 // DHT results dropped: precheck buffer full

	// DHTResults counts the results the DHT event loop offered (accepted or
	// dropped). The disjoint precheck counters below are telemetry's
	// (docs/specs/crawler-telemetry-v1.md §4.2); the ones above keep their
	// meaning for the summary line. Per processed batch of distinct hashes:
	//   PrecheckHashesSent = PrecheckExisting + PrecheckMissing +
	//     PrecheckUnknownResponse + PrecheckFailedHashes + PrecheckCancelledHashes
	//   distinct hashes = PrecheckHashesSent + PrecheckUnsentHashes
	DHTResults              atomic.Uint64
	PrecheckBatches         atomic.Uint64 // batches processed
	PrecheckHashesSent      atomic.Uint64 // distinct hashes in started requests
	PrecheckMissing         atomic.Uint64 // sent hashes classified as missing (admitted)
	PrecheckUnknownResponse atomic.Uint64 // sent hashes returned as unknown or not classified (admitted fail-open)
	PrecheckFailedHashes    atomic.Uint64 // hashes of a failed request (admitted fail-open)
	PrecheckCancelledHashes atomic.Uint64 // hashes of a request cancelled by shutdown (not admitted)
	PrecheckUnsentHashes    atomic.Uint64 // hashes of a batch processed during the lookup pause (admitted fail-open)

	LeechStarted atomic.Uint64
	LeechJoined  atomic.Uint64
	LeechBusy    atomic.Uint64 // dropped: active-leech limit
	LeechGate    atomic.Uint64 // dropped: local queue full (admission gate closed)

	EnqueueAppended  atomic.Uint64
	EnqueueDuplicate atomic.Uint64
	EnqueueInvalid   atomic.Uint64
	EnqueueTooLarge  atomic.Uint64 // quarantined at enqueue (record_too_large)
	DroppedQueueFull atomic.Uint64 // crawl_dropped_queue_full
	DroppedShutdown  atomic.Uint64 // crawl_dropped_shutdown
	EnqueueErrors    atomic.Uint64

	SendBatches      atomic.Uint64
	SendAcked        atomic.Uint64 // records acknowledged
	SendQuarantined  atomic.Uint64
	SendRetryable    atomic.Uint64
	SendAmbiguous    atomic.Uint64
	SendUnauthorized atomic.Uint64
	SendUnrecognised atomic.Uint64 // crawl_send_unrecognised_rejections
	SendGuardTrips   atomic.Uint64
	SendBisections   atomic.Uint64
}
