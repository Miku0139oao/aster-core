package outbound

import (
	"testing"

	"github.com/Miku0139oao/aster-core/constant/features"
)

func TestHysteria2QUICConfigReceiveWindowDefaults(t *testing.T) {
	const (
		lowStream     = 2 << 20
		lowConnection = 8 << 20
	)
	t.Run("zero options", func(t *testing.T) {
		cfg := hysteria2QUICConfig(Hysteria2Option{})
		if features.WithLowMemory {
			if cfg.InitialStreamReceiveWindow != lowStream || cfg.MaxStreamReceiveWindow != lowStream {
				t.Fatalf("stream windows = %d/%d, want %d/%d", cfg.InitialStreamReceiveWindow, cfg.MaxStreamReceiveWindow, lowStream, lowStream)
			}
			if cfg.InitialConnectionReceiveWindow != lowConnection || cfg.MaxConnectionReceiveWindow != lowConnection {
				t.Fatalf("connection windows = %d/%d, want %d/%d", cfg.InitialConnectionReceiveWindow, cfg.MaxConnectionReceiveWindow, lowConnection, lowConnection)
			}
		} else if cfg.InitialStreamReceiveWindow != 0 || cfg.MaxStreamReceiveWindow != 0 ||
			cfg.InitialConnectionReceiveWindow != 0 || cfg.MaxConnectionReceiveWindow != 0 {
			t.Fatalf("standard build changed defaults: %+v", cfg)
		}
	})

	t.Run("explicit overrides", func(t *testing.T) {
		cfg := hysteria2QUICConfig(Hysteria2Option{
			InitialStreamReceiveWindow:     111,
			MaxStreamReceiveWindow:         222,
			InitialConnectionReceiveWindow: 333,
			MaxConnectionReceiveWindow:     444,
		})
		if cfg.InitialStreamReceiveWindow != 111 || cfg.MaxStreamReceiveWindow != 222 ||
			cfg.InitialConnectionReceiveWindow != 333 || cfg.MaxConnectionReceiveWindow != 444 {
			t.Fatalf("explicit receive windows were overridden: %+v", cfg)
		}
	})

	t.Run("partial override preserves explicit value", func(t *testing.T) {
		cfg := hysteria2QUICConfig(Hysteria2Option{MaxStreamReceiveWindow: 4096})
		if cfg.MaxStreamReceiveWindow != 4096 {
			t.Fatalf("explicit max stream window = %d, want 4096", cfg.MaxStreamReceiveWindow)
		}
		wantInitial := uint64(0)
		if features.WithLowMemory {
			wantInitial = lowStream
		}
		if cfg.InitialStreamReceiveWindow != wantInitial {
			t.Fatalf("initial stream window = %d, want %d", cfg.InitialStreamReceiveWindow, wantInitial)
		}
	})
}
