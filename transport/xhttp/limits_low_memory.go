//go:build with_low_memory

package xhttp

// Lower packet-up queue bounds on memory-constrained builds. A session can
// still hold one maximum-size POST; the process-wide cap allows four.
const (
	maxXHTTPSessionQueuedBytes = 8 << 20
	maxXHTTPGlobalQueuedBytes  = 32 << 20
	defaultMaxUploadQueueBytes = 8 << 20
)
