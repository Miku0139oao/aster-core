package util

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStartRoutineStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	done := make(chan struct{})
	go func() {
		startRoutine(ctx, time.Hour, func() { calls.Add(1) })
		close(done)
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("routine outlived context cancellation")
	}
	require.Equal(t, int32(0), calls.Load())
}

func TestStartRoutineRunsCallbackUntilCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	called := make(chan struct{}, 1)
	StartRoutine(ctx, time.Millisecond, func() {
		select {
		case called <- struct{}{}:
		default:
		}
	})
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("routine did not invoke callback")
	}
	cancel()
}
