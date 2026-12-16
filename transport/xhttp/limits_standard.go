//go:build !with_low_memory

package xhttp

const (
	maxXHTTPSessionQueuedBytes = 32 << 20
	maxXHTTPGlobalQueuedBytes  = 128 << 20
	defaultMaxUploadQueueBytes = 32 << 20
)
