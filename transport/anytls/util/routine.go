package util

import (
	"context"
	"runtime/debug"
	"time"

	"github.com/Miku0139oao/aster-core/log"
)

func StartRoutine(ctx context.Context, d time.Duration, f func()) {
	go startRoutine(ctx, d, f)
}

func startRoutine(ctx context.Context, d time.Duration, f func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Errorln("[BUG] %v %s", r, string(debug.Stack()))
		}
	}()
	ticker := time.NewTicker(d)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			f()
		}
	}
}
