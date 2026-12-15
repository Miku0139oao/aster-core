//go:build with_low_memory

package common

const (
	DefaultStreamReceiveWindow     = 2097152 // 2 MiB
	DefaultConnectionReceiveWindow = 8388608 // 8 MiB
)
