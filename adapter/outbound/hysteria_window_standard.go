//go:build !with_low_memory

package outbound

const (
	DefaultStreamReceiveWindow     = 15728640 // 15 MiB
	DefaultConnectionReceiveWindow = 67108864 // 64 MiB
)
